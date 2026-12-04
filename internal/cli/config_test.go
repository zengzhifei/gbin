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

func runCLIWithInput(t *testing.T, input string, args ...string) (string, error) {
	t.Helper()
	root, err := newRoot("test")
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	root.SetIn(strings.NewReader(input))
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs(args)
	err = root.Execute()
	return out.String(), err
}

func TestConfigEditSingleSectionAndFullFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("VISUAL", "")

	writeEditor := func(script string) string {
		p := filepath.Join(t.TempDir(), "editor.sh")
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}

	// 1. 全文编辑：写入合法 scd 配置并自动通过 YAML 校验
	t.Setenv("EDITOR", writeEditor(`printf 'scd:\n  history_file: /tmp/ok.json\n' > "$1"`))
	out, err := runCLIWithInput(t, "", "config", "edit")
	if err != nil || !strings.Contains(out, "已校验并保存配置") {
		t.Fatalf("config edit valid YAML: %q %v", out, err)
	}

	// 2. 全文编辑：写入损坏 YAML 时报错
	t.Setenv("EDITOR", writeEditor(`printf 'scd: [\n' > "$1"`))
	if _, err := runCLIWithInput(t, "", "config", "edit"); err == nil || !strings.Contains(err.Error(), "配置校验失败") {
		t.Fatalf("expected validation error, got %v", err)
	}

	// 重新写回合法初始配置（含 scd）
	cfgPath := filepath.Join(home, ".gbin_config.yml")
	if err := os.WriteFile(cfgPath, []byte("scd:\n  history_file: /tmp/keep.json\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 3. 分节编辑 runcmd：临时文件带注释示例，写入 runcmd 后合并保存且不覆盖 scd
	seenTmp := filepath.Join(t.TempDir(), "seen.yml")
	t.Setenv("EDITOR", writeEditor(
		`cp "$1" `+seenTmp+` && printf 'runcmd:\n  hello: [echo, "hi {}"]\n' > "$1"`,
	))
	out, err = runCLIWithInput(t, "", "config", "edit", "runcmd")
	if err != nil || !strings.Contains(out, "已更新 runcmd 配置节") {
		t.Fatalf("config edit runcmd failed: %q %v", out, err)
	}
	tmpContent, err := os.ReadFile(seenTmp)
	if err != nil || !strings.Contains(string(tmpContent), "# runcmd:") {
		t.Fatalf("expected commented runcmd doc in temp file:\n%s", string(tmpContent))
	}

	fullCfg, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(fullCfg), "/tmp/keep.json") || !strings.Contains(string(fullCfg), "hello:") {
		t.Fatalf("expected merged scd + runcmd in config:\n%s", string(fullCfg))
	}

	// 验证写入后的 runcmd 任务可直接被执行
	dryOut, err := runCLIWithInput(t, "", "runcmd", "--dry-run", "hello", "gbin")
	if err != nil || !strings.Contains(dryOut, `["echo","hi gbin"]`) {
		t.Fatalf("runcmd --dry-run failed: %q %v", dryOut, err)
	}

	// 4. 分节编辑写入其他顶层节时拒绝并保留原配置
	t.Setenv("EDITOR", writeEditor(`printf 'scd:\n  history_file: /tmp/hijack.json\n' > "$1"`))
	if _, err := runCLIWithInput(t, "", "config", "edit", "runcmd"); err == nil {
		t.Fatal("expected error when editing unexpected top-level section")
	}

	// 5. 分节编辑清空非注释内容则仅移除该节，其余节保持不变
	t.Setenv("EDITOR", writeEditor(`printf '# cleared\n' > "$1"`))
	out, err = runCLIWithInput(t, "", "config", "edit", "runcmd")
	if err != nil || !strings.Contains(out, "已移除 runcmd 配置节") {
		t.Fatalf("config edit remove section failed: %q %v", out, err)
	}
	fullCfg, err = os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(fullCfg), "runcmd:") || !strings.Contains(string(fullCfg), "/tmp/keep.json") {
		t.Fatalf("expected only runcmd removed:\n%s", string(fullCfg))
	}

	// 6. 无需配置的内置命令和未知命令
	out, err = runCLIWithInput(t, "", "config", "edit", "saferm")
	if err != nil || !strings.Contains(out, "无需配置") {
		t.Fatalf("config edit saferm: %q %v", out, err)
	}
	if _, err := runCLIWithInput(t, "", "config", "edit", "nonexistent"); err == nil {
		t.Fatal("expected error for unknown command")
	}
}
