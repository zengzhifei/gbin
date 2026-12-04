package cli

import (
	"fmt"
	"sort"
	"strings"

	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"

	"github.com/zengzhifei/gbin/internal/config"
	"github.com/zengzhifei/gbin/internal/installer"
	"github.com/zengzhifei/gbin/internal/registry"
)

// Config 提供配置路径查询、当前配置展示与命令配置格式说明。
func Config(business []*cobra.Command) *cobra.Command {
	cfg := &cobra.Command{
		Use:   "config",
		Short: "查看配置路径、内容及命令配置格式说明",
	}
	cfg.AddCommand(&cobra.Command{
		Use:   "path",
		Short: "显示用户配置文件路径",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			path, err := config.Path()
			if err != nil {
				return err
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), path)
			return err
		},
	})
	cfg.AddCommand(&cobra.Command{
		Use:     "show [命令名]",
		Short:   "显示用户 YAML 配置内容（可按命令过滤）",
		Example: "  gbin config show\n  gbin config show runcmd\n  gbin config show scd",
		Args:    cobra.MaximumNArgs(1),
		ValidArgsFunction: func(_ *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
			if len(args) > 0 {
				return nil, cobra.ShellCompDirectiveNoFileComp
			}
			seen := map[string]bool{}
			for name := range registry.ConfigDocs() {
				seen[name] = true
			}
			if sections, err := config.LoadRawDefault(); err == nil {
				for name := range sections {
					seen[name] = true
				}
			}
			var names []string
			for name := range seen {
				if strings.HasPrefix(name, toComplete) {
					names = append(names, name)
				}
			}
			sort.Strings(names)
			return names, cobra.ShellCompDirectiveNoFileComp
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			sections, err := config.LoadRawDefault()
			if err != nil {
				return err
			}
			if len(args) == 1 {
				name := args[0]
				if node, ok := sections[name]; ok {
					data, err := config.FormatYAML(map[string]yaml.Node{name: node})
					if err != nil {
						return err
					}
					_, err = cmd.OutOrStdout().Write(data)
					return err
				}
				if _, ok := registry.ConfigDocs()[name]; ok {
					_, err := fmt.Fprintf(cmd.OutOrStdout(), "命令 %s 尚未配置（运行 gbin config example %s 查看格式）\n", name, name)
					return err
				}
				if installer.BuiltinNames(business)[name] {
					_, err := fmt.Fprintf(cmd.OutOrStdout(), "命令 %s 无需配置\n", name)
					return err
				}
				return fmt.Errorf("unknown command %q", name)
			}
			data, err := config.FormatYAML(sections)
			if err != nil {
				return err
			}
			_, err = cmd.OutOrStdout().Write(data)
			return err
		},
	})

	exampleCmd := &cobra.Command{
		Use:     "example [命令名]",
		Short:   "输出命令配置格式示例与说明",
		Example: "  gbin config example\n  gbin config example runcmd\n  gbin config example scd",
		Args:    cobra.MaximumNArgs(1),
		ValidArgsFunction: func(_ *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
			if len(args) > 0 {
				return nil, cobra.ShellCompDirectiveNoFileComp
			}
			docs := registry.ConfigDocs()
			var names []string
			for name := range docs {
				if strings.HasPrefix(name, toComplete) {
					names = append(names, name)
				}
			}
			sort.Strings(names)
			return names, cobra.ShellCompDirectiveNoFileComp
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			docs := registry.ConfigDocs()
			if len(args) == 1 {
				name := args[0]
				if doc, ok := docs[name]; ok {
					_, err := fmt.Fprintln(cmd.OutOrStdout(), strings.TrimSpace(doc))
					return err
				}
				if installer.BuiltinNames(business)[name] {
					_, err := fmt.Fprintf(cmd.OutOrStdout(), "命令 %s 无需配置\n", name)
					return err
				}
				return fmt.Errorf("unknown command %q", name)
			}
			if len(docs) == 0 {
				_, err := fmt.Fprintln(cmd.OutOrStdout(), "当前没有任何需要配置的命令")
				return err
			}
			names := make([]string, 0, len(docs))
			for name := range docs {
				names = append(names, name)
			}
			sort.Strings(names)
			var b strings.Builder
			b.WriteString("# 示例配置：按需复制到 ~/.gbin_config.yml（运行 gbin config path 查看路径）\n")
			for _, name := range names {
				b.WriteByte('\n')
				b.WriteString(strings.TrimSpace(docs[name]))
				b.WriteByte('\n')
			}
			_, err := fmt.Fprint(cmd.OutOrStdout(), b.String())
			return err
		},
	}
	cfg.AddCommand(exampleCmd)

	return cfg
}
