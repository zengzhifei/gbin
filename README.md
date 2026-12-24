# gbin

跨平台命令行效率工具集，支持 macOS 与 Linux，单个可执行文件即可运行。

## 安装方式

### 1. 一键脚本安装（推荐，通过 GitHub Release）

```sh
curl -fsSL https://raw.githubusercontent.com/zengzhifei/gbin/main/scripts/install.sh | sh
```

> 可通过环境变量 `GBIN_VERSION=vX.Y.Z` 指定安装版本，默认安装最新 Release，并自动校验 SHA-256。

### 2. 手动下载 Release 包安装

适用于离线环境或不方便执行在线脚本的场景：从 [GitHub Releases](https://github.com/zengzhifei/gbin/releases) 下载对应系统的 `gbin-vX.Y.Z-<os>-<arch>.tar.gz`，解压后安装：

```sh
tar -xzf gbin-vX.Y.Z-<os>-<arch>.tar.gz
cd gbin-vX.Y.Z-<os>-<arch>
xattr -d com.apple.quarantine ./gbin   # 仅 macOS 需要：解除浏览器下载的隔离属性
./gbin install --dry-run              # 可选：预览安装计划，不修改文件
./gbin install                        # 安装到 ~/.gbin 并写入 Shell 启动文件
```

> **macOS 安全提示**：Release 产物未经过 Apple 签名与公证，通过浏览器下载后直接运行 `./gbin` 可能会触发 Gatekeeper 拦截（“无法验证开发者”）。除上述 `xattr -d com.apple.quarantine ./gbin` 命令外，也可在「系统设置 → 隐私与安全性」中点击“仍要打开”。

安装完成后，按终端高亮打印的 `source` 命令执行即可在当前终端立即生效（例如 zsh 执行 `source ~/.gbin/shell/init.zsh`），之后新开终端会自动加载。

可选安装参数：
- `--shell bash|zsh|fish|none`：指定目标 Shell（默认 `auto` 自动识别）
- `--profile PATH`：指定写入加载代码的 Shell 启动文件

> 如需从源码自行构建，可在仓库根目录执行 `make build && ./dist/gbin install`。

### 3. 更新

```sh
gbin update                  # 自动检查、校验 SHA-256 并更新到最新 Release
gbin update --check          # 仅检查是否有新版本
gbin update --version v1.0.0 # 更新或回退到指定版本
```

> 默认从 `zengzhifei/gbin` 的 GitHub Release 下载，可通过环境变量 `GBIN_RELEASE_BASE_URL` 指定镜像前缀，或用 `GBIN_REPO` 指定仓库。

### 4. 卸载

```sh
gbin uninstall --dry-run   # 预览卸载计划
gbin uninstall             # 删除受管二进制、软链、补全和启动文件区块
```

卸载会完整保留你的配置文件 `~/.gbin_config.yml` 和历史数据 `~/.gbin/state/`。

## 使用方法

支持 `gbin <命令>`（如 `gbin scd`）和直接调用 `<命令>`（如 `scd`、`saferm`、`runcmd`、`sdu`、`httpfs`、`xrun`、`ipinfo`、`aiusage`、`ghfast`、`pigeon`）两种方式，并自动安装命令行 Tab 补全。

### saferm

```sh
gbin saferm ./file.txt ./dir        # 移入回收站
gbin saferm -rf ./dir               # 兼容 rm -rf 参数（-f 忽略不存在文件）
gbin saferm --raw ./temp.log        # 跳过回收站直接永久删除
gbin saferm list                    # 查看回收站列表与 ID
gbin saferm restore <ID>            # 恢复到原路径（不覆盖已有文件）
gbin saferm clean --ago 7           # 预览 7 天前的过期回收项
gbin saferm clean --ago 7 --apply   # 永久清理过期回收项
```

### scd

```sh
gbin scd ./project                  # 进入目录并记录访问历史
gbin scd github/gbin                # 多段路径关键词匹配并直接切换目录
gbin scd --list 0                   # 查看全部目录历史与 ID
gbin scd --query project            # 按关键词筛选历史记录
gbin scd set-count 1 20             # 调整指定记录权重
gbin scd --delete 1                 # 删除指定历史记录
```

### runcmd

```sh
gbin runcmd list                    # 查看已配置的任务列表
gbin runcmd --dry-run logs host 100 # 预览替换参数后的命令计划（不实际执行）
gbin runcmd logs host 100 app       # 按顺序替换占位符 {} 并执行（支持原生管道与交互）
```

### sdu

```sh
gbin sdu                            # 按实际磁盘占用倒序分析当前目录
gbin sdu /var/log -d 2              # 指定目标路径并展开 2 层深度
gbin sdu -n 10 -m 10M               # 仅显示前 10 个且大于等于 10MiB 的条目
gbin sdu -D                         # 仅展示目录，不单独列出文件
gbin sdu -e .git -e node_modules    # 排除指定目录或匹配模式
```

### httpfs

```sh
gbin httpfs                         # 以当前目录启动文件服务（默认 8899 端口）
gbin httpfs ./dist -p 8080 -d       # 指定目录和端口并后台运行
gbin httpfs --user admin --pass 123 # 启用 HTTP Basic Auth 认证
gbin httpfs --read-only             # 只读模式，禁用网页上传
gbin httpfs list                    # 查看运行中的实例（密码默认脱敏）
gbin httpfs list --show-pass        # 查看运行中的实例与明文账号密码
gbin httpfs stop                    # 关闭单个实例（多实例可指定端口/PID 或 --all）
```

### xrun

```sh
gbin xrun -c 5 -n 20 -i 200ms "curl -sf http://localhost:8080/health"  # 最多 5 并发、每 200ms 派发 1 次共探测 20 次
gbin xrun -c 4 -n 10 -- echo "任务 {#}"                                # 用 {#} 引用 1..N 任务序号
cat hosts.txt | gbin xrun -c 8 --tag ssh {} uptime                    # 从管道按行读取并用 --tag 标记输出
gbin xrun -c 4 -f urls.txt -t 5s curl -fsSL                           # 从文件读取输入（未写 {} 自动追加到末尾）
gbin xrun -c 4 -f hosts.txt --fail-fast ping -c 1 {}                  # 任一任务失败立即取消剩余任务
```

### ipinfo

```sh
gbin ipinfo                         # 查看本机活跃网卡 IPv4/IPv6 地址
gbin ipinfo -a                      # 查看全部网卡（含回环、未启用及链路本地地址）
gbin ipinfo -p -4                   # 查询公网出口 IPv4 地址（同时探测直连与代理出口）
gbin ipinfo -p -g                   # 查询本机公网出口 IP（直连+代理）及归属地、运营商、ASN
gbin ipinfo -g 8.8.8.8              # 查询指定公网 IP 的归属地、运营商与 ASN
gbin ipinfo 192.168.1.10/24         # 解析 IPv4 CIDR 网段、掩码与可用范围
gbin ipinfo 2001:db8::1/64 --json   # 以 JSON 格式输出子网或地址信息
```

### aiusage

```sh
gbin aiusage agy                    # 查看 Antigravity 最近 20 个会话的 Token 与缓存统计
gbin aiusage codex                  # 查看 Codex 最近 20 个未压缩会话的 Token 与缓存统计
gbin aiusage agy --by day           # 按天汇总查看每日 Token 消耗与缓存命中率
gbin aiusage codex --by model -d 7  # 查看近 7 天 Codex 各模型 Token 分布
gbin aiusage agy --id d0f87b        # 下钻查看指定会话每一步的缓存波动、子代理及 MCP/Skill 明细
gbin aiusage agy --flat --json      # 拆分展示主会话与子代理并输出 JSON
gbin aiusage agy --web              # 启动本地实时统计网页仪表盘（默认 127.0.0.1:8910，顶部支持 Tab 切换 AGY / CODEX）
gbin aiusage codex --web            # 启动仪表盘并默认打开 CODEX 标签页
gbin aiusage agy --daemon           # 后台启动本地实时统计网页仪表盘（自动启用 --web）
gbin aiusage agy --status           # 查看后台仪表盘运行状态
gbin aiusage agy --stop             # 停止后台运行的仪表盘
```

### ghfast

```sh
gbin ghfast                         # 查看当前 GitHub 加速状态总览与过期提醒
gbin ghfast hosts                   # 多源拉取、并发测速优选并更新 /etc/hosts 受管区块（按需 sudo）
gbin ghfast hosts update --dry-run  # 预览将写入的受管区块，不修改 /etc/hosts（免 sudo）
gbin ghfast hosts update --no-test  # 跳过测速，按源顺序直接生成并写入
gbin ghfast hosts test              # 仅拉取并测速展示各域名最优 IP 与延迟（免 sudo）
gbin ghfast hosts clean             # 清除 /etc/hosts 中的受管区块并刷新 DNS 缓存
```

### pigeon

```sh
gbin pigeon "构建完成"                                    # 发送消息到默认渠道
gbin pigeon -c work_wx,me_mail -t "告警" "磁盘使用率 >90%" # 指定多个渠道同时发送
tail -n 20 app.log | gbin pigeon -t "错误日志"             # 从标准输入管道读取正文发送
gbin pigeon --md -t "构建报告" -f ./report.md              # 以 Markdown 格式发送文件内容
gbin pigeon --dry-run -c me_mail "测试消息"                # 预览发送目标与内容（不实际发送）
gbin pigeon list                                          # 查看已配置渠道（敏感信息自动脱敏）
```

> 支持企业微信机器人、邮件（SMTP，含 SMTPS/STARTTLS）、钉钉机器人、飞书机器人及通用 Webhook，可通过 `gbin config example pigeon` 查看配置格式。

### 服务总览与开机自启（`gbin ps`）

```sh
gbin ps                                                           # 查看所有运行中的 gbin 服务（含前台与后台）
gbin ps --json                                                    # 以 JSON 格式输出运行中的服务列表
gbin ps --stop 12345                                              # 按 PID 停止指定 gbin 服务
gbin ps --stop-all                                                # 停止全部运行中的 gbin 服务
gbin ps autostart                                                 # 查看已配置的开机自启服务（macOS launchd / Linux systemd --user）
gbin ps autostart add aiusage -- aiusage agy --web                # 注册开机自启服务并立即启动（需使用前台模式，勿传 -d/--daemon）
gbin ps autostart add --keep-alive files -- httpfs ./dist -p 8080 # 开启异常退出自动拉起
gbin ps autostart rm aiusage                                      # 停止并移除指定开机自启服务
```

### 别名管理（`gbin alias`）

```sh
gbin alias list                     # 查看当前全部别名（等价于 gbin alias）
gbin alias set s -- scd             # 为内部命令创建别名（保留切目录能力）
gbin alias set rmf saferm -rf       # 也可省略 --，透传默认参数
gbin alias set gt -- git status     # 为外部命令创建原生 Shell 函数别名
gbin alias rm gt                    # 删除别名
```

在已安装 Shell 集成的终端中执行 `gbin alias set` 或 `gbin alias rm` 后会自动重载配置，当前终端立即生效。

### 配置管理（`gbin config`）

```sh
gbin config edit                    # 用 $EDITOR 编辑 ~/.gbin_config.yml 并自动校验 YAML
gbin config edit runcmd             # 仅编辑 runcmd 配置节，退出后自动校验并合并写回
gbin config path                    # 查看配置文件路径（~/.gbin_config.yml）
gbin config show                    # 查看当前完整配置
gbin config show runcmd             # 查看指定命令的当前配置
gbin config example                 # 查看所有命令的配置格式示例与中文说明
gbin config example runcmd          # 查看指定命令的配置格式示例
```

修改 `~/.gbin_config.yml` 后立即生效，无需重启终端。
