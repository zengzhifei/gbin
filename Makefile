# 自动从最新 tag 递增补丁版本号；无 tag 时默认 v0.0.1
AUTO_VERSION := $(shell tag=$$(git describe --tags --abbrev=0 2>/dev/null); if [ -z "$$tag" ]; then echo "v0.0.1"; else echo "$$tag" | sed 's/^v//' | awk -F. '{printf "v%d.%d.%d", $$1, $$2, $$3+1}'; fi)

# 提取位置参数（如 make push 'msg' 或 make release v1.2.3）
ARG := $(filter-out build test check clean push release last help,$(MAKECMDGOALS))
VERSION = $(or $(ARG),$(AUTO_VERSION))
MSG =

# 兜底规则，避免位置参数报 "No rule to make target"
%::
	@true

.PHONY: build test check clean push release last help

## build: 编译本地静态二进制到 dist/gbin
build:
	CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o dist/gbin .

## test: 运行全部单元测试与集成测试
test:
	go test ./...

## check: 运行测试、go vet 与 gofmt 检查
check: test
	go vet ./...
	@test -z "$$(gofmt -l $$(go list -f '{{.Dir}}' ./...))"

## push: 提交全部改动并推送到远端当前分支（用法：make push 'commit message'）
push:
	@if [ -z "$(ARG)" ]; then echo "Usage: make push 'commit message'"; exit 1; fi
	git add .
	git commit -m "$(ARG)"
	git push origin HEAD

## release: 校验后提交代码、打标签并推送触发 Actions 发布（用法：make release [vX.Y.Z] [MSG='说明']）
release: check
	@echo "==> Releasing $(VERSION)"
	git add .
	git commit -m "$(or $(MSG),release: $(VERSION))" || true
	@if git rev-parse "$(VERSION)" >/dev/null 2>&1; then \
		echo "==> Tag $(VERSION) exists, replacing..."; \
		git tag -d "$(VERSION)"; \
		git push origin ":refs/tags/$(VERSION)" 2>/dev/null || true; \
	fi
	git tag "$(VERSION)"
	git push origin HEAD
	git push origin "$(VERSION)"
	@COMMIT=$$(git rev-parse HEAD); \
	echo "==> Released $(VERSION)"; \
	echo "https://github.com/zengzhifei/gbin/commit/$$COMMIT"; \
	echo "https://github.com/zengzhifei/gbin/actions"; \
	echo "https://github.com/zengzhifei/gbin/releases"

## last: 查看最新 git tag
last:
	git describe --tags --abbrev=0

## clean: 清理构建产物 dist/
clean:
	rm -rf dist

## help: 显示可用 Make 命令说明
help:
	@grep -E '^## ' Makefile | sed 's/## //' | column -t -s ':'
