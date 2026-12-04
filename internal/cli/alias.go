package cli

import (
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"github.com/zengzhifei/gbin/internal/fsutil"
	"github.com/zengzhifei/gbin/internal/installer"
)

// Alias 提供运行时原生 Shell 别名的查看、设置与删除，持久化到 ~/.gbin/state/aliases.json。
// 已安装 Shell 集成时同步刷新 init.*，由父 Shell 适配器自动重载使其立即生效。
func Alias(home string, root *cobra.Command, business []*cobra.Command) *cobra.Command {
	aliasCmd := &cobra.Command{
		Use:     "alias",
		Short:   "管理原生 Shell 命令别名（list / set / rm）",
		Long:    "将常用命令保存为原生 Shell 函数。新增或删除后会自动刷新 Shell 集成，在已安装的终端中立即生效。",
		Example: "  gbin alias list\n  gbin alias set s -- scd\n  gbin alias set rmf -- saferm -rf\n  gbin alias set gt -- git status\n  gbin alias rm gt",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return printAliases(home, cmd.OutOrStdout())
		},
	}

	listCmd := &cobra.Command{
		Use:   "list",
		Short: "列出所有已配置的别名",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return printAliases(home, cmd.OutOrStdout())
		},
	}

	setCmd := &cobra.Command{
		Use:     "set <别名> [--] <目标命令> [参数...]",
		Short:   "新增或更新一个原生 Shell 别名",
		Example: "  gbin alias set s -- scd\n  gbin alias set rmf saferm -rf\n  gbin alias set gt -- git status",
		Args:    cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			targetArgs := args[1:]
			// SetInterspersed(false) 会把首个位置参数之后的 "--" 原样保留，这里兼容两种写法。
			if len(targetArgs) > 0 && targetArgs[0] == "--" {
				targetArgs = targetArgs[1:]
			}
			if len(targetArgs) == 0 {
				return fmt.Errorf("alias %s needs a target command", name)
			}

			var installed bool
			err := fsutil.WithLock(installer.AliasStorePath(home)+".lock", func() error {
				defs, err := installer.LoadAliases(home)
				if err != nil {
					return err
				}
				defs[name] = append([]string(nil), targetArgs...)
				resolved, err := installer.ResolveAliases(defs, installer.BuiltinNames(business))
				if err != nil {
					return err
				}
				if err := installer.SaveAliases(home, defs); err != nil {
					return err
				}
				installed, err = installer.RefreshIfInstalled(home, root, business, resolved)
				return err
			})
			if err != nil {
				return err
			}
			return writeAliasMutationStatus(cmd.OutOrStdout(), fmt.Sprintf("已设置别名 %s -> %s", name, strings.Join(targetArgs, " ")), installed)
		},
	}
	// 阻止 pflag 解析目标命令后面的参数（如 saferm -rf、scd --list 10）。
	setCmd.Flags().SetInterspersed(false)

	rmCmd := &cobra.Command{
		Use:     "rm <别名>",
		Short:   "删除指定别名",
		Example: "  gbin alias rm gt",
		Args:    cobra.ExactArgs(1),
		ValidArgsFunction: func(_ *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
			if len(args) > 0 {
				return nil, cobra.ShellCompDirectiveNoFileComp
			}
			defs, err := installer.LoadAliases(home)
			if err != nil {
				return nil, cobra.ShellCompDirectiveNoFileComp
			}
			var names []string
			for name := range defs {
				if strings.HasPrefix(name, toComplete) {
					names = append(names, name)
				}
			}
			sort.Strings(names)
			return names, cobra.ShellCompDirectiveNoFileComp
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			var installed bool
			err := fsutil.WithLock(installer.AliasStorePath(home)+".lock", func() error {
				defs, err := installer.LoadAliases(home)
				if err != nil {
					return err
				}
				if _, ok := defs[name]; !ok {
					return fmt.Errorf("alias %q not found", name)
				}
				delete(defs, name)
				resolved, err := installer.ResolveAliases(defs, installer.BuiltinNames(business))
				if err != nil {
					return err
				}
				if err := installer.SaveAliases(home, defs); err != nil {
					return err
				}
				installed, err = installer.RefreshIfInstalled(home, root, business, resolved)
				return err
			})
			if err != nil {
				return err
			}
			return writeAliasMutationStatus(cmd.OutOrStdout(), fmt.Sprintf("已删除别名 %s", name), installed)
		},
	}

	aliasCmd.AddCommand(listCmd, setCmd, rmCmd)
	return aliasCmd
}

func printAliases(home string, out io.Writer) error {
	defs, err := installer.LoadAliases(home)
	if err != nil {
		return err
	}
	if len(defs) == 0 {
		_, err := fmt.Fprintln(out, "未配置任何别名")
		return err
	}
	names := make([]string, 0, len(defs))
	for name := range defs {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if _, err := fmt.Fprintf(out, "%s\t%s\n", name, strings.Join(defs[name], " ")); err != nil {
			return err
		}
	}
	return nil
}

func writeAliasMutationStatus(out io.Writer, action string, installed bool) error {
	if installed {
		_, err := fmt.Fprintln(out, action)
		return err
	}
	_, err := fmt.Fprintf(out, "%s（尚未安装 Shell 集成，运行 gbin install 后生效）\n", action)
	return err
}
