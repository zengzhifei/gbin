package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zengzhifei/gbin/internal/daemon"
)

func execPs(home string, args ...string) (string, error) {
	var out bytes.Buffer
	cmd := Ps(home)
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

func TestPsEmptyAndFlagValidation(t *testing.T) {
	home := t.TempDir()

	out, err := execPs(home)
	if err != nil || !strings.Contains(out, "当前没有运行中的 gbin 服务") {
		t.Fatalf("unexpected empty ps output: err=%v out=%s", err, out)
	}

	jsonOut, err := execPs(home, "--json")
	if err != nil || strings.TrimSpace(jsonOut) != "[]" {
		t.Fatalf("expected empty json array, err=%v out=%s", err, jsonOut)
	}

	stopAllOut, err := execPs(home, "--stop-all")
	if err != nil || !strings.Contains(stopAllOut, "当前没有运行中的 gbin 服务") {
		t.Fatalf("unexpected empty stop-all output: err=%v out=%s", err, stopAllOut)
	}

	cases := [][]string{
		{"--stop", "123", "--stop-all"},
		{"--stop", "0"},
		{"--stop", "-1"},
		{"--json", "--stop", "123"},
		{"--json", "--stop-all"},
	}
	for _, args := range cases {
		if _, err := execPs(home, args...); err == nil {
			t.Fatalf("expected error for args %v, got nil", args)
		}
	}

	// 不允许停止未登记的 PID（防误杀）
	if _, err := execPs(home, "--stop", strconv.Itoa(os.Getpid())); err == nil {
		t.Fatalf("expected error when stopping unregistered PID")
	}
}

func TestPsListsServicesAndStopsByPIDAndAll(t *testing.T) {
	home := t.TempDir()
	stateRoot := daemon.StateRootFromHome(home)

	startSleep := func() (*exec.Cmd, chan error) {
		c := exec.Command("sleep", "30")
		if err := c.Start(); err != nil {
			t.Fatalf("start sleep failed: %v", err)
		}
		done := make(chan error, 1)
		go func() {
			done <- c.Wait()
		}()
		t.Cleanup(func() {
			if daemon.IsAlive(c.Process.Pid) {
				_ = c.Process.Kill()
				<-done
			}
		})
		return c, done
	}

	p1, done1 := startSleep()
	p2, done2 := startSleep()

	if err := daemon.SaveState(filepath.Join(stateRoot, "aiusage"), "agy.json", daemon.Entry{
		Service:   "aiusage",
		PID:       p1.Process.Pid,
		URL:       "http://127.0.0.1:8910",
		Detail:    "agy (/tmp/agy)",
		Daemon:    true,
		LogFile:   filepath.Join(stateRoot, "aiusage", "aiusage-agy.log"),
		StartedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := daemon.SaveState(filepath.Join(stateRoot, "httpfs"), "pid-"+strconv.Itoa(p2.Process.Pid)+".json", daemon.Entry{
		Service:   "httpfs",
		PID:       p2.Process.Pid,
		URL:       "http://127.0.0.1:8899",
		Detail:    "/tmp/www",
		Daemon:    false,
		StartedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	// 表格展示应包含前台与后台两个服务
	tableOut, err := execPs(home)
	if err != nil {
		t.Fatalf("ps failed: %v\n%s", err, tableOut)
	}
	for _, want := range []string{
		"aiusage", strconv.Itoa(p1.Process.Pid), "后台", "http://127.0.0.1:8910",
		"httpfs", strconv.Itoa(p2.Process.Pid), "前台", "http://127.0.0.1:8899", "/tmp/www",
	} {
		if !strings.Contains(tableOut, want) {
			t.Fatalf("expected ps output to contain %q, got:\n%s", want, tableOut)
		}
	}

	// JSON 输出校验
	jsonOut, err := execPs(home, "--json")
	if err != nil {
		t.Fatalf("ps --json failed: %v", err)
	}
	var got []daemon.Entry
	if err := json.Unmarshal([]byte(jsonOut), &got); err != nil || len(got) != 2 {
		t.Fatalf("unexpected ps --json output: err=%v len=%d out=%s", err, len(got), jsonOut)
	}

	// 按 PID 停止 p1
	stopOneOut, err := execPs(home, "--stop", strconv.Itoa(p1.Process.Pid))
	if err != nil {
		t.Fatalf("ps --stop failed: %v\n%s", err, stopOneOut)
	}
	<-done1
	if daemon.IsAlive(p1.Process.Pid) {
		t.Fatalf("expected p1 stopped")
	}
	if !daemon.IsAlive(p2.Process.Pid) {
		t.Fatalf("expected p2 still alive")
	}

	// --stop-all 停止剩余服务
	stopAllOut, err := execPs(home, "--stop-all")
	if err != nil {
		t.Fatalf("ps --stop-all failed: %v\n%s", err, stopAllOut)
	}
	<-done2
	if daemon.IsAlive(p2.Process.Pid) {
		t.Fatalf("expected p2 stopped")
	}

	afterOut, err := execPs(home)
	if err != nil || !strings.Contains(afterOut, "当前没有运行中的 gbin 服务") {
		t.Fatalf("expected empty after stop-all: err=%v out=%s", err, afterOut)
	}
}
