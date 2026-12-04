package installer

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

func TestResolveAliasesAndShellGeneration(t *testing.T) {
	defs := map[string][]string{
		"a":  {"b", "tail"},
		"b":  {"scd", "--list", "10"},
		"gt": {"git", "status"},
	}
	builtins := map[string]bool{"scd": true, "saferm": true, "runcmd": true}

	resolved, err := ResolveAliases(defs, builtins)
	if err != nil {
		t.Fatal(err)
	}
	if len(resolved) != 3 {
		t.Fatalf("expected 3 resolved aliases, got %d", len(resolved))
	}
	if resolved[0].Name != "a" || !resolved[0].Internal || strings.Join(resolved[0].Args, " ") != "scd --list 10 tail" {
		t.Fatalf("alias a = %+v", resolved[0])
	}
	if resolved[2].Name != "gt" || resolved[2].Internal || strings.Join(resolved[2].Args, " ") != "git status" {
		t.Fatalf("alias gt = %+v", resolved[2])
	}

	// 循环引用必须报错
	if _, err := ResolveAliases(map[string][]string{"a": {"b"}, "b": {"a"}}, builtins); err == nil {
		t.Fatal("cycle allowed")
	}
	// 不允许覆盖内置业务命令或保留框架命令（包括 alias 自身）
	if _, err := ResolveAliases(map[string][]string{"scd": {"runcmd"}}, builtins); err == nil {
		t.Fatal("alias overrides builtin")
	}
	if _, err := ResolveAliases(map[string][]string{"install": {"scd"}}, builtins); err == nil {
		t.Fatal("alias overrides reserved")
	}
	if _, err := ResolveAliases(map[string][]string{"update": {"scd"}}, builtins); err == nil {
		t.Fatal("alias overrides update")
	}
	if _, err := ResolveAliases(map[string][]string{"alias": {"scd"}}, builtins); err == nil {
		t.Fatal("alias overrides alias")
	}
	// 不允许指向框架命令
	if _, err := ResolveAliases(map[string][]string{"bad": {"uninstall"}}, builtins); err == nil {
		t.Fatal("alias targets framework command")
	}

	// 验证三套 Shell（bash/zsh/fish）的原生别名函数与 alias 自动重载分支
	root := &cobra.Command{Use: "gbin"}
	root.CompletionOptions.DisableDefaultCmd = true
	scd := &cobra.Command{
		Use:         "scd [dir]",
		Annotations: map[string]string{"shell-action": "cd"},
		Run:         func(*cobra.Command, []string) {},
	}
	root.AddCommand(scd)

	for _, tc := range []struct {
		shell      string
		ext        string
		wantInt    string
		wantExt    string
		wantReload string
	}{
		{"bash", "bash", "a() { gbin 'scd' '--list' '10' 'tail' \"$@\"; }", "gt() { 'git' 'status' \"$@\"; }", "alias)"},
		{"zsh", "zsh", "a() { gbin 'scd' '--list' '10' 'tail' \"$@\"; }", "gt() { 'git' 'status' \"$@\"; }", "alias)"},
		{"fish", "fish", "gbin 'scd' '--list' '10' 'tail' $argv", "'git' 'status' $argv", "case alias"},
	} {
		files, err := shellFiles("/tmp/gbin", tc.shell, root, []*cobra.Command{scd}, resolved)
		if err != nil {
			t.Fatalf("%s: %v", tc.shell, err)
		}
		initKey := filepath.Join("shell", "init."+tc.ext)
		initData, ok := files[initKey]
		if !ok {
			t.Fatalf("%s missing %s; keys=%v", tc.shell, initKey, files)
		}
		text := string(initData)
		if !strings.Contains(text, tc.wantInt) {
			t.Fatalf("%s missing internal alias %q in:\n%s", tc.shell, tc.wantInt, text)
		}
		if !strings.Contains(text, tc.wantExt) {
			t.Fatalf("%s missing external alias %q in:\n%s", tc.shell, tc.wantExt, text)
		}
		if !strings.Contains(text, tc.wantReload) {
			t.Fatalf("%s missing alias auto-reload branch %q in:\n%s", tc.shell, tc.wantReload, text)
		}
		switch tc.shell {
		case "bash":
			if !strings.Contains(text, "_gbin_alias_a()") || !strings.Contains(text, "complete -o default -F _gbin_alias_a") {
				t.Fatalf("bash missing internal alias completion in:\n%s", text)
			}
			if strings.Contains(text, "_gbin_alias_gt") {
				t.Fatalf("bash should not register completion for external alias gt:\n%s", text)
			}
		case "zsh":
			if !strings.Contains(text, "_gbin_alias_a()") || !strings.Contains(text, "compdef _gbin_alias_a 'a'") {
				t.Fatalf("zsh missing internal alias completion in:\n%s", text)
			}
			if !strings.Contains(text, "_gbin_alias_gt()") || !strings.Contains(text, "compdef _gbin_alias_gt 'gt'") {
				t.Fatalf("zsh missing external alias completion in:\n%s", text)
			}
		case "fish":
			if !strings.Contains(text, "complete -c 'a' -w") || !strings.Contains(text, "complete -c 'gt' -w") {
				t.Fatalf("fish missing alias completion wrappers in:\n%s", text)
			}
		}
	}
}
