# 依赖说明

工具链固定 Go 1.25.0。移除了 Viper、代码生成和多余命令后，直接依赖收敛为 3 个轻量库：

| 直接依赖 | 职责 | 选择理由 |
|---|---|---|
| `github.com/spf13/cobra` | 参数解析、子命令树、中文帮助与多 Shell 补全 | 成熟稳定，内置 4 种 Shell 补全生成 |
| `go.yaml.in/yaml/v3` | 强类型 YAML 配置解析与格式化 | 直接反序列化，保留键名大小写与点号，无多余传递依赖 |
| `github.com/gofrs/flock` | 跨平台系统文件锁 | 进程退出后由操作系统释放，兼容 Go 1.25 |

所有文件操作、进程执行、原生管道、跨卷复制和回收站管理均使用 Go 标准库实现，零 Python/Shell/外部运行时依赖。

## 可选外部依赖

- `runcmd` 与外部别名（如 `gt: [git, status]`）依赖配置中指定的目标程序在 `PATH` 中可用。
- 在线安装引导脚本 `scripts/install.sh` 使用 `curl` / `tar` / `sha256sum`（或 `shasum`），安装完成后日常运行不再依赖。

发行构建使用 `CGO_ENABLED=0 -trimpath -ldflags='-s -w'`，无 C 运行库依赖。
