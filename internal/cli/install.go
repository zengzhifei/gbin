package cli

import (
	"github.com/spf13/cobra"

	"github.com/zengzhifei/gbin/internal/installer"
)

// Install 创建安装入口，读取状态目录中的别名并在安装时生成原生 Shell 函数。
func Install(home string, root *cobra.Command, business []*cobra.Command) *cobra.Command {
	opts := installer.Options{Home: home}
	setup := &cobra.Command{
		Use:     "install",
		Short:   "安装程序、快捷入口和 Shell 集成",
		Example: "  gbin install\n  gbin install --dry-run\n  gbin install --shell zsh",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			defs, err := installer.LoadAliases(home)
			if err != nil {
				return err
			}
			aliases, err := installer.ResolveAliases(defs, installer.BuiltinNames(business))
			if err != nil {
				return err
			}
			return installer.Install(opts, root, business, aliases, cmd.OutOrStdout())
		},
	}
	setup.Flags().StringVar(&opts.Shell, "shell", "auto", "Shell 类型：auto（自动识别）、bash、zsh、fish、powershell 或 none（不集成）")
	setup.Flags().StringVar(&opts.Profile, "profile", "", "指定 Shell 启动文件（PowerShell 请使用 $PROFILE 路径）")
	setup.Flags().BoolVar(&opts.DryRun, "dry-run", false, "仅预览安装计划，不修改文件")

	return setup
}
