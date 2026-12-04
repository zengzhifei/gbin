package main

import (
	"os"

	"github.com/zengzhifei/gbin/internal/cli"
)

// 普通 go build 的版本号为 dev；发布流程用链接参数 -X 在构建时替换它。
var version = "dev"

func main() {
	// main 只负责交还进程退出码；配置、分发及 Shell 能力都由通用框架处理。
	// Go 从内到外求值：先完整执行 Execute，再把返回的整数交给操作系统。
	// 0 通常表示成功，非 0 表示失败或框架协议；os.Exit 会立即退出，不执行尚未运行的 defer。
	os.Exit(cli.Execute(version))
}
