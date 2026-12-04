// 执行运行时统一处理退出码和 Shell 适配协议。
// 业务通过执行状态请求 Shell 能力，正常成功仍返回 nil，不借助错误表达成功动作。
package executil

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/spf13/cobra"
)

const (
	// 250 是 Go 与父 Shell 的约定：成功选出了目录，接下来由 Shell 执行 cd。
	DirectoryExitCode = 250
	ShellActionKey    = "shell-action"
	DirectoryAction   = "cd"
	shellResultFlag   = "shell-result"
)

// 空结构体专门作为 context 键，避免与其他包的字符串键意外冲突。
type executionKey struct{}
type execution struct{ exitCode int }

// 这是进程退出码的唯一边界：普通错误输出到 stderr 并返回 1，正常操作返回状态中记录的码。
// 状态放在 context 中传递，框架不需要知道 scd 或任何其他业务名字。
func Execute(run func(context.Context) error) int {
	state := &execution{}
	// context 携带本次执行状态；存入指针后，业务修改的 exitCode 能被 Execute 读取。
	ctx := context.WithValue(context.Background(), executionKey{}, state)
	if err := run(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "gbin:", err)
		// 直接调用的外部程序保留原始非零退出码，使脚本可区分不同失败原因。
		// * 表示指针类型。errors.As 会沿包装错误链查找子进程错误，并填入 processError。
		var processError *exec.ExitError
		if errors.As(err, &processError) && processError.ExitCode() > 0 {
			return processError.ExitCode()
		}
		return 1
	}
	return state.exitCode
}

// 命令声明“需要父 Shell 切目录”的能力，安装器根据注解生成适配器。
// 隐藏参数只用于适配器和二进制之间的协议，不作为普通用户选项展示。
func EnableDirectoryChange(cmd *cobra.Command) {
	if cmd.Annotations == nil {
		cmd.Annotations = map[string]string{}
	}
	// Annotations 是字符串键值表，只声明命令具备的能力；安装器据此生成对应 Shell 函数。
	cmd.Annotations[ShellActionKey] = DirectoryAction
	cmd.PersistentFlags().Bool(shellResultFlag, false, "向 Shell 适配器返回目标目录")
	_ = cmd.PersistentFlags().MarkHidden(shellResultFlag)
}

// 直接执行二进制时仅输出路径；从适配器调用时，输出路径并记录约定退出码。
// Go 子进程不能修改父进程目录；真正的 builtin cd 在安装生成的 Shell 函数内执行。
func ChangeDirectory(cmd *cobra.Command, path string) error {
	shellResult, err := cmd.Flags().GetBool(shellResultFlag)
	if err != nil {
		return err
	}
	if !shellResult {
		_, err := fmt.Fprintln(cmd.OutOrStdout(), path)
		return err
	}
	// 类型断言的第二个结果 ok 表示类型是否匹配；使用双返回值可避免断言失败时 panic。
	state, ok := cmd.Context().Value(executionKey{}).(*execution)
	if !ok {
		return fmt.Errorf("shell actions must execute through executil.Execute")
	}
	// Shell 的 $(...) 会删除尾部换行；补一个目录分隔符，让文件名末尾的换行不再处于输出末尾。
	if !strings.HasSuffix(path, string(os.PathSeparator)) {
		path += string(os.PathSeparator)
	}
	if _, err := fmt.Fprintln(cmd.OutOrStdout(), path); err != nil {
		return err
	}
	// 通过共享状态请求 Shell 操作，返回 nil 仍表示业务执行成功；不把成功动作伪装为 error。
	state.exitCode = DirectoryExitCode
	return nil
}
