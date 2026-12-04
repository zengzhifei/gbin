package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConfigExample(t *testing.T) {
	root, err := newRoot("test")
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs([]string{"config", "example"})
	if err := root.Execute(); err != nil {
		t.Fatalf("config example failed: %v", err)
	}
	text := out.String()
	for _, want := range []string{"runcmd:", "scd:", "history_file:"} {
		if !strings.Contains(text, want) {
			t.Fatalf("config example missing %q:\n%s", want, text)
		}
	}

	out.Reset()
	root.SetArgs([]string{"config", "example", "saferm"})
	if err := root.Execute(); err != nil {
		t.Fatalf("config example saferm failed: %v", err)
	}
	if !strings.Contains(out.String(), "无需配置") {
		t.Fatalf("unexpected output for saferm config example: %s", out.String())
	}
}

func TestConfigShowSingleCommand(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	cfgContent := "scd:\n  history_file: /tmp/my-scd.json\nruncmd:\n  hi: [echo, ok]\n"
	if err := os.WriteFile(filepath.Join(home, ".gbin_config.yml"), []byte(cfgContent), 0600); err != nil {
		t.Fatal(err)
	}

	runShow := func(args ...string) (string, error) {
		root, err := newRoot("test")
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetErr(&out)
		root.SetArgs(append([]string{"config", "show"}, args...))
		err = root.Execute()
		return out.String(), err
	}

	// 单命令过滤只输出该节
	out, err := runShow("runcmd")
	if err != nil {
		t.Fatalf("config show runcmd: %v", err)
	}
	if !strings.Contains(out, "runcmd:") || !strings.Contains(out, "hi:") || strings.Contains(out, "history_file") {
		t.Fatalf("unexpected filtered output:\n%s", out)
	}

	// 无需配置的内置命令
	out, err = runShow("saferm")
	if err != nil || !strings.Contains(out, "无需配置") {
		t.Fatalf("config show saferm: %q %v", out, err)
	}

	// 支持配置但尚未填写的命令
	if err := os.Remove(filepath.Join(home, ".gbin_config.yml")); err != nil {
		t.Fatal(err)
	}
	out, err = runShow("scd")
	if err != nil || !strings.Contains(out, "尚未配置") {
		t.Fatalf("config show scd unconfigured: %q %v", out, err)
	}

	// 未知命令报错
	if _, err := runShow("nonexistent"); err == nil {
		t.Fatal("expected error for unknown command")
	}
}
