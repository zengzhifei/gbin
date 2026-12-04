package commands_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zengzhifei/gbin/commands"
)

func runSdu(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	c := commands.NewSdu()
	c.SetIn(strings.NewReader(""))
	c.SetOut(&out)
	c.SetErr(&out)
	c.SilenceUsage = true
	c.SilenceErrors = true
	c.SetArgs(args)
	err := c.Execute()
	return out.String(), err
}

func writeSizedFile(t *testing.T, path string, size int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, bytes.Repeat([]byte("a"), size), 0644); err != nil {
		t.Fatal(err)
	}
}

func TestSduDefaultDepthAndApparentSize(t *testing.T) {
	root := t.TempDir()
	writeSizedFile(t, filepath.Join(root, "bigdir", "payload.bin"), 16384)
	writeSizedFile(t, filepath.Join(root, "top.txt"), 8192)
	writeSizedFile(t, filepath.Join(root, "smalldir", "note.txt"), 512)

	t.Chdir(root)

	out, err := runSdu(t, "--apparent")
	if err != nil {
		t.Fatalf("sdu --apparent failed: %v\n%s", err, out)
	}

	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 4 {
		t.Fatalf("expected 4 lines, got %d:\n%s", len(lines), out)
	}

	// 验证按大小倒序排列、目录带尾斜杠、顶层文件精确大小及被包含
	if !strings.HasSuffix(lines[0], "bigdir/") {
		t.Fatalf("unexpected 1st line: %q", lines[0])
	}
	if !strings.HasSuffix(lines[1], "top.txt") || !strings.Contains(lines[1], "8.0K") {
		t.Fatalf("unexpected 2nd line: %q", lines[1])
	}
	if !strings.HasSuffix(lines[2], "smalldir/") {
		t.Fatalf("unexpected 3rd line: %q", lines[2])
	}
	if !strings.Contains(lines[3], "合计:") || !strings.Contains(lines[3], "共 3 项") {
		t.Fatalf("unexpected summary line: %q", lines[3])
	}
}

func TestSduDepthZeroAndTwo(t *testing.T) {
	root := t.TempDir()
	writeSizedFile(t, filepath.Join(root, "alpha", "nested", "deep.bin"), 3072)
	writeSizedFile(t, filepath.Join(root, "beta.bin"), 1024)

	out0, err := runSdu(t, "--apparent", "-d", "0", root)
	if err != nil {
		t.Fatalf("depth 0 failed: %v", err)
	}
	if !strings.Contains(out0, filepath.ToSlash(root)+"/") || strings.Contains(out0, "alpha/") {
		t.Fatalf("unexpected depth 0 output:\n%s", out0)
	}
	if !strings.Contains(out0, "合计:") || !strings.Contains(out0, "共 1 项") {
		t.Fatalf("unexpected summary for depth 0:\n%s", out0)
	}

	t.Chdir(root)
	out2, err := runSdu(t, "--apparent", "-d", "2")
	if err != nil {
		t.Fatalf("depth 2 failed: %v", err)
	}
	for _, want := range []string{"alpha/", "alpha/nested/", "beta.bin"} {
		if !strings.Contains(out2, want) {
			t.Fatalf("depth 2 missing %q:\n%s", want, out2)
		}
	}
	if strings.Contains(out2, "deep.bin") {
		t.Fatalf("depth 2 should not include depth-3 file:\n%s", out2)
	}
}

func TestSduFiltersSortAndMinParse(t *testing.T) {
	root := t.TempDir()
	writeSizedFile(t, filepath.Join(root, "dirA", "a.bin"), 32768)
	writeSizedFile(t, filepath.Join(root, "dirB", "b.bin"), 512)
	writeSizedFile(t, filepath.Join(root, "node_modules", "pkg.bin"), 65536)
	writeSizedFile(t, filepath.Join(root, "loose.log"), 16384)

	t.Chdir(root)

	// --dirs-only + --exclude
	outDirs, err := runSdu(t, "--apparent", "-D", "-e", "node_modules")
	if err != nil {
		t.Fatalf("--dirs-only failed: %v", err)
	}
	if strings.Contains(outDirs, "loose.log") || strings.Contains(outDirs, "node_modules") {
		t.Fatalf("unexpected entry in --dirs-only --exclude:\n%s", outDirs)
	}
	if !strings.Contains(outDirs, "dirA/") || !strings.Contains(outDirs, "dirB/") {
		t.Fatalf("missing expected dirs:\n%s", outDirs)
	}

	// --min + --reverse + --top（dirB 在各文件系统上均小于 8K）
	outMinRev, err := runSdu(t, "--apparent", "-e", "node_modules", "-m", "8K", "-r", "-n", "1")
	if err != nil {
		t.Fatalf("-m -r -n failed: %v", err)
	}
	if !strings.Contains(outMinRev, "loose.log") {
		t.Fatalf("expected smallest >=8K entry loose.log first:\n%s", outMinRev)
	}
	if strings.Contains(outMinRev, "dirA/") || !strings.Contains(outMinRev, "共 2 项，已显示前 1 项") {
		t.Fatalf("unexpected truncation output:\n%s", outMinRev)
	}

	// 验证多种合法 --min 单位格式
	for _, valid := range []string{"0", "512B", "1k", "1.5KB", "1MiB", "0.5G", "1T"} {
		if _, err := runSdu(t, "--apparent", "-m", valid, root); err != nil {
			t.Fatalf("valid --min %q rejected: %v", valid, err)
		}
	}

	// 验证非法 --min
	for _, bad := range []string{"-10M", "10X", "abc", "M", "NaN", "Inf"} {
		if _, err := runSdu(t, "-m", bad, root); err == nil {
			t.Fatalf("invalid --min %q unexpectedly succeeded", bad)
		}
	}
}

func TestSduHardLinksAndSymlinks(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "orig.bin")
	link := filepath.Join(root, "hard.bin")
	writeSizedFile(t, src, 65536)
	if err := os.Link(src, link); err != nil {
		t.Fatalf("os.Link failed: %v", err)
	}

	// 指向父目录的符号链接不能跟随，避免循环遍历
	sub := filepath.Join(root, "sub")
	writeSizedFile(t, filepath.Join(sub, "inside.bin"), 1024)
	sym := filepath.Join(sub, "loop_link")
	if err := os.Symlink(root, sym); err != nil {
		t.Fatalf("os.Symlink failed: %v", err)
	}

	out, err := runSdu(t, "--apparent", "-d", "0", root)
	if err != nil {
		t.Fatalf("sdu with hardlink/symlink failed: %v\n%s", err, out)
	}
	// orig.bin(64K) + hard.bin(去重=0) + inside.bin(1K) + 目录元数据 ≈ 65K~74K
	// 若硬链接重复计算，总量将 >= 128K
	fields := strings.Fields(out)
	if len(fields) == 0 || strings.HasPrefix(fields[0], "12") || strings.HasPrefix(fields[0], "13") {
		t.Fatalf("hardlink was double counted or symlink followed:\n%s", out)
	}
}

func TestSduValidationErrors(t *testing.T) {
	if _, err := runSdu(t, filepath.Join(t.TempDir(), "does-not-exist")); err == nil {
		t.Fatal("expected error for non-existent target")
	}
	if _, err := runSdu(t, "--depth", "-1"); err == nil {
		t.Fatal("expected error for negative --depth")
	}
	if _, err := runSdu(t, "--top", "-2"); err == nil {
		t.Fatal("expected error for negative --top")
	}
	if _, err := runSdu(t, "--exclude", "[invalid"); err == nil {
		t.Fatal("expected error for invalid --exclude pattern")
	}
}
