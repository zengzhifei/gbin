package cli

import (
	"github.com/spf13/cobra"

	"github.com/zengzhifei/gbin/internal/installer"
)

// Uninstall 仅删除安装清单中属于本工具的文件，保留用户配置及历史。
func Uninstall(home string) *cobra.Command {
	dryUninstall := false
	remove := &cobra.Command{
		Use:     "uninstall",
		Short:   "卸载受管安装文件，保留用户配置和历史",
		Example: "  gbin uninstall --dry-run\n  gbin uninstall",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return installer.Uninstall(home, dryUninstall, cmd.OutOrStdout())
		},
	}
	remove.Flags().BoolVar(&dryUninstall, "dry-run", false, "仅预览卸载计划，不修改文件")

	return remove
}
