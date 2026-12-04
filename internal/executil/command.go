// Package executil 提供通用执行能力：子进程直接启动、原生管道和父 Shell 切目录协议。
package executil

import (
	"os/exec"

	"github.com/spf13/cobra"
)

// RunProgram 直接启动程序，不拼接 Shell 字符串；空格、引号和 $() 都只作为普通参数传递。
// 继承三个标准流，以保留交互式程序的终端能力。
func RunProgram(cmd *cobra.Command, program string, args ...string) error {
	// args ...string 是可变参数；args... 将切片展开为多个参数，而不是拼成一条命令文本。
	p := exec.CommandContext(cmd.Context(), program, args...)
	p.Stdin = cmd.InOrStdin()
	p.Stdout = cmd.OutOrStdout()
	p.Stderr = cmd.ErrOrStderr()
	return p.Run()
}
