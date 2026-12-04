package installer

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestReleaseBaseURL(t *testing.T) {
	t.Setenv("GBIN_REPO", "")
	t.Setenv("GBIN_RELEASE_BASE_URL", "")

	if got := releaseBaseURL(UpdateOptions{}); got != "https://github.com/zengzhifei/gbin/releases/latest/download" {
		t.Fatalf("default latest = %q", got)
	}
	if got := releaseBaseURL(UpdateOptions{TargetVersion: "latest"}); got != "https://github.com/zengzhifei/gbin/releases/latest/download" {
		t.Fatalf("explicit latest = %q", got)
	}
	if got := releaseBaseURL(UpdateOptions{TargetVersion: "v1.2.3"}); got != "https://github.com/zengzhifei/gbin/releases/download/v1.2.3" {
		t.Fatalf("specific version = %q", got)
	}

	t.Setenv("GBIN_REPO", "other/fork")
	if got := releaseBaseURL(UpdateOptions{TargetVersion: "v2.0.0"}); got != "https://github.com/other/fork/releases/download/v2.0.0" {
		t.Fatalf("GBIN_REPO override = %q", got)
	}

	t.Setenv("GBIN_RELEASE_BASE_URL", "https://mirror.example.com/gbin/")
	if got := releaseBaseURL(UpdateOptions{TargetVersion: "v2.0.0"}); got != "https://mirror.example.com/gbin" {
		t.Fatalf("GBIN_RELEASE_BASE_URL override = %q", got)
	}
}

func TestParseChecksumManifest(t *testing.T) {
	sumDarwin := strings.Repeat("a", 64)
	sumLinux := strings.Repeat("b", 64)
	data := []byte(fmt.Sprintf(`
# comment
%s  gbin-v1.2.3-darwin-arm64.tar.gz
%s *gbin-v1.2.3-linux-amd64.tar.gz
`, sumDarwin, sumLinux))

	archive, ver, gotSum, err := parseChecksumManifest(data, "darwin", "arm64")
	if err != nil {
		t.Fatalf("darwin/arm64 failed: %v", err)
	}
	if archive != "gbin-v1.2.3-darwin-arm64.tar.gz" || ver != "v1.2.3" || gotSum != sumDarwin {
		t.Fatalf("got (%q, %q, %q)", archive, ver, gotSum)
	}

	archive, ver, gotSum, err = parseChecksumManifest(data, "linux", "amd64")
	if err != nil {
		t.Fatalf("linux/amd64 failed: %v", err)
	}
	if archive != "gbin-v1.2.3-linux-amd64.tar.gz" || ver != "v1.2.3" || gotSum != sumLinux {
		t.Fatalf("got (%q, %q, %q)", archive, ver, gotSum)
	}

	if _, _, _, err := parseChecksumManifest(data, "linux", "arm64"); err == nil {
		t.Fatal("expected missing platform error")
	}

	dup := append([]byte{}, data...)
	dup = append(dup, []byte(sumDarwin+"  gbin-v1.2.4-darwin-arm64.tar.gz\n")...)
	if _, _, _, err := parseChecksumManifest(dup, "darwin", "arm64"); err == nil {
		t.Fatal("expected duplicate platform error")
	}

	badHex := []byte("zzzz  gbin-v1.2.3-darwin-arm64.tar.gz\n")
	if _, _, _, err := parseChecksumManifest(badHex, "darwin", "arm64"); err == nil {
		t.Fatal("expected invalid checksum error")
	}

	traversal := []byte(sumDarwin + "  gbin-../v1.2.3-darwin-arm64.tar.gz\n")
	if _, _, _, err := parseChecksumManifest(traversal, "darwin", "arm64"); err == nil {
		t.Fatal("expected unsafe archive name error")
	}
}

func buildTestReleaseArchive(t *testing.T, rootDir, scriptBody string) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)

	addFile := func(name, content string, mode int64) {
		hdr := &tar.Header{
			Name: rootDir + "/" + name,
			Mode: mode,
			Size: int64(len(content)),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	addFile("README.md", "# gbin\n", 0o644)
	addFile("gbin", scriptBody, 0o755)

	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}

	raw := buf.Bytes()
	sum := sha256.Sum256(raw)
	return raw, hex.EncodeToString(sum[:])
}

func TestUpdateFlow(t *testing.T) {
	const (
		targetVer   = "v1.2.3"
		testGOOS    = "darwin"
		testGOARCH  = "arm64"
		archiveName = "gbin-v1.2.3-darwin-arm64.tar.gz"
	)

	markerPath := filepath.Join(t.TempDir(), "invoked.txt")
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s|%%s\\n' \"$GBIN_HOME\" \"$*\" > %q\necho 'install ok'\n", markerPath)
	archiveBytes, realSHA := buildTestReleaseArchive(t, "gbin-v1.2.3-darwin-arm64", script)

	var archiveDownloads atomic.Int32
	serveChecksum := realSHA
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/checksums.txt":
			fmt.Fprintf(w, "%s  %s\n", serveChecksum, archiveName)
		case "/" + archiveName:
			archiveDownloads.Add(1)
			_, _ = w.Write(archiveBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ctx := context.Background()

	t.Run("check only with newer version", func(t *testing.T) {
		archiveDownloads.Store(0)
		var out bytes.Buffer
		err := Update(ctx, UpdateOptions{
			CurrentVersion: "v1.0.0",
			CheckOnly:      true,
			BaseURL:        srv.URL,
			GOOS:           testGOOS,
			GOARCH:         testGOARCH,
			Client:         srv.Client(),
		}, &out)
		if err != nil {
			t.Fatal(err)
		}
		if archiveDownloads.Load() != 0 {
			t.Fatalf("check should not download archive, got %d", archiveDownloads.Load())
		}
		if !strings.Contains(out.String(), "当前版本: v1.0.0，可用版本: v1.2.3") {
			t.Fatalf("unexpected output: %q", out.String())
		}
	})

	t.Run("check only when already up to date", func(t *testing.T) {
		archiveDownloads.Store(0)
		var out bytes.Buffer
		err := Update(ctx, UpdateOptions{
			CurrentVersion: targetVer,
			CheckOnly:      true,
			BaseURL:        srv.URL,
			GOOS:           testGOOS,
			GOARCH:         testGOARCH,
			Client:         srv.Client(),
		}, &out)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), "当前已是最新版本 v1.2.3") {
			t.Fatalf("unexpected output: %q", out.String())
		}
	})

	t.Run("skip download when already up to date", func(t *testing.T) {
		archiveDownloads.Store(0)
		var out bytes.Buffer
		err := Update(ctx, UpdateOptions{
			CurrentVersion: targetVer,
			BaseURL:        srv.URL,
			GOOS:           testGOOS,
			GOARCH:         testGOARCH,
			Client:         srv.Client(),
		}, &out)
		if err != nil {
			t.Fatal(err)
		}
		if archiveDownloads.Load() != 0 {
			t.Fatalf("expected 0 archive downloads, got %d", archiveDownloads.Load())
		}
		if !strings.Contains(out.String(), "当前已是最新版本 v1.2.3") {
			t.Fatalf("unexpected output: %q", out.String())
		}
	})

	t.Run("sha256 mismatch aborts before execution", func(t *testing.T) {
		_ = os.Remove(markerPath)
		serveChecksum = strings.Repeat("0", 64)
		defer func() { serveChecksum = realSHA }()

		var out bytes.Buffer
		err := Update(ctx, UpdateOptions{
			CurrentVersion: "v1.0.0",
			BaseURL:        srv.URL,
			GOOS:           testGOOS,
			GOARCH:         testGOARCH,
			Client:         srv.Client(),
		}, &out)
		if err == nil || !strings.Contains(err.Error(), "sha256 mismatch") {
			t.Fatalf("expected sha256 mismatch error, got %v", err)
		}
		if _, statErr := os.Stat(markerPath); !os.IsNotExist(statErr) {
			t.Fatalf("binary should not execute on checksum failure")
		}
	})

	t.Run("successful update preserves shell and profile from manifest", func(t *testing.T) {
		_ = os.Remove(markerPath)
		archiveDownloads.Store(0)

		home := filepath.Join(t.TempDir(), ".gbin")
		if err := os.MkdirAll(home, 0o755); err != nil {
			t.Fatal(err)
		}
		rawManifest, err := json.Marshal(manifest{
			Shell:   "zsh",
			Profile: "/custom/.zshrc",
			Files:   map[string]managedFile{},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, "install.json"), rawManifest, 0o644); err != nil {
			t.Fatal(err)
		}

		var out bytes.Buffer
		err = Update(ctx, UpdateOptions{
			Home:           home,
			CurrentVersion: "v1.0.0",
			BaseURL:        srv.URL,
			GOOS:           testGOOS,
			GOARCH:         testGOARCH,
			Client:         srv.Client(),
		}, &out)
		if err != nil {
			t.Fatal(err)
		}
		if archiveDownloads.Load() != 1 {
			t.Fatalf("expected 1 archive download, got %d", archiveDownloads.Load())
		}
		gotMarker, err := os.ReadFile(markerPath)
		if err != nil {
			t.Fatal(err)
		}
		wantMarker := fmt.Sprintf("%s|install --shell zsh --profile /custom/.zshrc\n", home)
		if string(gotMarker) != wantMarker {
			t.Fatalf("invoked = %q, want %q", string(gotMarker), wantMarker)
		}
		if !strings.Contains(out.String(), "install ok") || !strings.Contains(out.String(), "已更新到 v1.2.3") {
			t.Fatalf("unexpected output: %q", out.String())
		}
	})

	t.Run("force reinstalls same version", func(t *testing.T) {
		_ = os.Remove(markerPath)
		archiveDownloads.Store(0)

		home := filepath.Join(t.TempDir(), ".gbin")
		var out bytes.Buffer
		err := Update(ctx, UpdateOptions{
			Home:           home,
			CurrentVersion: targetVer,
			Force:          true,
			BaseURL:        srv.URL,
			GOOS:           testGOOS,
			GOARCH:         testGOARCH,
			Client:         srv.Client(),
		}, &out)
		if err != nil {
			t.Fatal(err)
		}
		if archiveDownloads.Load() != 1 {
			t.Fatalf("expected 1 archive download with Force, got %d", archiveDownloads.Load())
		}
		gotMarker, err := os.ReadFile(markerPath)
		if err != nil {
			t.Fatal(err)
		}
		if string(gotMarker) != fmt.Sprintf("%s|install\n", home) {
			t.Fatalf("invoked = %q", string(gotMarker))
		}
	})
}
