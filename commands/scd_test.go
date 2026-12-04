package commands_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/zengzhifei/gbin/commands"
	"github.com/zengzhifei/gbin/internal/executil"
)

func runScd(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	c := commands.NewScd()
	c.SetIn(strings.NewReader(""))
	c.SetOut(&out)
	c.SetErr(&out)
	c.SilenceUsage = true
	c.SilenceErrors = true
	c.SetArgs(args)
	err := c.Execute()
	return out.String(), err
}

type historyEntry struct {
	Path    string `json:"path"`
	Count   int    `json:"count"`
	Visited int64  `json:"visited"`
}

func readHistory(t *testing.T, path string) []historyEntry {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var entries []historyEntry
	if err = json.Unmarshal(data, &entries); err != nil {
		t.Fatal(err)
	}
	return entries
}

func TestScdVisitManagementAndShellProtocol(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "quote' and spaces")
	if err := os.Mkdir(target, 0700); err != nil {
		t.Fatal(err)
	}
	history := filepath.Join(base, "history.json")
	var lastStatus int
	run := func(args ...string) (string, error) {
		t.Helper()
		cmd := commands.NewScd()
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(append([]string{"--history-file", history}, args...))
		var runErr error
		lastStatus = executil.Execute(func(ctx context.Context) error {
			runErr = cmd.ExecuteContext(ctx)
			return runErr
		})
		return out.String(), runErr
	}
	out, err := run(target)
	if err != nil || out != target+"\n" {
		t.Fatalf("visit: %q, %v", out, err)
	}
	out, err = run("--shell-result", target)
	if err != nil || lastStatus != executil.DirectoryExitCode || out != target+string(os.PathSeparator)+"\n" {
		t.Fatalf("shell: %q, %v", out, err)
	}
	out, err = run("--list", "0")
	if err != nil || !strings.Contains(out, "\t2\t") {
		t.Fatalf("list: %q %v", out, err)
	}
	if _, err := run("--shell-result", "set-count", "1", "20"); err != nil {
		t.Fatal(err)
	}
	out, err = run("-q", "SPACES")
	if err != nil || !strings.Contains(out, "\t20\t") {
		t.Fatalf("query: %q %v", out, err)
	}
	if _, err := run("--delete", "0"); err == nil {
		t.Fatal("invalid ID accepted")
	}
	if _, err := run("--list", "0", target); err == nil {
		t.Fatal("conflicting operation accepted")
	}
	if _, err := run("--delete", "1"); err != nil {
		t.Fatal(err)
	}
	entries := readHistory(t, history)
	if len(entries) != 0 {
		t.Fatalf("delete: %v", entries)
	}
}

func TestSelectDirectoryRankingMultiSegmentAndBoundary(t *testing.T) {
	base := t.TempDir()
	t.Chdir(base)
	exact := filepath.Join(base, "low", "project")
	frequent := filepath.Join(base, "project-other")
	subBoundary := filepath.Join(base, "work", "myproject")
	multiOne := filepath.Join(base, "github", "gbin")
	multiTwo := filepath.Join(base, "gitlab", "gbin")
	for _, path := range []string{exact, frequent, subBoundary, multiOne, multiTwo} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	entries := []historyEntry{
		{frequent, 100, 20},
		{subBoundary, 80, 15},
		{filepath.Join(base, "gone", "project"), 999, 99},
		{exact, 1, 1},
		{multiTwo, 50, 10},
		{multiOne, 5, 5},
	}
	history := filepath.Join(base, "history.json")
	data, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(history, data, 0600); err != nil {
		t.Fatal(err)
	}
	run := func(input string) (string, error) {
		return runScd(t, "--history-file", history, input)
	}
	// 边界精确匹配（/project）必须优先于高次数的子串后缀（/myproject）
	out, err := run("project")
	if err != nil || out != exact+"\n" {
		t.Fatalf("boundary priority: got %q want %q (%v)", out, exact, err)
	}
	// 多段路径关键词（github/gbin）应精确命中 github/gbin，而不是高次数的 gitlab/gbin
	out, err = run("github/gbin")
	if err != nil || out != multiOne+"\n" {
		t.Fatalf("multi-segment match: got %q want %q (%v)", out, multiOne, err)
	}
	file := filepath.Join(base, "file")
	if err = os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = run(file); err == nil {
		t.Fatal("regular file accepted")
	}
	if _, err = run("unmatched-keyword"); err == nil {
		t.Fatal("missing directory accepted")
	}

	// 验证动态 Tab 补全仅返回存在的匹配目录
	c := commands.NewScd()
	c.SetArgs([]string{"__complete", "--history-file", history, "github"})
	var compOut bytes.Buffer
	c.SetOut(&compOut)
	c.SetErr(&compOut)
	if err := c.Execute(); err != nil {
		t.Fatalf("completion failed: %v", err)
	}
	if !strings.Contains(compOut.String(), multiOne) || strings.Contains(compOut.String(), "gone") {
		t.Fatalf("unexpected completion output: %q", compOut.String())
	}
}

func TestScdHistoryPathPrecedence(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	yamlHist := filepath.Join(home, "yaml.json")
	envHist := filepath.Join(home, "env.json")
	flagHist := filepath.Join(home, "flag.json")
	target := filepath.Join(home, "target")
	if err := os.Mkdir(target, 0700); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(home, ".gbin_config.yml")
	if err := os.WriteFile(cfgPath, []byte("scd:\n  history_file: "+yamlHist+"\n"), 0600); err != nil {
		t.Fatal(err)
	}

	// YAML 覆盖默认路径
	if _, err := runScd(t, target); err != nil {
		t.Fatal(err)
	}
	if len(readHistory(t, yamlHist)) != 1 {
		t.Fatal("YAML history_file not used")
	}

	// 环境变量覆盖 YAML
	t.Setenv("GBIN_SCD_HISTORY_FILE", envHist)
	if _, err := runScd(t, target); err != nil {
		t.Fatal(err)
	}
	if len(readHistory(t, envHist)) != 1 {
		t.Fatal("env GBIN_SCD_HISTORY_FILE did not override YAML")
	}

	// Flag 覆盖环境变量
	if _, err := runScd(t, "--history-file", flagHist, target); err != nil {
		t.Fatal(err)
	}
	if len(readHistory(t, flagHist)) != 1 {
		t.Fatal("flag --history-file did not override env")
	}

	// 空环境变量不能静默回退到 YAML
	t.Setenv("GBIN_SCD_HISTORY_FILE", "")
	if _, err := runScd(t, target); err == nil {
		t.Fatal("empty GBIN_SCD_HISTORY_FILE fell back silently")
	}
}

func TestConcurrentHistoryUpdates(t *testing.T) {
	target := t.TempDir()
	history := filepath.Join(target, "scd.json")
	const count = 12
	var wg sync.WaitGroup
	failures := make(chan error, count)
	for i := 0; i < count; i++ {
		wg.Go(func() {
			_, err := runScd(t, "--history-file", history, target)
			failures <- err
		})
	}
	wg.Wait()
	close(failures)
	for err := range failures {
		if err != nil {
			t.Fatal(err)
		}
	}
	entries := readHistory(t, history)
	if len(entries) != 1 || entries[0].Count != count {
		t.Fatalf("updates lost: %v", entries)
	}
}
