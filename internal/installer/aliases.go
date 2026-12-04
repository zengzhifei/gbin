package installer

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"unicode"

	"github.com/zengzhifei/gbin/internal/fsutil"
)

// ResolvedAlias 表示经过校验和展开后的别名定义，供 Shell 适配器生成原生函数。
type ResolvedAlias struct {
	Name     string
	Args     []string
	Internal bool // 目标首项是否为 gbin 内置业务命令（saferm / runcmd / scd 等）
}

// AliasStorePath 返回别名持久化状态文件路径（~/.gbin/state/aliases.json）。
func AliasStorePath(home string) string {
	return filepath.Join(home, "state", "aliases.json")
}

// LoadAliases 读取持久化别名映射；文件不存在或为空时返回空 map。
func LoadAliases(home string) (map[string][]string, error) {
	path := AliasStorePath(home)
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return map[string][]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return map[string][]string{}, nil
	}
	var defs map[string][]string
	if err := json.Unmarshal(data, &defs); err != nil {
		return nil, fmt.Errorf("aliases %s: %w", path, err)
	}
	if defs == nil {
		return map[string][]string{}, nil
	}
	return defs, nil
}

// SaveAliases 以原子方式保存别名映射到 ~/.gbin/state/aliases.json。
func SaveAliases(home string, defs map[string][]string) error {
	if defs == nil {
		defs = map[string][]string{}
	}
	data, err := json.MarshalIndent(defs, "", "  ")
	if err != nil {
		return err
	}
	return fsutil.Write(AliasStorePath(home), append(data, '\n'), 0600)
}

// ResolveAliases 校验并展开别名映射。
// 别名会在 install / alias set / alias rm 阶段生成原生 Shell 函数：
// - 指向内置命令时生成 `gbin <target> ...`，天然保留切目录等 Shell 协作能力；
// - 指向外部程序时直接调用外部程序，实现零 Go 进程开销与全平台一致体验。
func ResolveAliases(defs map[string][]string, builtins map[string]bool) ([]ResolvedAlias, error) {
	if len(defs) == 0 {
		return nil, nil
	}
	reserved := map[string]bool{
		"help":       true,
		"completion": true,
		"install":    true,
		"uninstall":  true,
		"update":     true,
		"config":     true,
		"alias":      true,
		"gbin":       true,
	}

	names := make([]string, 0, len(defs))
	for name, args := range defs {
		if !validAliasName(name) || reserved[name] || builtins[name] {
			return nil, fmt.Errorf("invalid or reserved alias name %q", name)
		}
		if len(args) == 0 || args[0] == "" {
			return nil, fmt.Errorf("alias %s needs a target command", name)
		}
		names = append(names, name)
	}
	// Go 的 map 遍历顺序不固定，排序后使生成文件和测试结果稳定。
	sort.Strings(names)

	resolved := make([]ResolvedAlias, 0, len(names))
	for _, name := range names {
		expanded, err := expandAlias(name, defs, map[string]bool{})
		if err != nil {
			return nil, err
		}
		if reserved[expanded[0]] {
			return nil, fmt.Errorf("alias %s cannot target framework command %s", name, expanded[0])
		}
		resolved = append(resolved, ResolvedAlias{
			Name:     name,
			Args:     expanded,
			Internal: builtins[expanded[0]],
		})
	}
	return resolved, nil
}

// validAliasName 限制别名为 ASCII 小写字母开头，后续允许数字、横线和下划线，保证各 Shell 函数名合法。
func validAliasName(s string) bool {
	if s == "" || s[0] < 'a' || s[0] > 'z' {
		return false
	}
	for _, ch := range s {
		if !unicode.IsLower(ch) && !unicode.IsDigit(ch) && ch != '-' && ch != '_' {
			return false
		}
		if ch > unicode.MaxASCII {
			return false
		}
	}
	return true
}

// expandAlias 深度优先展开别名链；visiting 只记录当前路径，发现回边即报循环而不是无限递归。
func expandAlias(name string, definitions map[string][]string, visiting map[string]bool) ([]string, error) {
	if visiting[name] {
		return nil, fmt.Errorf("alias cycle involving %s", name)
	}
	args, ok := definitions[name]
	if !ok {
		return []string{name}, nil
	}
	visiting[name] = true
	defer delete(visiting, name)
	first, err := expandAlias(args[0], definitions, visiting)
	if err != nil {
		return nil, err
	}
	return append(first, args[1:]...), nil
}
