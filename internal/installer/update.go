package installer

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	defaultRepo      = "zengzhifei/gbin"
	maxChecksumBytes = 1 << 20   // 1 MiB
	maxBinaryBytes   = 256 << 20 // 256 MiB
)

// UpdateOptions 描述自更新行为配置。
type UpdateOptions struct {
	Home           string
	CurrentVersion string
	TargetVersion  string       // 为空或 "latest" 时更新到最新 Release；否则指定 tag（如 "v1.0.0"）
	CheckOnly      bool         // 仅检查版本，不下载与安装
	Force          bool         // 版本相同时仍强制重新安装
	Repo           string       // 默认读取环境变量 GBIN_REPO，否则为 zengzhifei/gbin
	BaseURL        string       // 默认读取环境变量 GBIN_RELEASE_BASE_URL，否则使用 GitHub Release 下载地址
	GOOS           string       // 默认 runtime.GOOS
	GOARCH         string       // 默认 runtime.GOARCH
	Client         *http.Client // 默认 60 秒超时 HTTP 客户端
}

// Update 从 Release 源检查版本、校验 SHA-256、解压新二进制并调用其 install 保留原有集成配置。
func Update(ctx context.Context, opts UpdateOptions, out io.Writer) error {
	if out == nil {
		out = io.Discard
	}
	goos := opts.GOOS
	if goos == "" {
		goos = runtime.GOOS
	}
	goarch := opts.GOARCH
	if goarch == "" {
		goarch = runtime.GOARCH
	}
	client := opts.Client
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}

	baseURL := releaseBaseURL(opts)
	checksumData, err := downloadBytes(ctx, client, baseURL+"/checksums.txt", maxChecksumBytes)
	if err != nil {
		return fmt.Errorf("fetch checksums.txt: %w", err)
	}
	archive, targetVer, expectedSHA, err := parseChecksumManifest(checksumData, goos, goarch)
	if err != nil {
		return err
	}

	current := strings.TrimSpace(opts.CurrentVersion)
	if opts.CheckOnly {
		if current != "" && current == targetVer {
			fmt.Fprintf(out, "当前已是最新版本 %s\n", targetVer)
		} else {
			fmt.Fprintf(out, "当前版本: %s，可用版本: %s\n", currentOrDev(current), targetVer)
		}
		return nil
	}
	if !opts.Force && current != "" && current == targetVer {
		fmt.Fprintf(out, "当前已是最新版本 %s（如需重装请加 --force）\n", targetVer)
		return nil
	}

	fmt.Fprintf(out, "正在下载 %s ...\n", archive)
	tmp, err := os.MkdirTemp("", "gbin-update-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)

	archivePath := filepath.Join(tmp, archive)
	if err := downloadAndVerify(ctx, client, baseURL+"/"+archive, archivePath, expectedSHA); err != nil {
		return err
	}

	binPath := filepath.Join(tmp, "gbin")
	if err := extractBinary(archivePath, binPath); err != nil {
		return err
	}

	var installArgs = []string{"install"}
	if opts.Home != "" {
		m, err := loadManifest(opts.Home)
		if err != nil {
			return err
		}
		if m.Shell != "" {
			installArgs = append(installArgs, "--shell", m.Shell)
		}
		if m.Profile != "" {
			installArgs = append(installArgs, "--profile", m.Profile)
		}
	}

	cmd := exec.CommandContext(ctx, binPath, installArgs...)
	cmd.Stdout = out
	cmd.Stderr = out
	if opts.Home != "" {
		cmd.Env = withEnv(os.Environ(), "GBIN_HOME", opts.Home)
	}
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("run new gbin install: %w", err)
	}
	fmt.Fprintf(out, "已更新到 %s\n", targetVer)
	return nil
}

func currentOrDev(v string) string {
	if v == "" {
		return "dev"
	}
	return v
}

func releaseBaseURL(opts UpdateOptions) string {
	base := strings.TrimSpace(opts.BaseURL)
	if base == "" {
		base = strings.TrimSpace(os.Getenv("GBIN_RELEASE_BASE_URL"))
	}
	if base != "" {
		return strings.TrimRight(base, "/")
	}

	repo := strings.TrimSpace(opts.Repo)
	if repo == "" {
		repo = strings.TrimSpace(os.Getenv("GBIN_REPO"))
	}
	if repo == "" {
		repo = defaultRepo
	}

	target := strings.TrimSpace(opts.TargetVersion)
	if target == "" || target == "latest" {
		return fmt.Sprintf("https://github.com/%s/releases/latest/download", repo)
	}
	return fmt.Sprintf("https://github.com/%s/releases/download/%s", repo, target)
}

func parseChecksumManifest(data []byte, goos, goarch string) (archive, version, checksum string, err error) {
	suffix := fmt.Sprintf("-%s-%s.tar.gz", goos, goarch)
	scanner := bufio.NewScanner(bytes.NewReader(data))
	matches := 0

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		sum := strings.ToLower(fields[0])
		name := strings.TrimPrefix(fields[1], "*")

		if !strings.HasPrefix(name, "gbin-") || !strings.HasSuffix(name, suffix) {
			continue
		}
		if strings.ContainsAny(name, `/\`) || strings.Contains(name, "..") {
			return "", "", "", fmt.Errorf("unsafe archive name in checksums.txt: %q", name)
		}
		ver := strings.TrimSuffix(strings.TrimPrefix(name, "gbin-"), suffix)
		if ver == "" {
			return "", "", "", fmt.Errorf("missing version in archive name %q", name)
		}
		decoded, decErr := hex.DecodeString(sum)
		if decErr != nil || len(decoded) != sha256.Size {
			return "", "", "", fmt.Errorf("invalid sha256 checksum for %q: %q", name, fields[0])
		}
		archive, version, checksum = name, ver, sum
		matches++
	}
	if err := scanner.Err(); err != nil {
		return "", "", "", err
	}
	if matches == 0 {
		return "", "", "", fmt.Errorf("no release archive found for %s/%s in checksums.txt", goos, goarch)
	}
	if matches > 1 {
		return "", "", "", fmt.Errorf("multiple release archives found for %s/%s in checksums.txt", goos, goarch)
	}
	return archive, version, checksum, nil
}

func downloadBytes(ctx context.Context, client *http.Client, url string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "gbin-updater")

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s returned HTTP %d", url, resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("response from %s exceeds %d bytes", url, limit)
	}
	return data, nil
}

func downloadAndVerify(ctx context.Context, client *http.Client, url, dest, expectedSHA string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "gbin-updater")

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s returned HTTP %d", url, resp.StatusCode)
	}

	f, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	h := sha256.New()
	_, copyErr := io.Copy(io.MultiWriter(f, h), resp.Body)
	closeErr := f.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}

	got := hex.EncodeToString(h.Sum(nil))
	if got != expectedSHA {
		return fmt.Errorf("sha256 mismatch for %s: got %s want %s", filepath.Base(dest), got, expectedSHA)
	}
	return nil
}

func extractBinary(archivePath, destPath string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer f.Close()

	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("open gzip: %w", err)
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read tar: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		clean := strings.TrimPrefix(path.Clean(hdr.Name), "./")
		parts := strings.Split(clean, "/")
		if len(parts) > 2 || parts[len(parts)-1] != "gbin" {
			continue
		}
		if hdr.Size > maxBinaryBytes {
			return fmt.Errorf("extracted binary exceeds %d bytes", maxBinaryBytes)
		}

		out, err := os.OpenFile(destPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
		if err != nil {
			return err
		}
		n, copyErr := io.Copy(out, io.LimitReader(tr, maxBinaryBytes+1))
		closeErr := out.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeErr != nil {
			return closeErr
		}
		if n > maxBinaryBytes {
			return fmt.Errorf("extracted binary exceeds %d bytes", maxBinaryBytes)
		}
		return nil
	}
	return fmt.Errorf("gbin binary not found in archive %s", filepath.Base(archivePath))
}

func withEnv(env []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	for _, entry := range env {
		if !strings.HasPrefix(entry, prefix) {
			out = append(out, entry)
		}
	}
	return append(out, prefix+value)
}
