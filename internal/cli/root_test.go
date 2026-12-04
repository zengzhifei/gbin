package cli

import (
	"bytes"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

// 验证 commands/*.go 全部为用户级命令文件，与自注册命令列表一致，且关闭默认 completion 子命令。
func TestRootRegistersAllBusinessCommands(t *testing.T) {
	files, err := filepath.Glob("../../commands/*.go")
	if err != nil {
		t.Fatal(err)
	}
	var expected []string
	for _, file := range files {
		base := filepath.Base(file)
		if strings.HasSuffix(base, "_test.go") {
			continue
		}
		expected = append(expected, strings.TrimSuffix(base, ".go"))
	}
	root, err := newRoot("test")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, cmd := range businessCommands(root) {
		names = append(names, cmd.Name())
	}
	sort.Strings(names)
	sort.Strings(expected)
	if !reflect.DeepEqual(names, expected) {
		t.Fatalf("business commands: got %v want %v", names, expected)
	}

	// 验证不暴露 Cobra 默认的 completion 子命令
	var helpOut bytes.Buffer
	root.SetOut(&helpOut)
	root.SetErr(&helpOut)
	root.SetArgs([]string{"--help"})
	if err := root.Execute(); err != nil {
		t.Fatalf("root --help failed: %v", err)
	}
	out := helpOut.String()
	if strings.Contains(out, "completion") {
		t.Fatalf("unexpected completion subcommand in help output:\n%s", out)
	}
	bizIdx := strings.Index(out, "业务命令:")
	mgrIdx := strings.Index(out, "管理命令:")
	if bizIdx < 0 || mgrIdx < 0 || mgrIdx >= bizIdx {
		t.Fatalf("expected 管理命令: before 业务命令: in help output:\n%s", out)
	}
	if strings.Contains(out, "Additional Commands:") {
		t.Fatalf("unexpected ungrouped commands in help output:\n%s", out)
	}
}
