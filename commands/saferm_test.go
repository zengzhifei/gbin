package commands_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zengzhifei/gbin/commands"
)

func runSaferm(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	c := commands.NewSaferm()
	c.SetIn(strings.NewReader(""))
	c.SetOut(&out)
	c.SetErr(&out)
	c.SilenceUsage = true
	c.SilenceErrors = true
	c.SetArgs(args)
	err := c.Execute()
	return out.String(), err
}

func trashIDs(t *testing.T) map[string]string {
	t.Helper()
	output, err := runSaferm(t, "list")
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]string{}
	for _, line := range strings.Split(strings.TrimSuffix(output, "\n"), "\n") {
		if line == "" {
			continue
		}
		fields := strings.SplitN(line, "\t", 3)
		if len(fields) != 3 {
			t.Fatalf("invalid list output: %q", line)
		}
		ids[fields[2]] = fields[0]
	}
	return ids
}

func TestTrashRoundTripAndPreview(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	original := filepath.Join(home, "file with spaces")
	if err := os.WriteFile(original, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (string, error) {
		return runSaferm(t, args...)
	}
	if _, err := run(original); err != nil {
		t.Fatal(err)
	}
	id := trashIDs(t)[original]
	if id == "" {
		t.Fatal("missing trash ID")
	}
	trashDir := filepath.Join(home, ".gbin", "state", "trash")
	if _, err := run("clean", "--ago", "0"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(trashDir, id, "data")); err != nil {
		t.Fatal("preview deleted file:", err)
	}
	if err := os.WriteFile(original, []byte("collision"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := run("restore", id); err == nil {
		t.Fatal("overwrote existing file")
	}
	if err := os.Remove(original); err != nil {
		t.Fatal(err)
	}
	if _, err := run("restore", id); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(original)
	if err != nil || string(data) != "keep" {
		t.Fatalf("restored %q %v", data, err)
	}
	if _, err = run(home); err == nil {
		t.Fatal("allowed installation ancestor")
	}
	if _, err = run(trashDir + ".lock"); err == nil {
		t.Fatal("allowed moving the active lock")
	}
}

func TestSafermFlagsRawAndListOrder(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	run := func(args ...string) (string, error) {
		return runSaferm(t, args...)
	}

	// -rf 兼容目录回收，且 -f 静默跳过不存在文件
	dir := filepath.Join(home, "folder")
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub", "a.txt"), []byte("1"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := run("-rf", dir, filepath.Join(home, "missing.txt")); err != nil {
		t.Fatalf("-rf failed: %v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("directory still exists: %v", err)
	}

	// 不带 -f 时，缺失文件必须报错
	if _, err := run(filepath.Join(home, "still-missing.txt")); err == nil {
		t.Fatal("missing file without -f accepted")
	}

	// --raw 直接永久删除，不进入回收站
	rawTarget := filepath.Join(home, "raw.txt")
	if err := os.WriteFile(rawTarget, []byte("bye"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := run("--raw", rawTarget); err != nil {
		t.Fatalf("--raw failed: %v", err)
	}
	if _, err := os.Stat(rawTarget); !os.IsNotExist(err) {
		t.Fatalf("--raw target remains: %v", err)
	}
	ids := trashIDs(t)
	if ids[rawTarget] != "" {
		t.Fatalf("--raw target entered trash: %v", ids)
	}

	// list 按删除时间倒序输出
	second := filepath.Join(home, "second.txt")
	if err := os.WriteFile(second, []byte("2"), 0600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	if _, err := run(second); err != nil {
		t.Fatal(err)
	}
	listOut, err := run("list")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(listOut), "\n")
	if len(lines) != 2 || !strings.HasSuffix(lines[0], "\t"+second) || !strings.HasSuffix(lines[1], "\t"+dir) {
		t.Fatalf("unexpected list order:\n%s", listOut)
	}
}

func TestSafermClean(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	old, recent := filepath.Join(home, "old.txt"), filepath.Join(home, "recent.txt")
	for _, path := range []string{old, recent} {
		if err := os.WriteFile(path, []byte("keep"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	run := func(args ...string) (string, error) {
		return runSaferm(t, args...)
	}
	if _, err := run(old, recent); err != nil {
		t.Fatal(err)
	}
	ids := trashIDs(t)
	if ids[old] == "" || ids[recent] == "" {
		t.Fatalf("missing trash records: %v", ids)
	}
	trashDir := filepath.Join(home, ".gbin", "state", "trash")
	recordPath := filepath.Join(trashDir, ids[old], "record.json")
	data, err := os.ReadFile(recordPath)
	if err != nil {
		t.Fatal(err)
	}
	var record map[string]json.RawMessage
	if err = json.Unmarshal(data, &record); err != nil {
		t.Fatal(err)
	}
	record["deleted"], err = json.Marshal(time.Now().AddDate(0, 0, -30))
	if err != nil {
		t.Fatal(err)
	}
	data, err = json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(recordPath, data, 0600); err != nil {
		t.Fatal(err)
	}
	preview, err := run("clean")
	if err != nil || !strings.Contains(preview, old) || strings.Contains(preview, recent) {
		t.Fatalf("preview %q %v", preview, err)
	}
	for _, path := range []string{old, recent} {
		if _, err = os.Stat(filepath.Join(trashDir, ids[path], "data")); err != nil {
			t.Fatalf("preview deleted %s: %v", path, err)
		}
	}
	if _, err = run("clean", "--apply"); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(filepath.Join(trashDir, ids[old])); !os.IsNotExist(err) {
		t.Fatalf("old item remains: %v", err)
	}
	if _, err = os.Stat(filepath.Join(trashDir, ids[recent], "data")); err != nil {
		t.Fatalf("recent item removed: %v", err)
	}
	for _, args := range [][]string{{"clean", "--ago", "-1", "--apply"}, {"clean", "--ago", "365001", "--apply"}, {"clean", "unexpected", "--apply"}} {
		if _, err = run(args...); err == nil {
			t.Fatalf("invalid cleanup accepted: %v", args)
		}
	}
	if _, err = run("clean", "--ago", "0", "--apply"); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(filepath.Join(trashDir, ids[recent])); !os.IsNotExist(err) {
		t.Fatalf("explicit zero-day cleanup failed: %v", err)
	}
}
