# 代码阅读指南

`commands/` 目录下只放置用户级业务命令文件及其同目录黑盒测试（`package commands_test`），每个命令在 `init()` 中向 `internal/registry` 注册构造函数与可选配置示例（`ConfigDoc`）。新增命令无需修改框架代码。

## 七个内部包

| 目录 | 职责 |
|---|---|
| `internal/cli` | 命令树组装与框架管理子命令（`root`、`alias`、`config`、`install`、`ps`、`uninstall`、`update`） |
| `internal/installer` | 安装清单、三套 Shell 适配器生成、别名存储与循环校验 |
| `internal/config` | 通用按节 `yaml.v3` 用户配置读写（`LoadRaw` / `LoadSection` / `SaveSection` / `FormatYAML`）与路径定位 |
| `internal/daemon` | 轻量后台进程拉起（`Setsid` + 就绪握手）、存活校验、优雅停止、开机自启托管（`launchd`/`systemd --user`）与 `~/.gbin/state/daemons/` 状态管理 |
| `internal/executil` | 进程退出码运行时、父 Shell 切目录协议、外部命令与原生 TTY 管道执行 |
| `internal/fsutil` | 原子临时写入、`flock` 系统锁与跨卷移动判定 |
| `internal/registry` | 用户级业务命令自注册表与配置说明收集（`Register` / `All` / `ConfigDocs`） |

## 目录结构

```text
gbin/
├── .github/workflows/
│   ├── ci.yml                  # 多平台测试、vet、fmt、race 与四目标交叉编译
│   └── release.yml             # v* 标签构建 Release 产物与 SHA-256 校验和
├── commands/
│   ├── aiusage.go              # AI 工具会话（agy / codex）Token 用量与缓存命中率统计（CLI + 多 Tab Web 仪表盘）
│   ├── aiusage_test.go         # aiusage 黑盒单元测试
│   ├── ghfast.go               # GitHub 访问加速管理（多源聚合、并发 TCP 测速优选 Hosts 与状态检查）
│   ├── ghfast_test.go          # ghfast 黑盒单元测试
│   ├── httpfs.go               # 轻量 HTTP 文件服务（目录浏览、上传下载、Basic Auth 与后台实例管理）
│   ├── httpfs_test.go          # httpfs 黑盒单元测试
│   ├── ipinfo.go               # 本机网卡 IP 速查、可选公网出口 IP 查询与 CIDR 子网计算
│   ├── ipinfo_test.go          # ipinfo 黑盒单元测试
│   ├── pigeon.go               # 多渠道消息通知（企业微信、邮件 SMTP、钉钉、飞书与通用 Webhook）
│   ├── pigeon_test.go          # pigeon 黑盒单元测试（含 httptest 与本地 mock SMTP）
│   ├── runcmd.go               # 任务模板插值、list 子命令与原生管道调用
│   ├── runcmd_test.go          # runcmd 黑盒单元测试（含子进程桩）
│   ├── saferm.go               # 私有回收站、-rf/--raw 兼容、跨卷安全复制、list/restore/clean
│   ├── saferm_test.go          # saferm 黑盒单元测试
│   ├── scd.go                  # 智能目录跳转、多段与边界匹配、历史管理与 Tab 补全
│   ├── scd_test.go             # scd 黑盒单元测试
│   ├── sdu.go                  # 并发空间分析、硬链接去重、过滤排序与占比可视化
│   ├── sdu_test.go             # sdu 黑盒单元测试
│   ├── xrun.go                 # 并发重复与批量列表执行命令（进程组超时清理与耗时统计）
│   └── xrun_test.go            # xrun 黑盒单元测试
├── docs/
│   └── code-guide.md           # 架构与代码导读
├── internal/
│   ├── cli/
│   │   ├── alias.go            # gbin alias list / set / rm 运行时命令
│   │   ├── alias_test.go       # gbin alias 生命周期与自动刷新测试
│   │   ├── config.go           # gbin config edit [命令名] 分节编辑校验与 path / show / example
│   │   ├── config_test.go      # config edit 分节编辑校验与 show / example 测试
│   │   ├── install.go          # gbin install 入口
│   │   ├── ps.go               # gbin ps 运行中服务汇总查看、按 PID/全部停止与 autostart 开机自启管理
│   │   ├── ps_test.go          # gbin ps 列表、JSON 输出、按 PID/全部停止、误杀防护与 autostart 生命周期测试
│   │   ├── root.go             # 命令树组装与同名快捷入口分发
│   │   ├── root_test.go        # 验证自注册命令与 commands/*.go 一致及 help 输出
│   │   ├── uninstall.go        # gbin uninstall 入口
│   │   └── update.go           # gbin update 自更新入口
│   ├── installer/
│   │   ├── aliases.go          # aliases.json 持久化、校验、DFS 循环检测、内外部分类
│   │   ├── aliases_test.go     # 别名展开与多 Shell 原生函数生成测试
│   │   ├── installer.go        # 清单校验、增量写入、冲突保护与卸载
│   │   ├── installer_test.go   # 安装、幂等、冲突保护与卸载测试
│   │   ├── shell.go            # 生成 bash/zsh/fish 适配器、原生别名函数与补全
│   │   ├── update.go           # Release 版本检查、SHA-256 校验与解压自更新
│   │   └── update_test.go      # 基于 httptest 的离线自更新单测
│   ├── config/
│   │   ├── config.go           # 通用 yaml.v3 按节解码与写回（LoadRaw / LoadSection / SaveSection / FormatYAML）
│   │   └── config_test.go      # YAML 按节读写、键名大小写/点号保留与格式化测试
│   ├── daemon/
│   │   ├── autostart.go        # 跨平台开机自启服务托管（macOS LaunchAgent plist / Linux systemd --user unit）
│   │   ├── autostart_test.go   # 开机自启参数校验、plist/unit 生成与启停卸载测试
│   │   ├── daemon.go           # Setsid 后台进程拉起、就绪握手、状态持久化与 SIGTERM/SIGKILL 停止
│   │   └── daemon_test.go      # 后台进程状态清理、停止与失败日志回显测试
│   ├── executil/
│   │   ├── command.go          # 直接启动子进程并透传标准流
│   │   ├── pipeline.go         # 原生 OS 管道连接（真实 *os.File 直传保留 TTY）
│   │   └── runtime.go          # 退出码边界与 250 协议切目录
│   ├── fsutil/
│   │   ├── file.go             # 同目录临时文件 + Sync + 原子替换与 EXDEV 跨卷判定
│   │   ├── lock.go             # gofrs/flock 跨进程文件锁
│   │   └── lock_test.go        # 子进程锁互斥测试
│   └── registry/
│       └── registry.go         # 命令自注册表（Spec / Register / All / ConfigDocs）
├── scripts/
│   └── install.sh              # Unix 在线安装引导脚本
├── tests/
│   └── e2e_test.go             # 真实 bash/zsh/fish 端到端集成测试
├── Makefile
├── go.mod
├── go.sum
└── main.go
```
