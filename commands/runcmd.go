package commands

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"

	"github.com/zengzhifei/gbin/internal/config"
	"github.com/zengzhifei/gbin/internal/executil"
	"github.com/zengzhifei/gbin/internal/registry"
)

func init() {
	registry.Register(registry.Spec{
		New:       NewRuncmd,
		ConfigDoc: runcmdConfigDoc,
	})
}

const runcmdConfigDoc = `# runcmd：自定义任务模板（可选配置）
# - 任务名完整保留大小写与点号（.）；所有参数数组必须是字符串。
# - "{}" 按步骤与管道段从左到右依次消耗传入参数，插值后直接 exec，不经过 Shell 解释。
runcmd:
  # 1. 单条命令：数组首项为程序名，其余为参数
  logs: [ssh, "{}", tail, -n, "{}", "/var/log/{}.log"]
  copy: [scp, "{}", "{}:/tmp/{}.tar.gz"]

  # 2. 原生管道：上一段标准输出直连下一段标准输入，保留 TTY 能力
  changes:
    pipeline:
      - [git, diff, "{}"]
      - [git, hash-object, --stdin]

  # 3. 多步骤顺序执行：每步可为参数数组或 pipeline 对象
  build:
    - [go, fmt, ./...]
    - [go, build, ./...]`

// NewRuncmd 创建带位置插值与原生管道的任务模板命令。
// 直接使用强类型 YAML 解析，完整保留任务名中的点号（.）与大小写。
func NewRuncmd() *cobra.Command {
	dry := false
	c := &cobra.Command{
		Use:     "runcmd <任务名> [插值参数...]",
		Short:   "执行任务模板，按顺序替换 {}，支持原生管道",
		Long:    "从配置的 runcmd 节点读取任务模板。支持单条参数数组、顺序步骤列表和 pipeline 管道对象。\n{} 按步骤和管道段的书写顺序消耗参数；全部插值校验通过后才执行，不解释 Shell 语法。",
		Example: "  gbin runcmd list\n  gbin runcmd --dry-run logs user@host 100 app\n  gbin runcmd logs user@host 100 app\n  gbin runcmd changes HEAD",
		Args:    cobra.MinimumNArgs(1),
		RunE: func(c *cobra.Command, a []string) error {
			var tasks map[string]yaml.Node
			if err := config.LoadSection("runcmd", &tasks); err != nil {
				return err
			}
			node, ok := tasks[a[0]]
			if !ok {
				return fmt.Errorf("task %s: not configured", a[0])
			}
			steps, err := taskStepsFromNode(node)
			if err != nil {
				return fmt.Errorf("task %s: %w", a[0], err)
			}
			steps, err = expandTask(steps, a[1:])
			if err != nil {
				return err
			}
			if dry {
				plan := make([]any, len(steps))
				for i, step := range steps {
					if step.Pipeline != nil {
						plan[i] = map[string]any{"pipeline": step.Pipeline}
					} else {
						plan[i] = step.Args
					}
				}
				return json.NewEncoder(c.OutOrStdout()).Encode(plan)
			}
			for i, step := range steps {
				if step.Pipeline != nil {
					err = executil.RunPipeline(c, step.Pipeline)
				} else {
					err = executil.RunProgram(c, step.Args[0], step.Args[1:]...)
				}
				if err != nil {
					return fmt.Errorf("step %d: %w", i+1, err)
				}
			}
			return nil
		},
	}
	c.Flags().BoolVar(&dry, "dry-run", false, "仅打印插值后的执行计划，不执行程序")
	c.ValidArgsFunction = func(c *cobra.Command, a []string, to string) ([]string, cobra.ShellCompDirective) {
		if len(a) > 0 {
			return nil, cobra.ShellCompDirectiveDefault
		}
		var tasks map[string]yaml.Node
		if err := config.LoadSection("runcmd", &tasks); err != nil {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		var names []string
		for name := range tasks {
			if strings.HasPrefix(name, to) {
				names = append(names, name)
			}
		}
		sort.Strings(names)
		return names, cobra.ShellCompDirectiveNoFileComp
	}

	c.AddCommand(&cobra.Command{
		Use:   "list",
		Short: "列出所有已配置的 runcmd 任务及命令预览",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			var tasks map[string]yaml.Node
			if err := config.LoadSection("runcmd", &tasks); err != nil {
				return err
			}
			if len(tasks) == 0 {
				_, err := fmt.Fprintln(c.OutOrStdout(), "未配置任何 runcmd 任务")
				return err
			}
			names := make([]string, 0, len(tasks))
			for name := range tasks {
				names = append(names, name)
			}
			sort.Strings(names)
			for _, name := range names {
				steps, err := taskStepsFromNode(tasks[name])
				preview := ""
				if err != nil {
					preview = fmt.Sprintf("(配置无效: %v)", err)
				} else {
					preview = formatTaskPreview(steps)
				}
				if _, err := fmt.Fprintf(c.OutOrStdout(), "%s\t%s\n", name, preview); err != nil {
					return err
				}
			}
			return nil
		},
	})
	return c
}

type taskStep struct {
	Args     []string
	Pipeline [][]string
}

func derefAlias(node yaml.Node) yaml.Node {
	for node.Kind == yaml.AliasNode && node.Alias != nil {
		node = *node.Alias
	}
	return node
}

func stringsFromNode(node yaml.Node) ([]string, error) {
	node = derefAlias(node)
	if node.Kind != yaml.SequenceNode {
		return nil, fmt.Errorf("expected an argument array")
	}
	out := make([]string, len(node.Content))
	for i, item := range node.Content {
		item := derefAlias(*item)
		if item.Kind != yaml.ScalarNode || item.Tag != "!!str" {
			return nil, fmt.Errorf("argument %d must be a string", i+1)
		}
		out[i] = item.Value
	}
	return out, nil
}

func taskStepsFromNode(node yaml.Node) ([]taskStep, error) {
	node = derefAlias(node)
	switch node.Kind {
	case yaml.SequenceNode:
		if len(node.Content) == 0 {
			return nil, fmt.Errorf("任务不能为空")
		}
		first := derefAlias(*node.Content[0])
		if first.Kind == yaml.ScalarNode {
			args, err := stringsFromNode(node)
			if err != nil {
				return nil, err
			}
			return []taskStep{{Args: args}}, nil
		}
		steps := make([]taskStep, len(node.Content))
		for i, item := range node.Content {
			step, err := parseTaskStepNode(*item)
			if err != nil {
				return nil, fmt.Errorf("第 %d 步: %w", i+1, err)
			}
			steps[i] = step
		}
		return steps, nil
	case yaml.MappingNode:
		step, err := parseTaskStepNode(node)
		if err != nil {
			return nil, err
		}
		return []taskStep{step}, nil
	default:
		return nil, fmt.Errorf("任务需要参数数组、pipeline 对象或步骤列表")
	}
}

func parseTaskStepNode(node yaml.Node) (taskStep, error) {
	node = derefAlias(node)
	if node.Kind == yaml.SequenceNode {
		args, err := stringsFromNode(node)
		if err != nil {
			return taskStep{}, err
		}
		if len(args) == 0 {
			return taskStep{}, fmt.Errorf("步骤不能为空")
		}
		return taskStep{Args: args}, nil
	}
	if node.Kind != yaml.MappingNode || len(node.Content) != 2 || node.Content[0].Value != "pipeline" {
		return taskStep{}, fmt.Errorf("步骤必须是非空参数数组或仅含 pipeline 的对象")
	}
	stagesNode := derefAlias(*node.Content[1])
	if stagesNode.Kind != yaml.SequenceNode || len(stagesNode.Content) < 2 {
		return taskStep{}, fmt.Errorf("pipeline 至少需要两段命令")
	}
	step := taskStep{Pipeline: make([][]string, len(stagesNode.Content))}
	for i, stage := range stagesNode.Content {
		args, err := stringsFromNode(*stage)
		if err != nil || len(args) == 0 {
			return taskStep{}, fmt.Errorf("pipeline 第 %d 段必须是非空字符串数组", i+1)
		}
		step.Pipeline[i] = args
	}
	return step, nil
}

func formatTaskPreview(steps []taskStep) string {
	parts := make([]string, len(steps))
	for i, step := range steps {
		if step.Pipeline != nil {
			segs := make([]string, len(step.Pipeline))
			for j, stage := range step.Pipeline {
				segs[j] = strings.Join(stage, " ")
			}
			parts[i] = strings.Join(segs, " | ")
		} else {
			parts[i] = strings.Join(step.Args, " ")
		}
	}
	return strings.Join(parts, " ; ")
}

func expandTask(steps []taskStep, values []string) ([]taskStep, error) {
	var flat [][]string
	for _, step := range steps {
		if step.Pipeline != nil {
			flat = append(flat, step.Pipeline...)
		} else {
			flat = append(flat, step.Args)
		}
	}
	expanded, err := interpolateTask(flat, values)
	if err != nil {
		return nil, err
	}
	result := make([]taskStep, len(steps))
	next := 0
	for i, step := range steps {
		if step.Pipeline != nil {
			result[i].Pipeline = expanded[next : next+len(step.Pipeline)]
			next += len(step.Pipeline)
		} else {
			result[i].Args = expanded[next]
			next++
		}
	}
	return result, nil
}

func interpolateTask(steps [][]string, values []string) ([][]string, error) {
	if len(steps) == 0 {
		return nil, fmt.Errorf("empty task")
	}

	next := 0
	result := make([][]string, len(steps))
	for i, step := range steps {
		if len(step) == 0 {
			return nil, fmt.Errorf("each step must be nonempty")
		}

		result[i] = make([]string, len(step))
		for j, arg := range step {
			pieces := strings.Split(arg, "{}")
			var b strings.Builder
			b.WriteString(pieces[0])
			for _, piece := range pieces[1:] {
				if next >= len(values) {
					return nil, fmt.Errorf("not enough values for task placeholders")
				}
				b.WriteString(values[next])
				next++
				b.WriteString(piece)
			}
			result[i][j] = b.String()
		}
		if result[i][0] == "" {
			return nil, fmt.Errorf("program cannot be empty")
		}
	}
	if next != len(values) {
		return nil, fmt.Errorf("task needs %d values, got %d", next, len(values))
	}
	return result, nil
}
