package daemon

import (
	"encoding/xml"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestValidateAutostartName(t *testing.T) {
	valid := []string{"aiusage", "httpfs-8080", "svc_1.prod", "A1"}
	for _, name := range valid {
		if err := ValidateAutostartName(name); err != nil {
			t.Fatalf("expected valid name %q, got %v", name, err)
		}
	}

	invalid := []string{"", "-bad", ".hidden", "../escape", "has space", "a/b", strings.Repeat("a", 65)}
	for _, name := range invalid {
		if err := ValidateAutostartName(name); err == nil {
			t.Fatalf("expected invalid name %q to fail", name)
		}
	}
}

func TestValidateAutostartArgs(t *testing.T) {
	got, err := ValidateAutostartArgs([]string{"gbin", "aiusage", "agy", "--web"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []string{"aiusage", "agy", "--web"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("cleaned args = %v, want %v", got, want)
	}

	rejects := [][]string{
		{},
		{"gbin"},
		{"ps"},
		{"install"},
		{"aiusage", "agy", "--daemon"},
		{"aiusage", "agy", "--daemon=true"},
		{"httpfs", "./dist", "-d"},
		{"httpfs", "./dist", "--daemon"},
	}
	for _, args := range rejects {
		if _, err := ValidateAutostartArgs(args); err == nil {
			t.Fatalf("expected error for args %v", args)
		}
	}
}

func TestAutostartManagerDarwinLifecycle(t *testing.T) {
	tmp := t.TempDir()
	home := filepath.Join(tmp, ".gbin")
	userHome := filepath.Join(tmp, "user")
	workDir := filepath.Join(tmp, "work & dir")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}

	var calls [][]string
	mgr := &AutostartManager{
		Home:     home,
		UserHome: userHome,
		GOOS:     "darwin",
		UID:      501,
		Binary:   filepath.Join(home, "bin", "gbin"),
		PathEnv:  "/custom/bin:/usr/bin",
		RunCmd: func(name string, args ...string) ([]byte, error) {
			calls = append(calls, append([]string{name}, args...))
			if len(args) > 0 && args[0] == "bootout" {
				return []byte("not loaded"), errors.New("exit status 3")
			}
			return nil, nil
		},
	}

	entry, err := mgr.Add(AutostartAddOptions{
		Name:      "aiusage",
		Args:      []string{"aiusage", "agy", "--web", "--port", "8910"},
		WorkDir:   workDir,
		KeepAlive: true,
	})
	if err != nil {
		t.Fatalf("Add failed: %v", err)
	}

	wantUnit := filepath.Join(userHome, "Library", "LaunchAgents", "com.gbin.aiusage.plist")
	if entry.UnitFile != wantUnit {
		t.Fatalf("UnitFile = %q, want %q", entry.UnitFile, wantUnit)
	}
	data, err := os.ReadFile(entry.UnitFile)
	if err != nil {
		t.Fatalf("read plist failed: %v", err)
	}
	// 确认 XML 语法合法（含 & 转义）
	var doc any
	if err := xml.Unmarshal(data, &doc); err != nil {
		t.Fatalf("plist is not valid XML: %v\n%s", err, string(data))
	}
	plistText := string(data)
	for _, want := range []string{
		"<string>com.gbin.aiusage</string>",
		"<string>aiusage</string>",
		"<string>--web</string>",
		"work &amp; dir",
		"<key>RunAtLoad</key>\n  <true/>",
		"<key>KeepAlive</key>\n  <true/>",
	} {
		if !strings.Contains(plistText, want) {
			t.Fatalf("plist missing %q:\n%s", want, plistText)
		}
	}

	if len(calls) != 2 || calls[0][1] != "bootout" || calls[1][1] != "bootstrap" {
		t.Fatalf("unexpected launchctl calls: %v", calls)
	}

	// ListAllFrom 不应将 .autostart 元数据误识别为运行中服务
	running, err := ListAllFrom(StateRootFromHome(home))
	if err != nil || len(running) != 0 {
		t.Fatalf("expected 0 running entries, got err=%v len=%d", err, len(running))
	}

	// List 应返回 1 条自启配置
	list, err := mgr.List()
	if err != nil || len(list) != 1 || list[0].Name != "aiusage" {
		t.Fatalf("unexpected List result: err=%v list=%+v", err, list)
	}

	if !mgr.IsLoaded(entry) {
		t.Fatalf("expected IsLoaded true")
	}

	// Remove 应调用 bootout 并删除 plist 与元数据
	if _, err := mgr.Remove("aiusage"); err != nil {
		t.Fatalf("Remove failed: %v", err)
	}
	if _, err := os.Stat(entry.UnitFile); !os.IsNotExist(err) {
		t.Fatalf("expected plist removed")
	}
	listAfter, err := mgr.List()
	if err != nil || len(listAfter) != 0 {
		t.Fatalf("expected empty list after Remove, got err=%v len=%d", err, len(listAfter))
	}
	if _, err := mgr.Remove("aiusage"); err == nil {
		t.Fatalf("expected error removing non-existent service")
	}
}

func TestAutostartManagerLinuxLifecycle(t *testing.T) {
	tmp := t.TempDir()
	home := filepath.Join(tmp, ".gbin")
	userHome := filepath.Join(tmp, "user")
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "xdg"))

	var calls [][]string
	mgr := &AutostartManager{
		Home:     home,
		UserHome: userHome,
		GOOS:     "linux",
		UID:      1000,
		Binary:   filepath.Join(home, "bin", "gbin"),
		RunCmd: func(name string, args ...string) ([]byte, error) {
			calls = append(calls, append([]string{name}, args...))
			if len(args) >= 2 && args[1] == "is-enabled" {
				return []byte("enabled\n"), nil
			}
			return nil, nil
		},
	}

	entry, err := mgr.Add(AutostartAddOptions{
		Name:    "httpfs-docs",
		Args:    []string{"httpfs", "/tmp/docs", "-p", "8080"},
		NoStart: true,
	})
	if err != nil {
		t.Fatalf("Add failed: %v", err)
	}

	wantUnit := filepath.Join(tmp, "xdg", "systemd", "user", "gbin-httpfs-docs.service")
	if entry.UnitFile != wantUnit {
		t.Fatalf("UnitFile = %q, want %q", entry.UnitFile, wantUnit)
	}
	data, err := os.ReadFile(entry.UnitFile)
	if err != nil {
		t.Fatalf("read unit failed: %v", err)
	}
	unitText := string(data)
	for _, want := range []string{
		"Description=gbin autostart service (httpfs-docs)",
		"Restart=no",
		"ExecStart=",
		"\"httpfs\" \"/tmp/docs\" \"-p\" \"8080\"",
		"WantedBy=default.target",
	} {
		if !strings.Contains(unitText, want) {
			t.Fatalf("systemd unit missing %q:\n%s", want, unitText)
		}
	}

	// --no-start 时只调用 daemon-reload 和 enable（不带 --now）
	if len(calls) != 2 || !reflect.DeepEqual(calls[1], []string{"systemctl", "--user", "enable", "gbin-httpfs-docs.service"}) {
		t.Fatalf("unexpected systemctl calls: %v", calls)
	}

	if !mgr.IsLoaded(entry) {
		t.Fatalf("expected IsLoaded true")
	}

	calls = nil
	if _, err := mgr.Remove("httpfs-docs"); err != nil {
		t.Fatalf("Remove failed: %v", err)
	}
	if len(calls) != 2 || !reflect.DeepEqual(calls[0], []string{"systemctl", "--user", "disable", "--now", "gbin-httpfs-docs.service"}) || !reflect.DeepEqual(calls[1], []string{"systemctl", "--user", "daemon-reload"}) {
		t.Fatalf("unexpected remove systemctl calls: %v", calls)
	}
}

func TestResolveAutostartBinaryPrefersManagedPath(t *testing.T) {
	home := t.TempDir()
	binDir := filepath.Join(home, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	managed := filepath.Join(binDir, "gbin")
	if err := os.WriteFile(managed, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := ResolveAutostartBinary(home)
	if err != nil {
		t.Fatalf("ResolveAutostartBinary failed: %v", err)
	}
	if got != managed {
		t.Fatalf("got %q, want %q", got, managed)
	}
}
