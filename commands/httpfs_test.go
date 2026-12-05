package commands_test

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zengzhifei/gbin/commands"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

var addrPattern = regexp.MustCompile(`http://127\.0\.0\.1:\d+`)

func startTestHttpfs(t *testing.T, args ...string) (baseURL string, out *syncBuffer, stop func()) {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	out = &syncBuffer{}

	cmd := commands.NewHttpfs()
	cmd.SetIn(strings.NewReader(""))
	cmd.SetOut(out)
	cmd.SetErr(out)
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	fullArgs := append([]string{"--host", "127.0.0.1", "--port", "0"}, args...)
	cmd.SetArgs(fullArgs)

	errCh := make(chan error, 1)
	go func() {
		errCh <- cmd.ExecuteContext(ctx)
	}()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if m := addrPattern.FindString(out.String()); m != "" {
			baseURL = m
			break
		}
		select {
		case err := <-errCh:
			cancel()
			t.Fatalf("httpfs exited early: %v\noutput:\n%s", err, out.String())
		case <-time.After(10 * time.Millisecond):
		}
	}
	if baseURL == "" {
		cancel()
		<-errCh
		t.Fatalf("timed out waiting for httpfs listen address\noutput:\n%s", out.String())
	}

	var stopOnce sync.Once
	stop = func() {
		stopOnce.Do(func() {
			cancel()
			select {
			case err := <-errCh:
				if err != nil {
					t.Errorf("httpfs returned unexpected error on shutdown: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Errorf("timed out waiting for httpfs shutdown")
			}
		})
	}
	t.Cleanup(stop)
	return baseURL, out, stop
}

func runHttpfsError(t *testing.T, args ...string) error {
	t.Helper()
	var out bytes.Buffer
	cmd := commands.NewHttpfs()
	cmd.SetIn(strings.NewReader(""))
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	cmd.SetArgs(args)
	return cmd.Execute()
}

func TestHttpfsDirectoryListingAndNoMD5(t *testing.T) {
	root := t.TempDir()
	payload := []byte("hello httpfs\n")
	if err := os.WriteFile(filepath.Join(root, "hello.txt"), payload, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "subdir"), 0755); err != nil {
		t.Fatal(err)
	}

	sum := md5.Sum(payload)
	wantMD5 := hex.EncodeToString(sum[:])

	baseURL, _, stop := startTestHttpfs(t, root)
	resp, err := http.Get(baseURL + "/")
	if err != nil {
		t.Fatal(err)
	}
	bodyBytes, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET / status = %d, want 200", resp.StatusCode)
	}
	body := string(bodyBytes)
	for _, want := range []string{"subdir/", "hello.txt", wantMD5, "13B", `enctype="multipart/form-data"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("directory listing missing %q:\n%s", want, body)
		}
	}
	stop()

	// 验证 --no-md5 不展示 MD5 列与校验值
	baseURL2, _, _ := startTestHttpfs(t, "--dir", root, "--no-md5")
	resp2, err := http.Get(baseURL2 + "/")
	if err != nil {
		t.Fatal(err)
	}
	bodyBytes2, err := io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	body2 := string(bodyBytes2)
	if strings.Contains(body2, wantMD5) || strings.Contains(body2, "<th>MD5</th>") {
		t.Fatalf("--no-md5 listing should not include MD5:\n%s", body2)
	}
}

func TestHttpfsFilePreviewAndDownload(t *testing.T) {
	root := t.TempDir()
	code := "package main\nfunc main() {}\n"
	if err := os.WriteFile(filepath.Join(root, "main.go"), []byte(code), 0644); err != nil {
		t.Fatal(err)
	}

	baseURL, _, _ := startTestHttpfs(t, root)

	// 文本/源码文件预览应返回 text/plain; charset=utf-8
	resp, err := http.Get(baseURL + "/main.go")
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /main.go status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Fatalf("preview Content-Type = %q, want text/plain*", ct)
	}
	if string(body) != code {
		t.Fatalf("preview body = %q, want %q", string(body), code)
	}

	// ?download=1 应强制下载
	dlResp, err := http.Get(baseURL + "/main.go?download=1")
	if err != nil {
		t.Fatal(err)
	}
	dlBody, err := io.ReadAll(dlResp.Body)
	_ = dlResp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if ct := dlResp.Header.Get("Content-Type"); ct != "application/octet-stream" {
		t.Fatalf("download Content-Type = %q, want application/octet-stream", ct)
	}
	if cd := dlResp.Header.Get("Content-Disposition"); !strings.Contains(cd, "attachment") || !strings.Contains(cd, "main.go") {
		t.Fatalf("download Content-Disposition = %q, want attachment with filename", cd)
	}
	if string(dlBody) != code {
		t.Fatalf("download body = %q, want %q", string(dlBody), code)
	}
}

func TestHttpfsUploadAndFilenameSanitization(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "serve")
	if err := os.Mkdir(root, 0755); err != nil {
		t.Fatal(err)
	}

	baseURL, _, _ := startTestHttpfs(t, root)

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", "../../escape.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write([]byte("uploaded-content")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	resp, err := http.Post(baseURL+"/", writer.FormDataContentType(), &body)
	if err != nil {
		t.Fatal(err)
	}
	respBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST / status = %d, want 200\n%s", resp.StatusCode, string(respBody))
	}

	// 恶意文件名仅清洗为 escape.txt 写入 serve 目录，绝不写入上级目录
	got, err := os.ReadFile(filepath.Join(root, "escape.txt"))
	if err != nil {
		t.Fatalf("expected uploaded file inside root: %v", err)
	}
	if string(got) != "uploaded-content" {
		t.Fatalf("uploaded content = %q, want uploaded-content", string(got))
	}
	if _, err := os.Stat(filepath.Join(parent, "escape.txt")); !os.IsNotExist(err) {
		t.Fatalf("upload escaped root directory!")
	}
}

func TestHttpfsReadOnlyMode(t *testing.T) {
	root := t.TempDir()
	baseURL, _, _ := startTestHttpfs(t, "--read-only", root)

	getResp, err := http.Get(baseURL + "/")
	if err != nil {
		t.Fatal(err)
	}
	getBody, _ := io.ReadAll(getResp.Body)
	_ = getResp.Body.Close()
	if strings.Contains(string(getBody), `enctype="multipart/form-data"`) {
		t.Fatalf("read-only page should not render upload form")
	}

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", "blocked.txt")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = part.Write([]byte("nope"))
	_ = writer.Close()

	postResp, err := http.Post(baseURL+"/", writer.FormDataContentType(), &body)
	if err != nil {
		t.Fatal(err)
	}
	_ = postResp.Body.Close()
	if postResp.StatusCode != http.StatusForbidden {
		t.Fatalf("POST / in read-only mode = %d, want 403", postResp.StatusCode)
	}
}

func TestHttpfsBasicAuth(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "secret.txt"), []byte("topsecret"), 0644); err != nil {
		t.Fatal(err)
	}

	baseURL, _, _ := startTestHttpfs(t, "--user", "alice", "--pass", "s3cr3t", root)

	// 无认证
	respNoAuth, err := http.Get(baseURL + "/secret.txt")
	if err != nil {
		t.Fatal(err)
	}
	_ = respNoAuth.Body.Close()
	if respNoAuth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d, want 401", respNoAuth.StatusCode)
	}
	if respNoAuth.Header.Get("WWW-Authenticate") == "" {
		t.Fatalf("expected WWW-Authenticate header on 401")
	}

	// 错误凭据
	reqBad, _ := http.NewRequest(http.MethodGet, baseURL+"/secret.txt", nil)
	reqBad.SetBasicAuth("alice", "wrong")
	respBad, err := http.DefaultClient.Do(reqBad)
	if err != nil {
		t.Fatal(err)
	}
	_ = respBad.Body.Close()
	if respBad.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad auth status = %d, want 401", respBad.StatusCode)
	}

	// 正确凭据
	reqOK, _ := http.NewRequest(http.MethodGet, baseURL+"/secret.txt", nil)
	reqOK.SetBasicAuth("alice", "s3cr3t")
	respOK, err := http.DefaultClient.Do(reqOK)
	if err != nil {
		t.Fatal(err)
	}
	okBody, _ := io.ReadAll(respOK.Body)
	_ = respOK.Body.Close()
	if respOK.StatusCode != http.StatusOK || string(okBody) != "topsecret" {
		t.Fatalf("valid auth got status=%d body=%q", respOK.StatusCode, string(okBody))
	}
}

func TestHttpfsPathTraversalProtection(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "public")
	if err := os.Mkdir(root, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(parent, "outside.txt"), []byte("do-not-leak"), 0644); err != nil {
		t.Fatal(err)
	}

	baseURL, _, _ := startTestHttpfs(t, root)
	for _, reqPath := range []string{"/../outside.txt", "/%2e%2e/outside.txt", "/sub/../../outside.txt"} {
		resp, err := http.Get(baseURL + reqPath)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusOK || strings.Contains(string(body), "do-not-leak") {
			t.Fatalf("path traversal %q leaked outside file: status=%d body=%q", reqPath, resp.StatusCode, string(body))
		}
	}
}

func TestHttpfsArgValidationErrors(t *testing.T) {
	root := t.TempDir()
	filePath := filepath.Join(root, "afile.txt")
	if err := os.WriteFile(filePath, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}

	cases := [][]string{
		{"--user", "only-user"},
		{"--pass", "only-pass"},
		{"--port", "70000"},
		{"--port", "-1"},
		{"--dir", root, root},
		{filepath.Join(root, "missing")},
		{filePath},
	}
	for _, args := range cases {
		if err := runHttpfsError(t, args...); err == nil {
			t.Fatalf("expected error for args %v, got nil", args)
		}
	}
}
