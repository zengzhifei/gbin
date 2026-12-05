package commands

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"html/template"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/zengzhifei/gbin/internal/registry"
)

func init() {
	registry.Register(registry.Spec{New: NewHttpfs})
}

// NewHttpfs 定义轻量 HTTP 文件服务命令 httpfs，支持目录浏览、文件上传下载与 Basic Auth。
func NewHttpfs() *cobra.Command {
	var (
		dirFlag  string
		port     int
		host     string
		user     string
		pass     string
		readOnly bool
		noMD5    bool
	)

	cmd := &cobra.Command{
		Use:   "httpfs [目录]",
		Short: "启动轻量 HTTP 文件服务（支持目录浏览、上传下载与 Basic 认证）",
		Example: "  gbin httpfs                            # 以当前目录启动文件服务（默认 8899 端口）\n" +
			"  gbin httpfs ./dist -p 8080             # 指定目录和监听端口\n" +
			"  gbin httpfs --user admin --pass secret # 启用 Basic Auth 认证\n" +
			"  gbin httpfs --read-only                # 只读模式，禁用文件上传",
		Args: cobra.MaximumNArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			if port < 0 || port > 65535 {
				return fmt.Errorf("--port 端口超出有效范围 (0-65535): %d", port)
			}
			if (user == "") != (pass == "") {
				return fmt.Errorf("--user 与 --pass 必须成对指定")
			}
			if dirFlag != "" && len(args) > 0 {
				return fmt.Errorf("不能同时指定 --dir 与位置参数目录")
			}

			targetDir := "."
			if dirFlag != "" {
				targetDir = dirFlag
			} else if len(args) > 0 {
				targetDir = args[0]
			}

			rootAbs, err := filepath.Abs(targetDir)
			if err != nil {
				return fmt.Errorf("解析服务目录失败: %w", err)
			}
			info, err := os.Stat(rootAbs)
			if err != nil {
				return fmt.Errorf("服务目录不可用: %w", err)
			}
			if !info.IsDir() {
				return fmt.Errorf("目标路径不是目录: %s", rootAbs)
			}

			listenHost := host
			if listenHost == "" {
				listenHost = "0.0.0.0"
			}
			ln, err := net.Listen("tcp", net.JoinHostPort(listenHost, strconv.Itoa(port)))
			if err != nil {
				return fmt.Errorf("监听端口失败: %w", err)
			}

			actualPort := port
			if tcpAddr, ok := ln.Addr().(*net.TCPAddr); ok {
				actualPort = tcpAddr.Port
			}

			var outMu sync.Mutex
			out := c.OutOrStdout()
			logf := func(format string, a ...any) {
				outMu.Lock()
				defer outMu.Unlock()
				_, _ = fmt.Fprintf(out, format, a...)
			}

			printHttpfsBanner(logf, rootAbs, host, actualPort, user != "", readOnly)

			handler := newHttpfsHandler(httpfsConfig{
				rootAbs:  rootAbs,
				user:     user,
				pass:     pass,
				readOnly: readOnly,
				noMD5:    noMD5,
				logf:     logf,
			})

			srv := &http.Server{
				Handler:           handler,
				ReadHeaderTimeout: 10 * time.Second,
			}

			baseCtx := c.Context()
			if baseCtx == nil {
				baseCtx = context.Background()
			}
			ctx, stop := signal.NotifyContext(baseCtx, os.Interrupt, syscall.SIGTERM)
			defer stop()

			serveErr := make(chan error, 1)
			go func() {
				serveErr <- srv.Serve(ln)
			}()

			select {
			case err := <-serveErr:
				if errors.Is(err, http.ErrServerClosed) {
					return nil
				}
				return err
			case <-ctx.Done():
				shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = srv.Shutdown(shutdownCtx)
				err := <-serveErr
				if errors.Is(err, http.ErrServerClosed) {
					return nil
				}
				return err
			}
		},
	}

	cmd.Flags().StringVar(&dirFlag, "dir", "", "服务根目录（与位置参数二选一，默认当前目录）")
	cmd.Flags().IntVarP(&port, "port", "p", 8899, "监听端口（0 表示自动分配可用端口）")
	cmd.Flags().StringVarP(&host, "host", "H", "", "监听地址（默认监听全部网卡 0.0.0.0）")
	cmd.Flags().StringVar(&user, "user", "", "Basic Auth 用户名（需与 --pass 成对使用）")
	cmd.Flags().StringVar(&pass, "pass", "", "Basic Auth 密码（需与 --user 成对使用）")
	cmd.Flags().BoolVar(&readOnly, "read-only", false, "只读模式，禁用文件上传")
	cmd.Flags().BoolVar(&noMD5, "no-md5", false, "目录列表不计算文件 MD5")

	return cmd
}

type httpfsConfig struct {
	rootAbs  string
	user     string
	pass     string
	readOnly bool
	noMD5    bool
	logf     func(format string, a ...any)
}

func printHttpfsBanner(logf func(string, ...any), rootAbs, host string, port int, authEnabled, readOnly bool) {
	logf("服务目录: %s\n", rootAbs)
	if host == "" || host == "0.0.0.0" || host == "::" {
		logf("访问地址: http://127.0.0.1:%d\n", port)
		for _, ip := range localIPv4Addrs() {
			logf("局域网地址: http://%s:%d\n", ip, port)
		}
	} else {
		logf("访问地址: http://%s\n", net.JoinHostPort(host, strconv.Itoa(port)))
	}
	authLabel := "未启用"
	if authEnabled {
		authLabel = "已启用"
	}
	modeLabel := "读写（支持上传）"
	if readOnly {
		modeLabel = "只读（禁止上传）"
	}
	logf("Basic Auth: %s | 模式: %s\n", authLabel, modeLabel)
	logf("按 Ctrl+C 停止服务\n")
}

func localIPv4Addrs() []string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var ips []string
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			ipNet, ok := addr.(*net.IPNet)
			if !ok {
				continue
			}
			v4 := ipNet.IP.To4()
			if v4 == nil || v4.IsLoopback() {
				continue
			}
			ips = append(ips, v4.String())
		}
	}
	return ips
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (sr *statusRecorder) WriteHeader(code int) {
	sr.status = code
	sr.ResponseWriter.WriteHeader(code)
}

func newHttpfsHandler(cfg httpfsConfig) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		defer func() {
			if cfg.logf != nil {
				cfg.logf("[%s] %s %s %d (%s)\n",
					time.Now().Format("15:04:05"),
					r.Method,
					r.URL.Path,
					rec.status,
					time.Since(start).Round(time.Millisecond),
				)
			}
		}()

		if cfg.user != "" {
			u, p, ok := r.BasicAuth()
			if !ok ||
				subtle.ConstantTimeCompare([]byte(u), []byte(cfg.user)) != 1 ||
				subtle.ConstantTimeCompare([]byte(p), []byte(cfg.pass)) != 1 {
				rec.Header().Set("WWW-Authenticate", `Basic realm="gbin httpfs"`)
				http.Error(rec, "Unauthorized", http.StatusUnauthorized)
				return
			}
		}

		if strings.ContainsRune(r.URL.Path, '\x00') {
			http.Error(rec, "Bad Request", http.StatusBadRequest)
			return
		}

		cleanURLPath := path.Clean("/" + r.URL.Path)
		rel := strings.TrimPrefix(cleanURLPath, "/")
		absPath := filepath.Join(cfg.rootAbs, filepath.FromSlash(rel))
		if !isWithinRoot(cfg.rootAbs, absPath) {
			http.Error(rec, "Forbidden", http.StatusForbidden)
			return
		}

		switch r.Method {
		case http.MethodGet, http.MethodHead:
			serveGetOrHead(rec, r, cfg, cleanURLPath, absPath)
		case http.MethodPost:
			serveUpload(rec, r, cfg, cleanURLPath, absPath)
		default:
			http.Error(rec, "Method Not Allowed", http.StatusMethodNotAllowed)
		}
	})
}

func isWithinRoot(rootAbs, targetAbs string) bool {
	if targetAbs == rootAbs {
		return true
	}
	prefix := rootAbs
	if !strings.HasSuffix(prefix, string(os.PathSeparator)) {
		prefix += string(os.PathSeparator)
	}
	return strings.HasPrefix(targetAbs, prefix)
}

func serveGetOrHead(w http.ResponseWriter, r *http.Request, cfg httpfsConfig, cleanURLPath, absPath string) {
	info, err := os.Stat(absPath)
	if err != nil {
		if os.IsNotExist(err) {
			http.Error(w, "Not Found", http.StatusNotFound)
			return
		}
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	if info.IsDir() {
		if !strings.HasSuffix(r.URL.Path, "/") {
			target := cleanURLPath + "/"
			if r.URL.RawQuery != "" {
				target += "?" + r.URL.RawQuery
			}
			http.Redirect(w, r, target, http.StatusMovedPermanently)
			return
		}
		renderDirectory(w, r, cfg, cleanURLPath, absPath)
		return
	}

	f, err := os.Open(absPath)
	if err != nil {
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	defer f.Close()

	if r.URL.Query().Has("download") {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", "attachment; filename*=UTF-8''"+url.PathEscape(filepath.Base(absPath)))
	} else if isPreviewTextExt(filepath.Ext(absPath)) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	}
	http.ServeContent(w, r, info.Name(), info.ModTime(), f)
}

func isPreviewTextExt(ext string) bool {
	switch strings.ToLower(ext) {
	case ".go", ".py", ".java", ".c", ".h", ".cpp", ".rs", ".js", ".ts",
		".sh", ".yml", ".yaml", ".toml", ".md", ".log", ".json", ".xml",
		".sql", ".ini", ".conf", ".txt":
		return true
	default:
		return false
	}
}

type dirEntryView struct {
	Name         string
	DisplayName  string
	IsDir        bool
	Href         string
	DownloadHref string
	MD5          string
	Size         string
	ModTime      string
}

type breadcrumb struct {
	Label string
	Href  string
}

type dirPageData struct {
	Title       string
	CurrentPath string
	ParentHref  string
	Breadcrumbs []breadcrumb
	ReadOnly    bool
	ShowMD5     bool
	Entries     []dirEntryView
}

func renderDirectory(w http.ResponseWriter, r *http.Request, cfg httpfsConfig, cleanURLPath, absPath string) {
	entries, err := os.ReadDir(absPath)
	if err != nil {
		http.Error(w, "无法读取目录", http.StatusForbidden)
		return
	}

	items := make([]dirEntryView, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		fullPath := filepath.Join(absPath, name)
		info, err := os.Stat(fullPath)
		if err != nil {
			continue
		}

		isDir := info.IsDir()
		escaped := url.PathEscape(name)
		view := dirEntryView{
			Name:        name,
			DisplayName: name,
			IsDir:       isDir,
			Href:        escaped,
			MD5:         "-",
			Size:        "-",
			ModTime:     info.ModTime().Format("2006-01-02 15:04:05"),
		}
		if isDir {
			view.DisplayName += "/"
			view.Href += "/"
		} else {
			view.DownloadHref = escaped + "?download=1"
			view.Size = formatSize(info.Size())
			if !cfg.noMD5 {
				if sum, err := fileMD5Hex(fullPath); err == nil {
					view.MD5 = sum
				}
			}
		}
		items = append(items, view)
	}

	sort.Slice(items, func(i, j int) bool {
		if items[i].IsDir != items[j].IsDir {
			return items[i].IsDir
		}
		li, lj := strings.ToLower(items[i].Name), strings.ToLower(items[j].Name)
		if li != lj {
			return li < lj
		}
		return items[i].Name < items[j].Name
	})

	currentPath := "/"
	if cleanURLPath != "/" {
		currentPath = cleanURLPath + "/"
	}
	parentHref := ""
	if cleanURLPath != "/" {
		parentHref = "../"
	}

	data := dirPageData{
		Title:       "目录列表: " + currentPath,
		CurrentPath: currentPath,
		ParentHref:  parentHref,
		Breadcrumbs: buildBreadcrumbs(cleanURLPath),
		ReadOnly:    cfg.readOnly,
		ShowMD5:     !cfg.noMD5,
		Entries:     items,
	}

	var buf bytes.Buffer
	if err := dirPageTmpl.Execute(&buf, data); err != nil {
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(buf.Len()))
	if r.Method == http.MethodHead {
		return
	}
	_, _ = buf.WriteTo(w)
}

func buildBreadcrumbs(cleanURLPath string) []breadcrumb {
	crumbs := []breadcrumb{{Label: "首页", Href: "/"}}
	trimmed := strings.Trim(cleanURLPath, "/")
	if trimmed == "" {
		return crumbs
	}
	parts := strings.Split(trimmed, "/")
	acc := ""
	for _, p := range parts {
		acc += "/" + url.PathEscape(p)
		crumbs = append(crumbs, breadcrumb{
			Label: p,
			Href:  acc + "/",
		})
	}
	return crumbs
}

func fileMD5Hex(filePath string) (string, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return "", err
	}
	defer f.Close()

	h := md5.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func serveUpload(w http.ResponseWriter, r *http.Request, cfg httpfsConfig, cleanURLPath, absPath string) {
	if cfg.readOnly {
		http.Error(w, "只读模式已禁用上传", http.StatusForbidden)
		return
	}

	info, err := os.Stat(absPath)
	if err != nil {
		if os.IsNotExist(err) {
			http.Error(w, "Not Found", http.StatusNotFound)
			return
		}
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	if !info.IsDir() {
		http.Error(w, "上传目标必须为目录", http.StatusBadRequest)
		return
	}

	mr, err := r.MultipartReader()
	if err != nil {
		http.Error(w, "请求格式必须为 multipart/form-data", http.StatusBadRequest)
		return
	}

	var uploaded []string
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			http.Error(w, "读取上传数据失败: "+err.Error(), http.StatusBadRequest)
			return
		}

		rawName := part.FileName()
		if rawName == "" {
			_ = part.Close()
			continue
		}
		safeName, ok := sanitizeUploadFilename(rawName)
		if !ok {
			_ = part.Close()
			http.Error(w, "非法的上传文件名", http.StatusBadRequest)
			return
		}

		destPath := filepath.Join(absPath, safeName)
		if err := saveUploadedPart(absPath, destPath, part); err != nil {
			_ = part.Close()
			http.Error(w, "保存上传文件失败: "+err.Error(), http.StatusInternalServerError)
			return
		}
		_ = part.Close()
		uploaded = append(uploaded, safeName)
	}

	if len(uploaded) == 0 {
		http.Error(w, "未找到有效的上传文件", http.StatusBadRequest)
		return
	}

	backHref := "/"
	if cleanURLPath != "/" {
		backHref = cleanURLPath + "/"
	}
	var buf bytes.Buffer
	if err := uploadResultTmpl.Execute(&buf, struct {
		Files    []string
		BackHref string
		Time     string
	}{
		Files:    uploaded,
		BackHref: backHref,
		Time:     time.Now().Format("2006-01-02 15:04:05"),
	}); err != nil {
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(buf.Len()))
	_, _ = buf.WriteTo(w)
}

func sanitizeUploadFilename(raw string) (string, bool) {
	normalized := strings.ReplaceAll(raw, "\\", "/")
	base := path.Base(normalized)
	if base == "" || base == "." || base == ".." || base == "/" {
		return "", false
	}
	if strings.ContainsRune(base, '\x00') || strings.ContainsRune(base, '/') {
		return "", false
	}
	return base, true
}

func saveUploadedPart(dirPath, destPath string, src io.Reader) error {
	tmp, err := os.CreateTemp(dirPath, ".httpfs-upload-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := io.Copy(tmp, src); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0644); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, destPath); err != nil {
		return err
	}
	renamed = true
	return nil
}

var dirPageTmpl = template.Must(template.New("dir").Parse(`<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>{{.Title}}</title>
<style>
  body { font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, sans-serif; margin: 24px auto; max-width: 1080px; padding: 0 16px; color: #1f2937; }
  h1 { font-size: 20px; margin: 0 0 12px; word-break: break-all; }
  .nav { margin-bottom: 14px; font-size: 14px; color: #4b5563; }
  .nav a { color: #2563eb; text-decoration: none; }
  .nav a:hover { text-decoration: underline; }
  .toolbar { display: flex; flex-wrap: wrap; gap: 10px; align-items: center; padding: 12px; background: #f9fafb; border: 1px solid #e5e7eb; border-radius: 8px; margin-bottom: 16px; }
  table { width: 100%; border-collapse: collapse; font-size: 14px; }
  th, td { text-align: left; padding: 8px 10px; border-bottom: 1px solid #e5e7eb; }
  th { background: #f3f4f6; font-weight: 600; }
  tr:hover td { background: #f9fafb; }
  a { color: #2563eb; text-decoration: none; }
  a:hover { text-decoration: underline; }
  .mono { font-family: ui-monospace, SFMono-Regular, Menlo, monospace; font-size: 12px; color: #4b5563; }
  button { cursor: pointer; padding: 4px 10px; font-size: 12px; border: 1px solid #d1d5db; border-radius: 4px; background: #fff; }
  button:hover { background: #f3f4f6; }
  .toast { font-size: 12px; color: #059669; margin-left: auto; }
</style>
</head>
<body>
<h1>目录列表: {{.CurrentPath}}</h1>
<div class="nav">
  {{range $i, $b := .Breadcrumbs}}{{if gt $i 0}} / {{end}}<a href="{{$b.Href}}">{{$b.Label}}</a>{{end}}
  {{if .ParentHref}} | <a href="{{.ParentHref}}">返回上级</a>{{end}}
</div>
{{if not .ReadOnly}}
<form class="toolbar" method="post" enctype="multipart/form-data">
  <input type="file" name="file" multiple required>
  <button type="submit">上传文件</button>
  <span id="copy-toast" class="toast"></span>
</form>
{{else}}
<div class="toolbar">
  <span>当前为只读模式</span>
  <span id="copy-toast" class="toast"></span>
</div>
{{end}}
<table>
  <thead>
    <tr>
      <th>名称</th>
      <th>下载</th>
      <th>复制链接</th>
      {{if .ShowMD5}}<th>MD5</th>{{end}}
      <th>大小</th>
      <th>修改时间</th>
    </tr>
  </thead>
  <tbody>
  {{range .Entries}}
    <tr>
      <td><a href="{{.Href}}">{{.DisplayName}}</a></td>
      <td>{{if .IsDir}}-{{else}}<a href="{{.DownloadHref}}">下载</a>{{end}}</td>
      <td>{{if .IsDir}}-{{else}}<button type="button" data-href="{{.DownloadHref}}" onclick="copyDownloadLink(this)">复制链接</button>{{end}}</td>
      {{if $.ShowMD5}}<td class="mono">{{.MD5}}</td>{{end}}
      <td>{{.Size}}</td>
      <td class="mono">{{.ModTime}}</td>
    </tr>
  {{else}}
    <tr><td colspan="{{if .ShowMD5}}6{{else}}5{{end}}">当前目录为空</td></tr>
  {{end}}
  </tbody>
</table>
<script>
function copyDownloadLink(btn) {
  const rel = btn.getAttribute("data-href");
  const full = new URL(rel, window.location.href).toString();
  const toast = document.getElementById("copy-toast");
  const done = () => {
    if (toast) toast.textContent = "已复制: " + full;
  };
  if (navigator.clipboard && navigator.clipboard.writeText) {
    navigator.clipboard.writeText(full).then(done, () => fallbackCopy(full, done));
  } else {
    fallbackCopy(full, done);
  }
}
function fallbackCopy(text, done) {
  const input = document.createElement("input");
  input.value = text;
  document.body.appendChild(input);
  input.select();
  document.execCommand("copy");
  document.body.removeChild(input);
  done();
}
</script>
</body>
</html>
`))

var uploadResultTmpl = template.Must(template.New("upload").Parse(`<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>上传结果</title>
<style>
  body { font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, sans-serif; margin: 24px auto; max-width: 720px; padding: 0 16px; color: #1f2937; }
  a { color: #2563eb; text-decoration: none; }
  a:hover { text-decoration: underline; }
</style>
</head>
<body>
<h2>上传成功</h2>
<ul>
  {{range .Files}}<li>{{.}}</li>{{end}}
</ul>
<p><a href="{{.BackHref}}">返回目录</a></p>
<hr>
<small>上传时间: {{.Time}}</small>
</body>
</html>
`))
