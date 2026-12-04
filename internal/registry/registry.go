// Package registry 管理用户级业务命令的自注册表及其可选配置文档。
package registry

import (
	"sort"

	"github.com/spf13/cobra"
)

// Spec 描述一个可自动注册的用户级业务命令及其可选配置说明。
// 新增命令时只需在 commands/<name>.go 的 init() 中调用 Register，无需修改框架代码。
type Spec struct {
	New       func() *cobra.Command
	ConfigDoc string
}

var entries []Spec

// Register 将业务命令注册到全局命令表中，通常由 commands/<name>.go 的 init() 调用。
func Register(spec Spec) {
	entries = append(entries, spec)
}

// All 创建并返回按命令名排序的全部已注册业务命令。
func All() []*cobra.Command {
	out := make([]*cobra.Command, 0, len(entries))
	for _, spec := range entries {
		out = append(out, spec.New())
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Name() < out[j].Name()
	})
	return out
}

// ConfigDocs 返回声明了用户配置的命令名到 YAML 示例说明的映射。
func ConfigDocs() map[string]string {
	docs := map[string]string{}
	for _, spec := range entries {
		if spec.ConfigDoc == "" {
			continue
		}
		cmd := spec.New()
		docs[cmd.Name()] = spec.ConfigDoc
	}
	return docs
}
