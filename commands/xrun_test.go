package commands_test

import (
	"bytes"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/zengzhifei/gbin/commands"
)

func runXrunCmd(t *testing.T, stdin string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	var outBuf, errBuf bytes.Buffer
	c := commands.NewXrun()
	c.SetIn(strings.NewReader(stdin))
	c.SetOut(&outBuf)
	c.SetErr(&errBuf)
	c.SilenceUsage = true
	c.SilenceErrors = true
	c.SetArgs(args)
	err = c.Execute()
	return outBuf.String(), errBuf.String(), err
}

func TestXrunRepeatModeAndPlaceholders(t *testing.T) {
	stdout, stderr, err := runXrunCmd(t, "", "-c", "3", "-n", "5", "printf", "idx={#} item={}\n")
	if err != nil {
		t.Fatalf("unexpected error: %v, stderr: %s", err, stderr)
	}

	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	if len(lines) != 5 {
		t.Fatalf("got %d lines, want 5; stdout=%q", len(lines), stdout)
	}
	sort.Strings(lines)
	want := []string{
		"idx=1 item=1",
		"idx=2 item=2",
		"idx=3 item=3",
		"idx=4 item=4",
		"idx=5 item=5",
	}
	for i := range want {
		if lines[i] != want[i] {
			t.Fatalf("line[%d] = %q, want %q", i, lines[i], want[i])
		}
	}

	if !strings.Contains(stderr, "执行汇总: 共 5 个，成功 5，失败 0") {
		t.Fatalf("unexpected summary: %q", stderr)
	}
	if !strings.Contains(stderr, "单次耗时:") {
		t.Fatalf("missing duration summary: %q", stderr)
	}
}

func TestXrunStdinAndAutoAppend(t *testing.T) {
	input := "\n  alpha beta  \n\n  gamma's  \n"

	// 1. 直接 exec 自动追加：保留带空格的参数整体
	stdout, stderr, err := runXrunCmd(t, input, "-c", "2", "printf", "[%s]\n")
	if err != nil {
		t.Fatalf("exec auto-append failed: %v, stderr=%s", err, stderr)
	}
	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	sort.Strings(lines)
	if len(lines) != 2 || lines[0] != "[alpha beta]" || lines[1] != "[gamma's]" {
		t.Fatalf("exec auto-append got %v", lines)
	}

	// 2. 单参数 sh -c 自动追加：单引号转义保护空格与单引号
	stdout, stderr, err = runXrunCmd(t, input, "-c", "2", "printf '[%s]\\n'")
	if err != nil {
		t.Fatalf("shell auto-append failed: %v, stderr=%s", err, stderr)
	}
	lines = strings.Split(strings.TrimSpace(stdout), "\n")
	sort.Strings(lines)
	if len(lines) != 2 || lines[0] != "[alpha beta]" || lines[1] != "[gamma's]" {
		t.Fatalf("shell auto-append got %v", lines)
	}

	// 3. 显式 {} 与 {#} 占位符（不额外追加）
	stdout, stderr, err = runXrunCmd(t, "one\ntwo\n", "-c", "2", "printf", "{#}:<{}>\n")
	if err != nil {
		t.Fatalf("explicit placeholder failed: %v, stderr=%s", err, stderr)
	}
	lines = strings.Split(strings.TrimSpace(stdout), "\n")
	sort.Strings(lines)
	if len(lines) != 2 || lines[0] != "1:<one>" || lines[1] != "2:<two>" {
		t.Fatalf("explicit placeholder got %v", lines)
	}
}

func TestXrunFileModeAndTag(t *testing.T) {
	dir := t.TempDir()
	listFile := filepath.Join(dir, "items.txt")
	longItem := strings.Repeat("x", 40)
	content := "host-a\n\n" + longItem + "\n"
	if err := os.WriteFile(listFile, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}

	stdout, stderr, err := runXrunCmd(t, "", "-c", "2", "-f", listFile, "--tag", "sh", "-c", "echo out1; echo out2; : {}")
	if err != nil {
		t.Fatalf("file mode failed: %v, stderr=%s", err, stderr)
	}
	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	sort.Strings(lines)
	wantLongTag1 := "[#2 " + strings.Repeat("x", 32) + "...] out1"
	wantLongTag2 := "[#2 " + strings.Repeat("x", 32) + "...] out2"
	if len(lines) != 4 ||
		lines[0] != "[#1 host-a] out1" ||
		lines[1] != "[#1 host-a] out2" ||
		lines[2] != wantLongTag1 ||
		lines[3] != wantLongTag2 {
		t.Fatalf("tag lines got %v", lines)
	}

	// -f - 从标准输入读取
	stdout, stderr, err = runXrunCmd(t, "foo\nbar\n", "-c", "2", "-f", "-", "echo", "{}")
	if err != nil {
		t.Fatalf("-f - failed: %v, stderr=%s", err, stderr)
	}
	lines = strings.Split(strings.TrimSpace(stdout), "\n")
	sort.Strings(lines)
	if len(lines) != 2 || lines[0] != "bar" || lines[1] != "foo" {
		t.Fatalf("-f - got %v", lines)
	}
}

func TestXrunInterspersedFlags(t *testing.T) {
	// 子命令自身的 -c 不得被 xrun 的 -c/--concurrency 截获
	stdout, stderr, err := runXrunCmd(t, "", "-c", "2", "-n", "2", "sh", "-c", "echo ok-{#}")
	if err != nil {
		t.Fatalf("interspersed flag test failed: %v, stderr=%s", err, stderr)
	}
	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	sort.Strings(lines)
	if len(lines) != 2 || lines[0] != "ok-1" || lines[1] != "ok-2" {
		t.Fatalf("got %v", lines)
	}
}

func TestXrunTimeoutKillsProcessGroup(t *testing.T) {
	start := time.Now()
	_, stderr, err := runXrunCmd(t, "", "-c", "1", "-n", "1", "-t", "150ms", "sleep 5")
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected timeout error, got nil")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("timeout took too long (%s), process group may not have been killed", elapsed)
	}
	if !strings.Contains(stderr, "超时 1") {
		t.Fatalf("expected timeout count in summary, got %q", stderr)
	}
}

func TestXrunFailFast(t *testing.T) {
	markerDir := t.TempDir()
	script := "touch " + markerDir + "/run-{#} && exit 1"

	_, stderr, err := runXrunCmd(t, "", "-c", "1", "-n", "10", "--fail-fast", script)
	if err == nil {
		t.Fatal("expected failure error, got nil")
	}

	entries, readErr := os.ReadDir(markerDir)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if len(entries) != 1 {
		t.Fatalf("expected exactly 1 task to run before fail-fast canceled the rest, ran %d", len(entries))
	}
	if !strings.Contains(stderr, "失败 1") || !strings.Contains(stderr, "取消 9") {
		t.Fatalf("unexpected summary for fail-fast: %q", stderr)
	}
}

func TestXrunDryRunQuietAndNoSummary(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "should-not-exist")

	// --dry-run 不执行实际命令
	stdout, stderr, err := runXrunCmd(t, "", "-n", "2", "--dry-run", "touch "+marker)
	if err != nil {
		t.Fatalf("dry-run failed: %v", err)
	}
	if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
		t.Fatalf("dry-run actually executed command, file exists: %s", marker)
	}
	if !strings.Contains(stdout, "[#1] sh -c") || !strings.Contains(stdout, "[#2] sh -c") {
		t.Fatalf("unexpected dry-run stdout: %q", stdout)
	}
	if stderr != "" {
		t.Fatalf("expected empty stderr in dry-run, got %q", stderr)
	}

	// -q 静默子输出但保留汇总
	stdout, stderr, err = runXrunCmd(t, "", "-c", "2", "-n", "2", "-q", "echo", "hello")
	if err != nil {
		t.Fatalf("quiet failed: %v", err)
	}
	if stdout != "" {
		t.Fatalf("expected empty stdout with -q, got %q", stdout)
	}
	if !strings.Contains(stderr, "执行汇总:") {
		t.Fatalf("expected summary with -q, got %q", stderr)
	}

	// --no-summary 不打印汇总但保留输出
	stdout, stderr, err = runXrunCmd(t, "", "-c", "2", "-n", "2", "--no-summary", "echo", "hello")
	if err != nil {
		t.Fatalf("no-summary failed: %v", err)
	}
	if strings.Count(stdout, "hello") != 2 {
		t.Fatalf("expected 2 outputs, got %q", stdout)
	}
	if stderr != "" {
		t.Fatalf("expected empty stderr with --no-summary, got %q", stderr)
	}
}

func TestXrunIntervalPacing(t *testing.T) {
	start := time.Now()
	stdout, stderr, err := runXrunCmd(t, "", "-c", "3", "-n", "4", "-i", "60ms", "echo", "ok")
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("interval pacing failed: %v, stderr=%s", err, stderr)
	}
	if strings.Count(stdout, "ok") != 4 {
		t.Fatalf("expected 4 outputs, got %q", stdout)
	}
	if elapsed < 150*time.Millisecond {
		t.Fatalf("expected total duration >= 150ms for 4 tasks at 60ms interval, got %s", elapsed)
	}
	if !strings.Contains(stderr, "成功 4") {
		t.Fatalf("unexpected summary: %q", stderr)
	}
}

func TestXrunIntervalCanceledByFailFast(t *testing.T) {
	start := time.Now()
	_, stderr, err := runXrunCmd(t, "", "-c", "2", "-n", "5", "-i", "2s", "--fail-fast", "exit 1")
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected failure error, got nil")
	}
	if elapsed >= time.Second {
		t.Fatalf("fail-fast took too long (%s), interval wait was not canceled immediately", elapsed)
	}
	if !strings.Contains(stderr, "取消") {
		t.Fatalf("expected canceled count in summary, got %q", stderr)
	}
}

func TestXrunValidationErrors(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{name: "zero concurrency", args: []string{"-c", "0", "-n", "1", "echo", "ok"}},
		{name: "negative times", args: []string{"-n", "-1", "echo", "ok"}},
		{name: "negative timeout", args: []string{"-n", "1", "-t", "-1s", "echo", "ok"}},
		{name: "negative interval", args: []string{"-n", "1", "-i", "-1s", "echo", "ok"}},
		{name: "times and file mutex", args: []string{"-n", "2", "-f", "-", "echo", "ok"}},
		{name: "missing file", args: []string{"-f", "/nonexistent/path/xrun-items.txt", "echo", "ok"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := runXrunCmd(t, "", tc.args...); err == nil {
				t.Fatalf("case %q expected error, got nil", tc.name)
			}
		})
	}
}
