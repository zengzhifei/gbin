package cli

import (
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"

	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"

	"github.com/zengzhifei/gbin/internal/config"
	"github.com/zengzhifei/gbin/internal/fsutil"
	"github.com/zengzhifei/gbin/internal/installer"
	"github.com/zengzhifei/gbin/internal/registry"
)

// Config 提供配置路径查询、当前配置展示、示例说明与按节编辑校验入口。
func Config(business []*cobra.Command) *cobra.Command {
	cfg := &cobra.Command{
		Use:   "config",
		Short: "查看配置路径、内容、示例及编辑配置",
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
		Use:               "show [命令名]",
		Short:             "显示用户 YAML 配置内容（可按命令过滤）",
		Example:           "  gbin config show\n  gbin config show runcmd\n  gbin config show scd",
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: completeSectionNames,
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

	editCmd := &cobra.Command{
		Use:               "edit [命令名]",
		Short:             "用外部编辑器编辑全部或指定命令配置，并自动校验写回",
		Example:           "  gbin config edit\n  gbin config edit runcmd\n  gbin config edit scd",
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: completeSectionNames,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 1 {
				return editConfigSection(cmd, args[0], business)
			}
			return openConfigInEditor(cmd)
		},
	}
	cfg.AddCommand(editCmd)

	return cfg
}

func completeSectionNames(_ *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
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
}

func editConfigSection(cmd *cobra.Command, name string, business []*cobra.Command) error {
	sections, err := config.LoadRawDefault()
	if err != nil {
		return err
	}
	doc, hasDoc := registry.ConfigDocs()[name]
	existingNode, hasExisting := sections[name]
	if !hasDoc && !hasExisting {
		if installer.BuiltinNames(business)[name] {
			_, err := fmt.Fprintf(cmd.OutOrStdout(), "命令 %s 无需配置\n", name)
			return err
		}
		return fmt.Errorf("unknown command %q", name)
	}

	var buf strings.Builder
	fmt.Fprintf(&buf, "# 正在编辑 %s 配置节；保存后将自动校验并合并写回 ~/.gbin_config.yml（删除全部非注释内容可移除该节）\n", name)
	if hasDoc {
		buf.WriteByte('\n')
		writeCommentedDoc(&buf, doc)
	}
	buf.WriteByte('\n')
	if hasExisting {
		formatted, err := config.FormatYAML(map[string]yaml.Node{name: existingNode})
		if err != nil {
			return err
		}
		buf.Write(formatted)
	}

	tmp, err := os.CreateTemp("", "gbin-config-*.yml")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)

	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.WriteString(buf.String()); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}

	if err := runEditor(cmd, tmpPath); err != nil {
		return err
	}

	edited, err := config.LoadRaw(tmpPath)
	if err != nil {
		return fmt.Errorf("配置校验失败: %w", err)
	}
	cfgPath, err := config.Path()
	if err != nil {
		return err
	}
	if len(edited) == 0 {
		if hasExisting {
			if err := config.SaveSection(name, nil); err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "已移除 %s 配置节: %s\n", name, cfgPath)
			return err
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "未修改 %s 配置\n", name)
		return err
	}
	for key := range edited {
		if key != name {
			return fmt.Errorf("只能编辑顶层配置节 %q，发现意外配置节 %q", name, key)
		}
	}
	if err := config.SaveSection(name, edited[name]); err != nil {
		return err
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "已更新 %s 配置节: %s\n", name, cfgPath)
	return err
}

func openConfigInEditor(cmd *cobra.Command) error {
	cfgPath, err := config.Path()
	if err != nil {
		return err
	}
	if _, statErr := os.Stat(cfgPath); os.IsNotExist(statErr) {
		if err := fsutil.Write(cfgPath, []byte(commentedConfigTemplate()), 0o600); err != nil {
			return err
		}
	} else if statErr != nil {
		return statErr
	}

	if err := runEditor(cmd, cfgPath); err != nil {
		return err
	}
	if _, err := config.LoadRaw(cfgPath); err != nil {
		return fmt.Errorf("配置校验失败: %w", err)
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "已校验并保存配置: %s\n", cfgPath)
	return err
}

func runEditor(cmd *cobra.Command, targetPath string) error {
	editor := strings.TrimSpace(os.Getenv("VISUAL"))
	if editor == "" {
		editor = strings.TrimSpace(os.Getenv("EDITOR"))
	}
	fields := strings.Fields(editor)
	if len(fields) == 0 {
		fields = []string{"vi"}
	}

	editExec := exec.CommandContext(cmd.Context(), fields[0], append(fields[1:], targetPath)...)
	editExec.Stdin = cmd.InOrStdin()
	editExec.Stdout = cmd.OutOrStdout()
	editExec.Stderr = cmd.ErrOrStderr()
	if err := editExec.Run(); err != nil {
		return fmt.Errorf("editor failed: %w", err)
	}
	return nil
}

func commentedConfigTemplate() string {
	docs := registry.ConfigDocs()
	names := make([]string, 0, len(docs))
	for name := range docs {
		names = append(names, name)
	}
	sort.Strings(names)

	var b strings.Builder
	b.WriteString("# gbin 用户配置文件（按需取消注释并修改）\n")
	for _, name := range names {
		b.WriteByte('\n')
		writeCommentedDoc(&b, docs[name])
	}
	return b.String()
}

func writeCommentedDoc(b *strings.Builder, doc string) {
	for _, line := range strings.Split(strings.TrimSpace(doc), "\n") {
		if line == "" {
			b.WriteByte('\n')
		} else if strings.HasPrefix(line, "#") {
			b.WriteString(line)
			b.WriteByte('\n')
		} else {
			b.WriteString("# ")
			b.WriteString(line)
			b.WriteByte('\n')
		}
	}
}
