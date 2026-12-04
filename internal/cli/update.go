package cli

import (
	"github.com/spf13/cobra"

	"github.com/zengzhifei/gbin/internal/installer"
)

// Update 创建自更新入口，从 GitHub Release（或镜像环境变量）拉取新版本并保留既有集成配置。
func Update(home, version string) *cobra.Command {
	var (
		checkOnly     bool
		targetVersion string
		force         bool
	)
	cmd := &cobra.Command{
		Use:     "update",
		Short:   "检查并更新到最新 Release 版本",
		Example: "  gbin update\n  gbin update --check\n  gbin update --version v1.0.0\n  gbin update --force",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return installer.Update(cmd.Context(), installer.UpdateOptions{
				Home:           home,
				CurrentVersion: version,
				TargetVersion:  targetVersion,
				CheckOnly:      checkOnly,
				Force:          force,
			}, cmd.OutOrStdout())
		},
	}
	cmd.Flags().BoolVar(&checkOnly, "check", false, "仅检查最新版本，不下载安装")
	cmd.Flags().StringVar(&targetVersion, "version", "", "指定目标版本（例如 v1.0.0），默认 latest")
	cmd.Flags().BoolVar(&force, "force", false, "即使版本相同也强制重新安装")

	return cmd
}
