package installer

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

func testCommands() (*cobra.Command, []*cobra.Command) {
	root := &cobra.Command{
		Use: "gbin",
	}
	root.CompletionOptions.DisableDefaultCmd = true
	saferm := &cobra.Command{
		Use: "saferm",
		Run: func(*cobra.Command, []string) {},
	}
	scd := &cobra.Command{
		Use:         "scd [directory]",
		Annotations: map[string]string{"shell-action": "cd"},
		Run:         func(*cobra.Command, []string) {},
	}
	root.AddCommand(saferm, scd)
	return root, []*cobra.Command{saferm, scd}
}

func TestInstallDryRunIdempotencyConflictAndUninstall(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, ".gbin")
	profile := filepath.Join(base, "profile")
	opts := Options{Home: home, Shell: "bash", Profile: profile, DryRun: true}
	aliases := []ResolvedAlias{{Name: "s", Args: []string{"scd"}, Internal: true}, {Name: "gt", Args: []string{"git", "status"}}}
	run := func() error {
		root, business := testCommands()
		return Install(opts, root, business, aliases, io.Discard)
	}
	if err := run(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Fatal("dry run modified filesystem")
	}
	opts.DryRun = false
	if err := os.WriteFile(profile, []byte("# original\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := run(); err != nil {
		t.Fatal(err)
	}
	if err := run(); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(profile)
	if strings.Count(string(data), "# >>> gbin >>>") != 1 {
		t.Fatal("profile block duplicated")
	}
	cfg := filepath.Join(base, ".gbin_config.yml")
	if err := os.WriteFile(cfg, []byte("scd: {}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := run(); err != nil {
		t.Fatal(err)
	}
	// 原生 Shell 别名不创建 bin/<alias>-go 软链
	if _, err := os.Lstat(filepath.Join(home, "bin", "s-go")); !os.IsNotExist(err) {
		t.Fatal("unexpected alias symlink created")
	}
	if runtime.GOOS != "windows" {
		link := filepath.Join(home, "bin", "saferm-go")
		if target, err := os.Readlink(link); err != nil || target != "gbin" {
			t.Fatalf("symlink: %q %v", target, err)
		}
		if err := os.Remove(link); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(link, []byte("foreign"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := run(); err == nil {
			t.Fatal("foreign file overwritten")
		}
		if err := os.Remove(link); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("gbin", link); err != nil {
			t.Fatal(err)
		}
	}
	if err := Uninstall(home, false, io.Discard); err != nil {
		t.Fatal(err)
	}
	data, _ = os.ReadFile(profile)
	if string(data) != "# original\n" {
		t.Fatalf("profile not restored: %q", data)
	}
	data, _ = os.ReadFile(cfg)
	if string(data) != "scd: {}\n" {
		t.Fatal("user config lost")
	}
}

func TestModifiedShellBlockProtected(t *testing.T) {
	block := profileBlock("/tmp/gbin", "bash")
	modified := strings.Replace(block, "init.bash", "custom.bash", 1)
	if _, err := updateBlock(modified, block, ""); err == nil {
		t.Fatal("modified profile block removed")
	}
	psBlock := profileBlock("/tmp/gbin", "powershell")
	if !strings.Contains(psBlock, "init.ps1") {
		t.Fatalf("powershell profile block must reference init.ps1: %q", psBlock)
	}
}

func TestSymlinkedProfileRemainsSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows symlinks require privileges")
	}
	base := t.TempDir()
	actual := filepath.Join(base, "dotfiles", "zshrc")
	if err := os.MkdirAll(filepath.Dir(actual), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(actual, []byte("# dotfiles\n"), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, ".zshrc")
	if err := os.Symlink(actual, link); err != nil {
		t.Fatal(err)
	}
	opts := Options{Home: filepath.Join(base, ".gbin"), Shell: "zsh", Profile: link}
	root, business := testCommands()
	if err := Install(opts, root, business, nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	if target, err := os.Readlink(link); err != nil || target != actual {
		t.Fatalf("profile symlink changed: %s %v", target, err)
	}
	if err := Uninstall(opts.Home, false, io.Discard); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(actual)
	if err != nil || string(data) != "# dotfiles\n" {
		t.Fatalf("dotfile not restored: %q %v", data, err)
	}
}

func TestReinstallRemovesRetiredEntries(t *testing.T) {
	base := t.TempDir()
	opts := Options{Home: filepath.Join(base, ".gbin"), Shell: "bash", Profile: filepath.Join(base, "profile")}
	root, business := testCommands()
	if err := Install(opts, root, business, nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(base, ".gbin_config.yml")
	contents := "scd:\n  history_file: /custom/history.json\n"
	if err := os.WriteFile(configPath, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
	root = &cobra.Command{
		Use: "gbin",
	}
	root.CompletionOptions.DisableDefaultCmd = true
	root.AddCommand(business[1])
	if err := Install(opts, root, business[1:], nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	for _, relative := range []string{"bin/saferm-go", "shell/completion-saferm-go.bash"} {
		if _, err := os.Lstat(filepath.Join(opts.Home, filepath.FromSlash(relative))); !os.IsNotExist(err) {
			t.Fatalf("retired entry remains: %s %v", relative, err)
		}
	}
	data, err := os.ReadFile(configPath)
	if err != nil || string(data) != contents {
		t.Fatalf("user config changed: %q %v", data, err)
	}
}

func TestInstallCompletionOutput(t *testing.T) {
	home := filepath.Join("/tmp", "gbin-home")
	spaceHome := filepath.Join("/tmp", "my gbin")
	wantZsh := "source " + filepath.Join(home, "shell", "init.zsh")
	wantBash := "source " + filepath.Join(home, "shell", "init.bash")
	wantFish := "source " + filepath.Join(home, "shell", "init.fish")
	if runtime.GOOS == "windows" {
		wantZsh = "source " + quoteSH(filepath.Join(home, "shell", "init.zsh"))
		wantBash = "source " + quoteSH(filepath.Join(home, "shell", "init.bash"))
		wantFish = "source " + quoteFish(filepath.Join(home, "shell", "init.fish"))
	}
	cases := []struct {
		name  string
		home  string
		shell string
		want  string
	}{
		{"zsh", home, "zsh", wantZsh},
		{"bash", home, "bash", wantBash},
		{"fish", home, "fish", wantFish},
		{"powershell", home, "powershell", ". " + quotePS(filepath.Join(home, "shell", "init.ps1"))},
		{"none", home, "none", ""},
		{"zsh with space", spaceHome, "zsh", "source " + quoteSH(filepath.Join(spaceHome, "shell", "init.zsh"))},
		{"fish with space", spaceHome, "fish", "source " + quoteFish(filepath.Join(spaceHome, "shell", "init.fish"))},
	}
	for _, tc := range cases {
		if got := sourceCommand(tc.home, tc.shell); got != tc.want {
			t.Fatalf("%s: sourceCommand(%q, %q) = %q, want %q", tc.name, tc.home, tc.shell, got, tc.want)
		}
	}

	base := t.TempDir()
	installHome := filepath.Join(base, ".gbin")
	profile := filepath.Join(base, ".zshrc")
	root, business := testCommands()

	var dryBuf bytes.Buffer
	if err := Install(Options{Home: installHome, Shell: "zsh", Profile: profile, DryRun: true}, root, business, nil, &dryBuf); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(dryBuf.String(), "安装完成") || strings.Contains(dryBuf.String(), "source ") {
		t.Fatalf("dry-run should not print install completion message: %q", dryBuf.String())
	}

	var zshBuf bytes.Buffer
	if err := Install(Options{Home: installHome, Shell: "zsh", Profile: profile}, root, business, nil, &zshBuf); err != nil {
		t.Fatal(err)
	}
	zshOut := zshBuf.String()
	wantCmd := sourceCommand(installHome, "zsh")
	if !strings.Contains(zshOut, "安装完成") || !strings.Contains(zshOut, "新开终端") || !strings.Contains(zshOut, wantCmd) {
		t.Fatalf("unexpected zsh install output: %q", zshOut)
	}
	if strings.Contains(zshOut, "\033[") {
		t.Fatalf("non-TTY output should not contain ANSI escapes: %q", zshOut)
	}

	var noneBuf bytes.Buffer
	noneHome := filepath.Join(base, "newuser", ".gbin")
	if err := Install(Options{Home: noneHome, Shell: "none"}, root, business, nil, &noneBuf); err != nil {
		t.Fatal(err)
	}
	noneOut := noneBuf.String()
	if !strings.Contains(noneOut, "未启用 Shell 集成") || strings.Contains(noneOut, "source ") {
		t.Fatalf("unexpected shell=none install output: %q", noneOut)
	}
	if _, err := os.Stat(filepath.Join(base, "newuser", ".gbin_config.yml")); err != nil {
		t.Fatalf("expected user config file in new parent dir: %v", err)
	}
}
