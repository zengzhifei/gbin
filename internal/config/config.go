// Package config 负责定位配置路径与通用 YAML 按节解析，按需读取用户配置，不绑定具体业务结构。
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"

	"go.yaml.in/yaml/v3"

	"github.com/zengzhifei/gbin/internal/fsutil"
)

// Home 返回安装与运行状态根目录（~/.gbin）。
func Home() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".gbin"), nil
}

// UserPath 返回用户主目录下的配置文件路径（~/.gbin_config.yml）。
func UserPath(home string) string { return filepath.Join(home, ".gbin_config.yml") }

// Path 返回当前用户的配置文件路径。
func Path() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return UserPath(home), nil
}

// LoadRawDefault 读取默认用户配置路径的顶层 YAML 节映射。
func LoadRawDefault() (map[string]yaml.Node, error) {
	path, err := Path()
	if err != nil {
		return nil, err
	}
	return LoadRaw(path)
}

// LoadRaw 从指定路径读取顶层 YAML 映射，完整保留键名大小写与点号（.）。
// 文件不存在或为空文档时返回空映射，不做隐式写回。
func LoadRaw(path string) (map[string]yaml.Node, error) {
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return map[string]yaml.Node{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var doc yaml.Node
	dec := yaml.NewDecoder(f)
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return map[string]yaml.Node{}, nil
		}
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	if doc.Kind == 0 || len(doc.Content) == 0 {
		return map[string]yaml.Node{}, nil
	}
	root := doc.Content[0]
	for root.Kind == yaml.AliasNode && root.Alias != nil {
		root = root.Alias
	}
	if root.Kind == yaml.ScalarNode && root.Tag == "!!null" {
		return map[string]yaml.Node{}, nil
	}
	if root.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("config %s: expected top-level mapping, got %s", path, nodeKindName(root.Kind))
	}
	sections := make(map[string]yaml.Node, len(root.Content)/2)
	for i := 0; i+1 < len(root.Content); i += 2 {
		keyNode := root.Content[i]
		valNode := root.Content[i+1]
		sections[keyNode.Value] = *valNode
	}
	return sections, nil
}

// LoadSection 从默认用户配置中按需解码指定命令配置节；节不存在时保持 out 原样并返回 nil。
func LoadSection(section string, out any) error {
	path, err := Path()
	if err != nil {
		return err
	}
	return LoadSectionFrom(path, section, out)
}

// LoadSectionFrom 从指定配置文件中按需解码某个顶层配置节。
func LoadSectionFrom(path, section string, out any) error {
	sections, err := LoadRaw(path)
	if err != nil {
		return err
	}
	node, ok := sections[section]
	if !ok {
		return nil
	}
	if err := node.Decode(out); err != nil {
		return fmt.Errorf("config %s [%s]: %w", path, section, err)
	}
	return nil
}

// FormatYAML 将顶层配置节序列化为按键名排序的可读 YAML；空配置返回 "{}\n"。
func FormatYAML(sections map[string]yaml.Node) ([]byte, error) {
	if len(sections) == 0 {
		return []byte("{}\n"), nil
	}
	keys := make([]string, 0, len(sections))
	for k := range sections {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	mapping := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	for _, k := range keys {
		val := sections[k]
		mapping.Content = append(mapping.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: k},
			&val,
		)
	}

	var b bytes.Buffer
	enc := yaml.NewEncoder(&b)
	enc.SetIndent(2)
	if err := enc.Encode(mapping); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// SaveSection 将指定顶层配置节合并写回默认用户配置文件（~/.gbin_config.yml），保留其余节不变；
// value 为 nil 时删除该节。
func SaveSection(section string, value any) error {
	path, err := Path()
	if err != nil {
		return err
	}
	return SaveSectionTo(path, section, value)
}

// SaveSectionTo 将指定顶层配置节合并并原子写入指定配置文件，保留其余节不变；
// value 为 nil 时删除该节。
func SaveSectionTo(path, section string, value any) error {
	sections, err := LoadRaw(path)
	if err != nil {
		return err
	}
	if value == nil {
		delete(sections, section)
	} else {
		node, err := toYAMLNode(value)
		if err != nil {
			return err
		}
		sections[section] = node
	}
	data, err := FormatYAML(sections)
	if err != nil {
		return err
	}
	return fsutil.Write(path, data, 0o600)
}

func toYAMLNode(value any) (yaml.Node, error) {
	switch v := value.(type) {
	case yaml.Node:
		return v, nil
	case *yaml.Node:
		if v == nil {
			return yaml.Node{Kind: yaml.ScalarNode, Tag: "!!null"}, nil
		}
		return *v, nil
	case map[string]yaml.Node:
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		mapping := yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		for _, k := range keys {
			val := v[k]
			mapping.Content = append(mapping.Content,
				&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: k},
				&val,
			)
		}
		return mapping, nil
	}

	raw, err := yaml.Marshal(value)
	if err != nil {
		return yaml.Node{}, err
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return yaml.Node{}, err
	}
	if len(doc.Content) == 0 {
		return yaml.Node{Kind: yaml.ScalarNode, Tag: "!!null"}, nil
	}
	return *doc.Content[0], nil
}

func nodeKindName(k yaml.Kind) string {
	switch k {
	case yaml.MappingNode:
		return "mapping"
	case yaml.SequenceNode:
		return "sequence"
	case yaml.ScalarNode:
		return "scalar"
	case yaml.AliasNode:
		return "alias"
	default:
		return "unknown"
	}
}
