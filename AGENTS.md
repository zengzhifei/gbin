# gbin 项目开发规则

## 架构与职责边界
- **业务命令保持纯粹**：`commands/<name>.go` 只负责核心业务逻辑、`cobra.Command` 定义及可选的 `ConfigDoc` YAML 示例；不要在业务命令里编写交互式菜单、通用配置编辑器或横切框架逻辑。
- **横切能力放框架层**：跨命令能力（如 `config edit`、别名、安装、更新、统一帮助与退出码处理）放在 `internal/cli`、`internal/config`、`internal/installer` 等内部包中实现。
- **文件命名与自注册**：新增业务命令须在 `commands/<name>.go`（文件名与命令名严格一致，避免破坏 `TestRootRegistersAllBusinessCommands`）的 `init()` 中调用 `registry.Register`。

## 设计与依赖原则
- **平台与依赖**：仅面向 macOS 与 Linux；尽量零新增第三方依赖（优先复用 Go 标准库及现有 `cobra`、`yaml.v3`、`flock`）。
- **克制命令与快捷入口**：不擅自新增多余子命令或快捷方式，除非用户明确需要；保持 `gbin --help` 中 `管理命令:` 位于 `业务命令:` 之前，并保持禁用 Cobra 默认 `completion` 子命令。
- **中文交互文案**：命令 `Short`、`Example`、Flag 说明与错误提示使用简洁自然的中文。

## 协作与交付习惯
- **先评估后实现**：当用户探讨新功能或提出开放式需求时，先简明说明可行性、实现方式、复杂度与通用性取舍，再按用户确认的方案动工。
- **禁止擅自提交**：完成修改并验证通过即可，严禁自动执行 `git commit` 或 `git push`。

## 测试、文档与校验
- **黑盒单测**：每个 `commands/<name>.go` 配套同目录 `commands/<name>_test.go`（`package commands_test`）。涉及文件大小的测试不要假设目录元数据大小在不同文件系统（macOS APFS / Linux ext4）下一致或为 0。
- **文档同步**：新增或变更面向用户的命令时，同步更新精简版 `README.md` 与 `docs/code-guide.md`。
- **交付前必跑**：所有代码改动完成后必须执行 `gofmt -w . && make check && go test -race -count=1 ./...`，确认全部通过后再回复。
