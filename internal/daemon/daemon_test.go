package daemon

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type testState struct {
	PID  int    `json:"pid"`
	Name string `json:"name"`
}

func TestStateSaveLoadAndCleanup(t *testing.T) {
	stateDir := t.TempDir()
	pid := os.Getpid()

	if err := SaveState(stateDir, "agy.json", testState{PID: pid, Name: "agy"}); err != nil {
		t.Fatalf("SaveState failed: %v", err)
	}

	got, ok, err := LoadState(stateDir, "agy.json", func(s testState) int { return s.PID })
	if err != nil || !ok {
		t.Fatalf("LoadState expected alive state, got ok=%v err=%v", ok, err)
	}
	if got.PID != pid || got.Name != "agy" {
		t.Fatalf("unexpected state: %+v", got)
	}

	// 写入已退出的僵尸状态文件，LoadState 应自动清理并返回 false。
	if err := SaveState(stateDir, "stale.json", testState{PID: 999999, Name: "stale"}); err != nil {
		t.Fatalf("SaveState stale failed: %v", err)
	}
	_, ok, err = LoadState(stateDir, "stale.json", func(s testState) int { return s.PID })
	if err != nil || ok {
		t.Fatalf("expected stale state cleaned, got ok=%v err=%v", ok, err)
	}
	if _, statErr := os.Stat(filepath.Join(stateDir, "stale.json")); !os.IsNotExist(statErr) {
		t.Fatalf("expected stale state file removed, statErr=%v", statErr)
	}

	if err := RemoveState(stateDir, "agy.json"); err != nil {
		t.Fatalf("RemoveState failed: %v", err)
	}
	if err := RemoveState(stateDir, "agy.json"); err != nil {
		t.Fatalf("RemoveState idempotent call failed: %v", err)
	}
}

func TestLoadStatesFiltersAndCleans(t *testing.T) {
	stateDir := t.TempDir()
	pid := os.Getpid()

	if err := SaveState(stateDir, "pid-1.json", testState{PID: pid, Name: "alive"}); err != nil {
		t.Fatalf("SaveState alive failed: %v", err)
	}
	if err := SaveState(stateDir, "pid-2.json", testState{PID: 999999, Name: "dead"}); err != nil {
		t.Fatalf("SaveState dead failed: %v", err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "pid-3.json"), []byte("{bad"), 0o600); err != nil {
		t.Fatalf("write corrupt file failed: %v", err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "other.txt"), []byte("ignore"), 0o600); err != nil {
		t.Fatalf("write unrelated file failed: %v", err)
	}

	states, err := LoadStates(stateDir, "pid-", ".json", func(s testState) int { return s.PID })
	if err != nil {
		t.Fatalf("LoadStates failed: %v", err)
	}
	if len(states) != 1 || states[0].Name != "alive" {
		t.Fatalf("unexpected alive states: %+v", states)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "pid-2.json")); !os.IsNotExist(err) {
		t.Fatalf("expected dead state removed")
	}
	if _, err := os.Stat(filepath.Join(stateDir, "pid-3.json")); !os.IsNotExist(err) {
		t.Fatalf("expected corrupt state removed")
	}
}

func TestStopProcess(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start sleep failed: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
	}()

	pid := cmd.Process.Pid
	if !IsAlive(pid) {
		t.Fatalf("expected sleep process %d alive", pid)
	}
	if err := Stop(pid, 2*time.Second); err != nil {
		t.Fatalf("Stop failed: %v", err)
	}
	<-done
	if IsAlive(pid) {
		t.Fatalf("expected process %d stopped", pid)
	}
}

func TestLaunchFailureReadsNewLogTail(t *testing.T) {
	stateDir := t.TempDir()
	logPath := filepath.Join(stateDir, "test.log")
	if err := os.WriteFile(logPath, []byte("old-log-line\n"), 0o600); err != nil {
		t.Fatalf("seed log failed: %v", err)
	}

	_, err := launchExecutable("/bin/sh", LaunchOptions{
		StateDir: stateDir,
		LogName:  "test.log",
		Args:     []string{"-c", "echo boom-reason >&2; exit 1"},
		EnvKeys: EnvKeys{
			Prefix:      "GBIN_TEST_",
			DaemonChild: "GBIN_TEST_CHILD",
			ReadyFile:   "GBIN_TEST_READY",
			LogFile:     "GBIN_TEST_LOG",
		},
		Timeout: 2 * time.Second,
	}, func(s testState) bool { return s.PID > 0 })
	if err == nil {
		t.Fatalf("expected launch error")
	}
	if !strings.Contains(err.Error(), "boom-reason") {
		t.Fatalf("expected error to include new stderr detail, got: %v", err)
	}
	if strings.Contains(err.Error(), "old-log-line") {
		t.Fatalf("expected error to exclude previous log content, got: %v", err)
	}
}

func TestListAllFromDiscoversServicesAndIgnoresNonServiceFiles(t *testing.T) {
	stateRoot := t.TempDir()
	pid := os.Getpid()
	now := time.Now().Truncate(time.Second)

	// 1. aiusage 存活服务
	aiusageDir := filepath.Join(stateRoot, "aiusage")
	if err := SaveState(aiusageDir, "agy.json", Entry{
		Service:   "aiusage",
		PID:       pid,
		URL:       "http://127.0.0.1:8910",
		Detail:    "agy",
		Daemon:    true,
		LogFile:   filepath.Join(aiusageDir, "aiusage-agy.log"),
		StartedAt: now,
	}); err != nil {
		t.Fatalf("save aiusage state failed: %v", err)
	}

	// 2. httpfs 存活服务（老格式不带 service/url 字段，靠 pid-*.json 兼容兜底）
	httpfsDir := filepath.Join(stateRoot, "httpfs")
	if err := SaveState(httpfsDir, "pid-123.json", map[string]any{
		"pid":        pid,
		"host":       "0.0.0.0",
		"port":       8899,
		"dir":        "/tmp/demo",
		"daemon":     false,
		"started_at": now.Add(-time.Minute),
	}); err != nil {
		t.Fatalf("save httpfs state failed: %v", err)
	}

	// 3. 已退出服务的僵尸状态文件应被自动清理
	if err := SaveState(aiusageDir, "dead.json", Entry{
		Service: "aiusage",
		PID:     999999,
		URL:     "http://127.0.0.1:8911",
	}); err != nil {
		t.Fatalf("save dead state failed: %v", err)
	}

	// 4. 非服务 JSON 文件（例如其他命令的历史文件）不应被误删也不应出现在列表中
	otherDir := filepath.Join(stateRoot, "other")
	if err := os.MkdirAll(otherDir, 0o700); err != nil {
		t.Fatal(err)
	}
	otherFile := filepath.Join(otherDir, "history.json")
	if err := os.WriteFile(otherFile, []byte(`{"items":["a","b"]}`), 0o600); err != nil {
		t.Fatal(err)
	}

	entries, err := ListAllFrom(stateRoot)
	if err != nil {
		t.Fatalf("ListAllFrom failed: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("expected 2 entries, got %d: %+v", len(entries), entries)
	}
	if entries[0].Service != "aiusage" || entries[0].URL != "http://127.0.0.1:8910" || !entries[0].Daemon {
		t.Fatalf("unexpected first entry: %+v", entries[0])
	}
	if entries[1].Service != "httpfs" || entries[1].URL != "http://127.0.0.1:8899" || entries[1].Detail != "/tmp/demo" || entries[1].Daemon {
		t.Fatalf("unexpected second entry: %+v", entries[1])
	}

	if _, err := os.Stat(filepath.Join(aiusageDir, "dead.json")); !os.IsNotExist(err) {
		t.Fatalf("expected dead service file removed")
	}
	if _, err := os.Stat(otherFile); err != nil {
		t.Fatalf("expected non-service json preserved, err=%v", err)
	}
}
