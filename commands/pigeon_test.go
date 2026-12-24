package commands_test

import (
	"bufio"
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/zengzhifei/gbin/commands"
)

func runPigeon(t *testing.T, stdin string, args ...string) (string, string, error) {
	t.Helper()
	cmd := commands.NewPigeon()
	var stdout, stderr bytes.Buffer
	cmd.SetIn(strings.NewReader(stdin))
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	cmd.SetArgs(args)
	err := cmd.Execute()
	return stdout.String(), stderr.String(), err
}

func writePigeonConfig(t *testing.T, pigeonCfg map[string]any) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	data, err := yaml.Marshal(map[string]any{"pigeon": pigeonCfg})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".gbin_config.yml"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestPigeonWeComTextAndMarkdown(t *testing.T) {
	var (
		mu       sync.Mutex
		payloads []map[string]any
		errCode  int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var p map[string]any
		_ = json.Unmarshal(body, &p)
		mu.Lock()
		payloads = append(payloads, p)
		code := errCode
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"errcode":%d,"errmsg":"mock"}`, code)
	}))
	defer srv.Close()

	t.Setenv("TEST_WECOM_KEY", "secret-wecom-key-123456")
	writePigeonConfig(t, map[string]any{
		"default": "wx",
		"channels": map[string]any{
			"wx": map[string]any{
				"type":                  "wecom",
				"webhook":               srv.URL + "/send?key=${TEST_WECOM_KEY}",
				"mentioned_list":        []string{"@all"},
				"mentioned_mobile_list": []string{"13800000000"},
			},
		},
	})

	out, _, err := runPigeon(t, "", "-t", "部署通知", "服务已上线")
	if err != nil {
		t.Fatalf("wecom text failed: %v", err)
	}
	if !strings.Contains(out, "已发送到 wx (wecom)") {
		t.Fatalf("unexpected stdout: %s", out)
	}

	_, _, err = runPigeon(t, "正文第一行\n", "--md", "-t", "构建报告")
	if err != nil {
		t.Fatalf("wecom markdown failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(payloads) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(payloads))
	}
	if payloads[0]["msgtype"] != "text" {
		t.Fatalf("expected text msgtype, got %v", payloads[0]["msgtype"])
	}
	textObj := payloads[0]["text"].(map[string]any)
	if textObj["content"] != "【部署通知】\n服务已上线" {
		t.Fatalf("unexpected text content: %v", textObj["content"])
	}
	if len(textObj["mentioned_list"].([]any)) != 1 || textObj["mentioned_list"].([]any)[0] != "@all" {
		t.Fatalf("unexpected mentioned_list: %v", textObj["mentioned_list"])
	}

	if payloads[1]["msgtype"] != "markdown" {
		t.Fatalf("expected markdown msgtype, got %v", payloads[1]["msgtype"])
	}
	mdObj := payloads[1]["markdown"].(map[string]any)
	if mdObj["content"] != "### 构建报告\n正文第一行" {
		t.Fatalf("unexpected markdown content: %v", mdObj["content"])
	}

	// 验证企业微信接口返回业务错误时能正确报错
	errCode = 93000
	mu.Unlock()
	_, errOut, err := runPigeon(t, "", "失败测试")
	mu.Lock()
	if err == nil || !strings.Contains(errOut, "errcode=93000") {
		t.Fatalf("expected wecom api error, got err=%v stderr=%s", err, errOut)
	}
}

func TestPigeonDingTalkAndFeishuSigning(t *testing.T) {
	var (
		mu        sync.Mutex
		ddQuery   string
		ddPayload map[string]any
		fsPayload map[string]any
		ddSecret  = "SEC_test_dingtalk"
		fsSecret  = "SEC_test_feishu"
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var p map[string]any
		_ = json.Unmarshal(body, &p)
		mu.Lock()
		switch r.URL.Path {
		case "/dingtalk":
			ddQuery = r.URL.RawQuery
			ddPayload = p
			_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
		case "/feishu":
			fsPayload = p
			_, _ = w.Write([]byte(`{"code":0,"msg":"success"}`))
		}
		mu.Unlock()
	}))
	defer srv.Close()

	writePigeonConfig(t, map[string]any{
		"channels": map[string]any{
			"dd": map[string]any{
				"type":    "dingtalk",
				"webhook": srv.URL + "/dingtalk?access_token=abc",
				"secret":  ddSecret,
			},
			"fs": map[string]any{
				"type":    "feishu",
				"webhook": srv.URL + "/feishu",
				"secret":  fsSecret,
			},
		},
	})

	out, _, err := runPigeon(t, "", "-c", "dd,fs", "--md", "-t", "巡检", "一切正常")
	if err != nil {
		t.Fatalf("dingtalk/feishu send failed: %v", err)
	}
	if !strings.Contains(out, "dd (dingtalk)") || !strings.Contains(out, "fs (feishu)") {
		t.Fatalf("unexpected stdout: %s", out)
	}

	mu.Lock()
	defer mu.Unlock()

	// 校验钉钉加签
	q, err := parseQuery(ddQuery)
	if err != nil {
		t.Fatal(err)
	}
	ts := q["timestamp"]
	sign := q["sign"]
	if ts == "" || sign == "" {
		t.Fatalf("missing dingtalk signature query: %s", ddQuery)
	}
	mac := hmac.New(sha256.New, []byte(ddSecret))
	mac.Write([]byte(ts + "\n" + ddSecret))
	wantSign := base64.StdEncoding.EncodeToString(mac.Sum(nil))
	if sign != wantSign {
		t.Fatalf("dingtalk sign mismatch: got %s want %s", sign, wantSign)
	}
	if ddPayload["msgtype"] != "markdown" {
		t.Fatalf("unexpected dingtalk payload: %v", ddPayload)
	}

	// 校验飞书加签与卡片结构
	fsTS, _ := fsPayload["timestamp"].(string)
	fsSign, _ := fsPayload["sign"].(string)
	if fsTS == "" || fsSign == "" {
		t.Fatalf("missing feishu signature: %v", fsPayload)
	}
	fsMac := hmac.New(sha256.New, []byte(fsTS+"\n"+fsSecret))
	wantFsSign := base64.StdEncoding.EncodeToString(fsMac.Sum(nil))
	if fsSign != wantFsSign {
		t.Fatalf("feishu sign mismatch: got %s want %s", fsSign, wantFsSign)
	}
	if fsPayload["msg_type"] != "interactive" {
		t.Fatalf("unexpected feishu msg_type: %v", fsPayload["msg_type"])
	}
}

func parseQuery(raw string) (map[string]string, error) {
	u, err := http.NewRequest(http.MethodGet, "http://example.com/?"+raw, nil)
	if err != nil {
		return nil, err
	}
	res := make(map[string]string)
	for k, vals := range u.URL.Query() {
		if len(vals) > 0 {
			res[k] = vals[0]
		}
	}
	return res, nil
}

func TestPigeonWebhookTemplateAndHeaders(t *testing.T) {
	var (
		gotMethod string
		gotAuth   string
		gotCT     string
		gotBody   string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotAuth = r.Header.Get("Authorization")
		gotCT = r.Header.Get("Content-Type")
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	t.Setenv("HOOK_TOKEN", "tok-999")
	writePigeonConfig(t, map[string]any{
		"default": "hook",
		"channels": map[string]any{
			"hook": map[string]any{
				"type":   "webhook",
				"url":    srv.URL + "/push",
				"method": "PUT",
				"headers": map[string]string{
					"Authorization": "Bearer ${HOOK_TOKEN}",
					"Content-Type":  "application/json",
				},
				"body": `{"t": {{json .Title}}, "b": {{json .Body}}, "f": {{json .Format}}}`,
			},
		},
	})

	_, _, err := runPigeon(t, "", "-t", `标题"引号"`, "内容\n第二行")
	if err != nil {
		t.Fatalf("webhook failed: %v", err)
	}
	if gotMethod != http.MethodPut || gotAuth != "Bearer tok-999" || gotCT != "application/json" {
		t.Fatalf("unexpected request meta: method=%s auth=%s ct=%s", gotMethod, gotAuth, gotCT)
	}
	var parsed map[string]string
	if err := json.Unmarshal([]byte(gotBody), &parsed); err != nil {
		t.Fatalf("invalid rendered json %q: %v", gotBody, err)
	}
	if parsed["t"] != `标题"引号"` || parsed["b"] != "内容\n第二行" || parsed["f"] != "text" {
		t.Fatalf("unexpected webhook payload: %+v", parsed)
	}
}

type mockSMTPResult struct {
	authLine string
	mailFrom string
	rcptTo   []string
	data     string
}

func startMockSMTP(t *testing.T) (string, int, <-chan mockSMTPResult) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	resCh := make(chan mockSMTPResult, 4)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				var res mockSMTPResult
				rw := bufio.NewReadWriter(bufio.NewReader(c), bufio.NewWriter(c))
				writeLine := func(s string) {
					_, _ = rw.WriteString(s + "\r\n")
					_ = rw.Flush()
				}
				writeLine("220 mock.smtp.local ESMTP")
				for {
					line, err := rw.ReadString('\n')
					if err != nil {
						return
					}
					line = strings.TrimRight(line, "\r\n")
					upper := strings.ToUpper(line)
					switch {
					case strings.HasPrefix(upper, "EHLO"), strings.HasPrefix(upper, "HELO"):
						writeLine("250-mock.smtp.local")
						writeLine("250 AUTH PLAIN")
					case strings.HasPrefix(upper, "AUTH PLAIN"):
						res.authLine = line
						writeLine("235 Authentication successful")
					case strings.HasPrefix(upper, "MAIL FROM:"):
						res.mailFrom = strings.TrimSpace(line[len("MAIL FROM:"):])
						writeLine("250 OK")
					case strings.HasPrefix(upper, "RCPT TO:"):
						res.rcptTo = append(res.rcptTo, strings.TrimSpace(line[len("RCPT TO:"):]))
						writeLine("250 OK")
					case upper == "DATA":
						writeLine("354 End data with <CR><LF>.<CR><LF>")
						var buf strings.Builder
						for {
							dl, err := rw.ReadString('\n')
							if err != nil {
								return
							}
							if dl == ".\r\n" || dl == ".\n" {
								break
							}
							buf.WriteString(dl)
						}
						res.data = buf.String()
						writeLine("250 Queued")
					case upper == "QUIT":
						writeLine("221 Bye")
						resCh <- res
						return
					default:
						writeLine("250 OK")
					}
				}
			}(conn)
		}
	}()

	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(portStr)
	return host, port, resCh
}

func TestPigeonEmailSMTP(t *testing.T) {
	host, port, resCh := startMockSMTP(t)

	// 验证密码中包含裸 $ 不会被错误展开，而 ${ENV} 会被正常展开
	t.Setenv("TEST_SMTP_PASS", "p@ss$123")
	writePigeonConfig(t, map[string]any{
		"default": "mail",
		"channels": map[string]any{
			"mail": map[string]any{
				"type": "email",
				"host": host,
				"port": port,
				"user": "bot@example.com",
				"pass": "${TEST_SMTP_PASS}",
				"to":   []string{"alice@example.com"},
				"tls":  "none",
			},
		},
	})

	out, _, err := runPigeon(t, "", "--format", "html", "--to", "bob@example.com,carol@example.com", "-t", "构建成功", "<b>OK</b>")
	if err != nil {
		t.Fatalf("email send failed: %v", err)
	}
	if !strings.Contains(out, "已发送到 mail (email)") {
		t.Fatalf("unexpected stdout: %s", out)
	}

	res := <-resCh
	wantAuth := "AUTH PLAIN " + base64.StdEncoding.EncodeToString([]byte("\x00bot@example.com\x00p@ss$123"))
	if res.authLine != wantAuth {
		t.Fatalf("unexpected auth line: got %q want %q", res.authLine, wantAuth)
	}
	if res.mailFrom != "<bot@example.com>" {
		t.Fatalf("unexpected mailFrom: %q", res.mailFrom)
	}
	if len(res.rcptTo) != 2 || res.rcptTo[0] != "<bob@example.com>" || res.rcptTo[1] != "<carol@example.com>" {
		t.Fatalf("unexpected rcptTo: %v", res.rcptTo)
	}
	if !strings.Contains(res.data, "Content-Type: text/html; charset=UTF-8") {
		t.Fatalf("expected html content-type in email data:\n%s", res.data)
	}
	if !strings.Contains(res.data, "<b>OK</b>") {
		t.Fatalf("expected body in email data:\n%s", res.data)
	}
}

func TestPigeonPartialFailureFileInputListAndDryRun(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if r.URL.Path == "/ok" {
			_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("boom"))
	}))
	defer srv.Close()

	writePigeonConfig(t, map[string]any{
		"default": []string{"ok_wx"},
		"channels": map[string]any{
			"ok_wx": map[string]any{
				"type":    "wecom",
				"webhook": srv.URL + "/ok?key=supersecretkey12345",
			},
			"bad_hook": map[string]any{
				"type": "webhook",
				"url":  srv.URL + "/fail?token=secret987654321",
			},
			"my_mail": map[string]any{
				"type": "email",
				"host": "smtp.example.com",
				"port": 465,
				"user": "me@example.com",
				"pass": "my-very-secret-pass",
				"to":   "you@example.com",
			},
		},
	})

	// 1. list 命令脱敏校验
	listOut, _, err := runPigeon(t, "", "list")
	if err != nil {
		t.Fatalf("list failed: %v", err)
	}
	if strings.Contains(listOut, "supersecretkey12345") || strings.Contains(listOut, "secret987654321") || strings.Contains(listOut, "my-very-secret-pass") {
		t.Fatalf("list output leaked secret:\n%s", listOut)
	}
	if !strings.Contains(listOut, "ok_wx (默认)") {
		t.Fatalf("expected default marker in list output:\n%s", listOut)
	}

	// 2. --dry-run 不发送请求
	dryOut, _, err := runPigeon(t, "", "--dry-run", "-c", "ok_wx", "-t", "演练", "hello")
	if err != nil {
		t.Fatalf("dry-run failed: %v", err)
	}
	if hits != 0 {
		t.Fatalf("dry-run should not make HTTP requests, got %d", hits)
	}
	if !strings.Contains(dryOut, "[dry-run] 渠道: ok_wx (wecom)") || strings.Contains(dryOut, "supersecretkey12345") {
		t.Fatalf("unexpected dry-run output:\n%s", dryOut)
	}

	// 3. --file 输入 + 部分失败不阻断其他渠道
	msgFile := filepath.Join(t.TempDir(), "msg.txt")
	if err := os.WriteFile(msgFile, []byte("来自文件的正文\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, err := runPigeon(t, "", "-c", "bad_hook,ok_wx", "-f", msgFile)
	if err == nil {
		t.Fatal("expected error when one channel fails")
	}
	if !strings.Contains(stderr, "bad_hook") || !strings.Contains(stdout, "已发送到 ok_wx") {
		t.Fatalf("expected partial success output, stdout=%q stderr=%q", stdout, stderr)
	}
	if hits != 2 {
		t.Fatalf("expected both channels attempted, got %d hits", hits)
	}

	// 4. 校验错误分支：空内容、参数与 --file 互斥、未知渠道
	if _, _, err := runPigeon(t, ""); err == nil {
		t.Fatal("expected error on empty message")
	}
	if _, _, err := runPigeon(t, "", "-f", msgFile, "extra arg"); err == nil {
		t.Fatal("expected error when both args and --file are provided")
	}
	if _, _, err := runPigeon(t, "", "-c", "nonexistent", "hi"); err == nil {
		t.Fatal("expected error for unknown channel")
	}
}

func TestPigeonMissingEnvVar(t *testing.T) {
	writePigeonConfig(t, map[string]any{
		"default": "wx",
		"channels": map[string]any{
			"wx": map[string]any{
				"type":    "wecom",
				"webhook": "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=${PIGEON_MISSING_ENV_XYZ}",
			},
		},
	})

	_, stderr, err := runPigeon(t, "", "测试")
	if err == nil || !strings.Contains(stderr, "PIGEON_MISSING_ENV_XYZ") {
		t.Fatalf("expected missing env error, got err=%v stderr=%s", err, stderr)
	}
}
