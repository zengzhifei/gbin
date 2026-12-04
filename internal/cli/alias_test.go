package cli

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/zengzhifei/gbin/internal/installer"
)

func testBusinessCommands() (*cobra.Command, []*cobra.Command) {
	root := &cobra.Command{Use: "gbin"}
	root.CompletionOptions.DisableDefaultCmd = true
	saferm := &cobra.Command{Use: "saferm", Run: func(*cobra.Command, []string) {}}
	scd := &cobra.Command{
		Use:         "scd [directory]",
		Annotations: map[string]string{"shell-action": "cd"},
		Run:         func(*cobra.Command, []string) {},
	}
	root.AddCommand(saferm, scd)
	return root, []*cobra.Command{saferm, scd}
}

func TestAliasCommandLifecycle(t *testing.T) {
	home := filepath.Join(t.TempDir(), ".gbin")
	runAlias := func(args ...string) (string, error) {
		root, business := testBusinessCommands()
		cmd := Alias(home, root, business)
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SilenceUsage = true
		cmd.SilenceErrors = true
		cmd.SetArgs(args)
		err := cmd.Execute()
		return out.String(), err
	}

	// 初始为空
	out, err := runAlias("list")
	if err != nil || !strings.Contains(out, "未配置任何别名") {
		t.Fatalf("empty list: %q %v", out, err)
	}

	// 支持不写 "--" 透传目标选项（如 -rf、--list）以及带 "--" 写法
	if _, err := runAlias("set", "rmf", "saferm", "-rf"); err != nil {
		t.Fatalf("set without dash: %v", err)
	}
	if _, err := runAlias("set", "s", "--", "scd"); err != nil {
		t.Fatalf("set with dash: %v", err)
	}
	if _, err := runAlias("set", "up", "scd", "--list", "10"); err != nil {
		t.Fatalf("set with long flag: %v", err)
	}

	out, err = runAlias()
	if err != nil {
		t.Fatalf("default list: %v", err)
	}
	for _, want := range []string{"rmf\tsaferm -rf", "s\tscd", "up\tscd --list 10"} {
		if !strings.Contains(out, want) {
			t.Fatalf("list missing %q:\n%s", want, out)
		}
	}

	// 循环检测失败时不能破坏原有 state/aliases.json
	if _, err := runAlias("set", "s", "--", "s"); err == nil {
		t.Fatal("expected cycle error")
	}
	defs, err := installer.LoadAliases(home)
	if err != nil || strings.Join(defs["s"], " ") != "scd" {
		t.Fatalf("failed set corrupted aliases.json: %+v %v", defs, err)
	}

	// 删除与不存在报错
	if _, err := runAlias("rm", "up"); err != nil {
		t.Fatalf("rm up: %v", err)
	}
	if _, err := runAlias("rm", "up"); err == nil {
		t.Fatal("expected error deleting missing alias")
	}

	// 已安装时，alias set/rm 自动刷新 shell/init.bash
	profile := filepath.Join(filepath.Dir(home), "profile")
	root, business := testBusinessCommands()
	if err := installer.Install(installer.Options{Home: home, Shell: "bash", Profile: profile}, root, business, nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	if _, err := runAlias("set", "gt", "--", "git", "status"); err != nil {
		t.Fatalf("set gt after install: %v", err)
	}
	initBytes, err := os.ReadFile(filepath.Join(home, "shell", "init.bash"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(initBytes), "gt() { 'git' 'status' \"$@\"; }") {
		t.Fatalf("init.bash was not refreshed:\n%s", string(initBytes))
	}
}
