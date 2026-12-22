package commands_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zengzhifei/gbin/commands"
)

func runGhfastCmd(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := commands.NewGhfast()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return buf.String(), err
}

func startLocalTCPListener(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen tcp: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

func pickUnreachableLocalIP(t *testing.T, port int) string {
	t.Helper()
	portStr := strconv.Itoa(port)
	for _, candidate := range []string{"::1", "127.0.0.2"} {
		conn, err := net.DialTimeout("tcp", net.JoinHostPort(candidate, portStr), 150*time.Millisecond)
		if err != nil {
			return candidate
		}
		_ = conn.Close()
	}
	t.Fatalf("could not find an unreachable loopback IP for port %d", port)
	return ""
}

func TestGhfastHostsMultiSourceProbeAndLifecycle(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)

	probePort := startLocalTCPListener(t)
	unreachableIP := pickUnreachableLocalIP(t, probePort)

	// 源 1：提供不可达环回 IP 和坏行，测试过滤与多源合并优选。
	src1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, "# comment line")
		fmt.Fprintln(w, "not-an-ip github.com")
		fmt.Fprintln(w, "0.0.0.0 bad.github.com")
		fmt.Fprintf(w, "%s github.com\n", unreachableIP)
		fmt.Fprintf(w, "%s unreachable.github.com\n", unreachableIP)
	}))
	defer src1.Close()

	// 源 2：提供本地可达 IP（127.0.0.1）。
	src2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, "127.0.0.1 github.com raw.githubusercontent.com")
	}))
	defer src2.Close()

	// 源 3：模拟源不可用（503），验证容错。
	srcFail := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer srcFail.Close()

	hostsFile := filepath.Join(tmpHome, "hosts")
	originalContent := "127.0.0.1 localhost\n10.0.0.2 intranet.local\n"
	if err := os.WriteFile(hostsFile, []byte(originalContent), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. 初始状态：未启用
	out, err := runGhfastCmd(t, "status", "--hosts-file", hostsFile)
	if err != nil {
		t.Fatalf("status failed: %v", err)
	}
	if !strings.Contains(out, "未启用") {
		t.Fatalf("expected 未启用, got:\n%s", out)
	}

	// 2. hosts test：仅测速不修改文件
	testOut, err := runGhfastCmd(t,
		"hosts", "test",
		"--hosts-file", hostsFile,
		"--probe-port", strconv.Itoa(probePort),
		"--timeout", "200ms",
		"--source", src1.URL,
		"--source", src2.URL,
		"--source", srcFail.URL,
		"--json",
	)
	if err != nil {
		t.Fatalf("hosts test failed: %v\n%s", err, testOut)
	}
	var testReport struct {
		DryRun   bool `json:"dry_run"`
		Tested   bool `json:"tested"`
		Selected []struct {
			Host       string `json:"host"`
			IP         string `json:"ip"`
			Candidates int    `json:"candidates"`
		} `json:"selected"`
		Skipped []struct {
			Host string `json:"host"`
		} `json:"skipped"`
		Sources []struct {
			OK bool `json:"ok"`
		} `json:"sources"`
	}
	if err := json.Unmarshal([]byte(testOut), &testReport); err != nil {
		t.Fatalf("decode test json: %v\n%s", err, testOut)
	}
	if !testReport.DryRun || !testReport.Tested {
		t.Fatalf("expected dry_run=true tested=true, got %+v", testReport)
	}
	if len(testReport.Sources) != 3 || !testReport.Sources[0].OK || !testReport.Sources[1].OK || testReport.Sources[2].OK {
		t.Fatalf("unexpected source results: %+v", testReport.Sources)
	}
	if len(testReport.Selected) != 2 {
		t.Fatalf("expected 2 selected hosts, got %+v", testReport.Selected)
	}
	if testReport.Selected[0].Host != "github.com" || testReport.Selected[0].IP != "127.0.0.1" || testReport.Selected[0].Candidates != 2 {
		t.Fatalf("unexpected github.com selection: %+v", testReport.Selected[0])
	}
	if len(testReport.Skipped) != 1 || testReport.Skipped[0].Host != "unreachable.github.com" {
		t.Fatalf("expected unreachable.github.com skipped, got %+v", testReport.Skipped)
	}
	afterTest, _ := os.ReadFile(hostsFile)
	if string(afterTest) != originalContent {
		t.Fatalf("hosts test should not modify file")
	}

	// 3. hosts update：真实写入受管区块并保留原有内容
	updateOut, err := runGhfastCmd(t,
		"hosts", "update",
		"--hosts-file", hostsFile,
		"--probe-port", strconv.Itoa(probePort),
		"--timeout", "200ms",
		"--source", src1.URL,
		"--source", src2.URL,
	)
	if err != nil {
		t.Fatalf("hosts update failed: %v\n%s", err, updateOut)
	}
	if !strings.Contains(updateOut, "已跳过 1 个不可达域名: unreachable.github.com") {
		t.Fatalf("expected skipped summary in output, got:\n%s", updateOut)
	}
	written, err := os.ReadFile(hostsFile)
	if err != nil {
		t.Fatal(err)
	}
	writtenStr := string(written)
	if !strings.Contains(writtenStr, "127.0.0.1 localhost") || !strings.Contains(writtenStr, "10.0.0.2 intranet.local") {
		t.Fatalf("original hosts content lost:\n%s", writtenStr)
	}
	if !strings.Contains(writtenStr, "127.0.0.1       github.com") || !strings.Contains(writtenStr, "raw.githubusercontent.com") {
		t.Fatalf("managed entries missing:\n%s", writtenStr)
	}
	if strings.Contains(writtenStr, "unreachable.github.com") {
		t.Fatalf("unreachable host should not be written:\n%s", writtenStr)
	}

	// 4. 再次 update（通过默认 `ghfast hosts`）：原地更新不产生重复区块
	if _, err := runGhfastCmd(t,
		"hosts",
		"--hosts-file", hostsFile,
		"--probe-port", strconv.Itoa(probePort),
		"--timeout", "200ms",
		"--source", src2.URL,
	); err != nil {
		t.Fatalf("second update failed: %v", err)
	}
	written2, _ := os.ReadFile(hostsFile)
	if strings.Count(string(written2), "# >>> gbin ghfast hosts >>>") != 1 {
		t.Fatalf("expected single managed block after second update:\n%s", string(written2))
	}

	// 5. status：检查已启用状态
	statusJSON, err := runGhfastCmd(t, "--hosts-file", hostsFile, "--json")
	if err != nil {
		t.Fatalf("root status --json failed: %v", err)
	}
	var stReport struct {
		Hosts struct {
			Enabled bool `json:"enabled"`
			Entries int  `json:"entries"`
			Stale   bool `json:"stale"`
		} `json:"hosts"`
	}
	if err := json.Unmarshal([]byte(statusJSON), &stReport); err != nil {
		t.Fatalf("decode status json: %v", err)
	}
	if !stReport.Hosts.Enabled || stReport.Hosts.Entries != 2 || stReport.Hosts.Stale {
		t.Fatalf("unexpected status: %+v", stReport.Hosts)
	}

	// 6. clean --dry-run 不修改文件；clean 清除受管区块并保留原有内容
	cleanDryOut, err := runGhfastCmd(t, "hosts", "clean", "--hosts-file", hostsFile, "--dry-run")
	if err != nil {
		t.Fatalf("clean --dry-run failed: %v", err)
	}
	if !strings.Contains(cleanDryOut, "[dry-run]") {
		t.Fatalf("expected dry-run output, got:\n%s", cleanDryOut)
	}
	stillThere, _ := os.ReadFile(hostsFile)
	if !strings.Contains(string(stillThere), "# >>> gbin ghfast hosts >>>") {
		t.Fatalf("clean --dry-run should not remove block")
	}

	if _, err := runGhfastCmd(t, "hosts", "clean", "--hosts-file", hostsFile); err != nil {
		t.Fatalf("clean failed: %v", err)
	}
	cleaned, _ := os.ReadFile(hostsFile)
	if string(cleaned) != originalContent {
		t.Fatalf("after clean:\ngot:\n%q\nwant:\n%q", string(cleaned), originalContent)
	}

	// 7. 再次 clean 幂等
	cleanAgain, err := runGhfastCmd(t, "hosts", "clean", "--hosts-file", hostsFile)
	if err != nil {
		t.Fatalf("second clean failed: %v", err)
	}
	if !strings.Contains(cleanAgain, "无需清理") {
		t.Fatalf("expected idempotent clean message, got:\n%s", cleanAgain)
	}
}

func TestGhfastConfigAndStaleWarning(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)

	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, "140.82.114.4 github.com")
	}))
	defer src.Close()

	hostsFile := filepath.Join(tmpHome, "hosts")
	cfgPath := filepath.Join(tmpHome, ".gbin_config.yml")
	cfgYAML := fmt.Sprintf(`ghfast:
  hosts:
    sources:
      - %s
    timeout: 2s
    stale_days: 3
    hosts_file: %s
`, src.URL, hostsFile)
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	// 使用配置中的 sources / hosts_file 和 --no-test 直接写入
	if _, err := runGhfastCmd(t, "hosts", "update", "--no-test"); err != nil {
		t.Fatalf("update with config failed: %v", err)
	}

	// 人工将 updated_at 改回 5 天前，触发 stale_days=3 提醒
	oldTime := time.Now().Add(-5 * 24 * time.Hour).Format(time.RFC3339)
	raw, err := os.ReadFile(hostsFile)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(raw), "\n")
	for i, l := range lines {
		if strings.HasPrefix(l, "# updated_at:") {
			lines[i] = "# updated_at: " + oldTime
		}
	}
	if err := os.WriteFile(hostsFile, []byte(strings.Join(lines, "\n")), 0o644); err != nil {
		t.Fatal(err)
	}

	statusOut, err := runGhfastCmd(t, "status")
	if err != nil {
		t.Fatalf("status failed: %v", err)
	}
	if !strings.Contains(statusOut, "已超过 3 天未更新") {
		t.Fatalf("expected stale warning, got:\n%s", statusOut)
	}
}

func TestGhfastBrokenBlockProtectionAndAllSourcesFail(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)

	hostsFile := filepath.Join(tmpHome, "hosts")
	broken := "127.0.0.1 localhost\n# >>> gbin ghfast hosts >>>\n140.82.114.4 github.com\n"
	if err := os.WriteFile(hostsFile, []byte(broken), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := runGhfastCmd(t, "status", "--hosts-file", hostsFile); err == nil {
		t.Fatal("expected error for broken managed block")
	}
	if _, err := runGhfastCmd(t, "hosts", "clean", "--hosts-file", hostsFile); err == nil {
		t.Fatal("expected clean error for broken managed block")
	}

	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer failSrv.Close()

	if _, err := runGhfastCmd(t, "hosts", "update", "--hosts-file", hostsFile, "--source", failSrv.URL); err == nil {
		t.Fatal("expected error when all sources fail")
	}
}
