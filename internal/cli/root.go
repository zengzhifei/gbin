// Package cli 组装核心业务命令与框架自带管理子命令，并提供进程入口与快捷入口分发。
package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	_ "github.com/zengzhifei/gbin/commands"
	"github.com/zengzhifei/gbin/internal/config"
	"github.com/zengzhifei/gbin/internal/executil"
	"github.com/zengzhifei/gbin/internal/installer"
	"github.com/zengzhifei/gbin/internal/registry"
)

const (
	groupBusiness = "business"
	groupManage   = "manage"
)

// Execute 是进程唯一入口，把执行权交给通用运行时，由其统一处理退出码与错误输出。
func Execute(version string) int {
	return executil.Execute(func(ctx context.Context) error { return execute(ctx, version) })
}

func execute(ctx context.Context, version string) error {
	root, err := newRoot(version)
	if err != nil {
		return err
	}
	// 同一个二进制同时支持 gbin 子命令与 Unix 的带后缀快捷入口。
	// os.Args[0] 是启动时使用的程序名：通过 scd-go 软链启动时，仍能识别该入口。
	name := strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe")
	if name != "gbin" && strings.HasSuffix(name, installer.CommandSuffix) {
		expected := strings.TrimSuffix(name, installer.CommandSuffix)
		for _, cmd := range businessCommands(root) {
			if cmd.Name() != expected {
				continue
			}
			// 把匹配命令从 gbin 根节点摘下，作为本次入口。它的子命令和运行钩子仍保留。
			root.RemoveCommand(cmd)
			cmd.GroupID = ""
			use := strings.SplitN(cmd.Use, " ", 2)
			cmd.Use = name
			if len(use) == 2 {
				cmd.Use += " " + use[1]
			}
			cmd.SilenceUsage, cmd.SilenceErrors = true, true
			cmd.SetArgs(os.Args[1:])
			return cmd.ExecuteContext(ctx)
		}
		return fmt.Errorf("unknown shortcut %q", name)
	}
	return root.ExecuteContext(ctx)
}

// newRoot 组装命令树：自动收集 commands/ 中自注册的业务命令 + 框架管理子命令。
// 构建命令树阶段不读取用户 YAML，确保 saferm、help 和 uninstall 零配置 I/O 且不受坏配置阻塞。
func newRoot(version string) (*cobra.Command, error) {
	root := &cobra.Command{
		Use:           "gbin",
		Short:         "跨平台开发工具集",
		Version:       version,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.CompletionOptions.DisableDefaultCmd = true
	root.SetVersionTemplate("gbin {{.Version}}\n")
	root.AddGroup(
		&cobra.Group{ID: groupManage, Title: "管理命令:"},
		&cobra.Group{ID: groupBusiness, Title: "业务命令:"},
	)
	root.SetHelpCommandGroupID(groupManage)

	business := registry.All()
	for _, cmd := range business {
		cmd.GroupID = groupBusiness
		root.AddCommand(cmd)
	}

	home, err := config.Home()
	if err != nil {
		return nil, err
	}
	manage := []*cobra.Command{
		Alias(home, root, business),
		Install(home, root, business),
		Uninstall(home),
		Config(business),
	}
	for _, cmd := range manage {
		cmd.GroupID = groupManage
		root.AddCommand(cmd)
	}

	return root, nil
}

// businessCommands 返回所有内置业务命令，不包含框架内置入口。
func businessCommands(root *cobra.Command) []*cobra.Command {
	reserved := map[string]bool{
		"help":      true,
		"install":   true,
		"uninstall": true,
		"config":    true,
		"alias":     true,
	}
	var out []*cobra.Command
	for _, cmd := range root.Commands() {
		if !reserved[cmd.Name()] {
			out = append(out, cmd)
		}
	}
	return out
}
