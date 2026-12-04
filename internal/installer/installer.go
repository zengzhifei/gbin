// Package installer 管理二进制、软链、补全和 Shell 适配文件；用户配置只在首次安装创建，不覆盖。
package installer

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"github.com/zengzhifei/gbin/internal/config"
	"github.com/zengzhifei/gbin/internal/fsutil"
)

// CommandSuffix 是评估重构命令期间使用的临时统一后缀。
// 临时统一后缀集中在此处，便于测试阶段与已有同名工具并存；后续移除不需要修改每个命令。
const CommandSuffix = "-go"

// Options 表示安装配置。Home 指向 ~/.gbin，Profile 指 Shell 启动文件，DryRun 只显示计划。
type Options struct {
	Home, Shell, Profile string
	DryRun               bool
}

type managedFile struct {
	Hash string `json:"sha256,omitempty"`
	Link string `json:"link,omitempty"`
}

type profileRecord struct {
	Path    string `json:"path"`
	Block   string `json:"block"`
	Created bool   `json:"created,omitempty"`
}

type manifest struct {
	Shell    string                 `json:"shell,omitempty"`
	Profile  string                 `json:"profile,omitempty"`
	Files    map[string]managedFile `json:"files"`
	Profiles []profileRecord        `json:"profiles,omitempty"`
}

func executableName(windows bool) string {
	if windows {
		return "gbin.exe"
	}
	return "gbin"
}
func hash(data []byte) string { sum := sha256.Sum256(data); return hex.EncodeToString(sum[:]) }

func loadManifest(home string) (manifest, error) {
	m := manifest{Files: map[string]managedFile{}}
	data, err := os.ReadFile(filepath.Join(home, "install.json"))
	if os.IsNotExist(err) {
		return m, nil
	}
	if err != nil {
		return m, err
	}
	if err := json.Unmarshal(data, &m); err != nil {
		return m, err
	}
	if m.Files == nil {
		m.Files = map[string]managedFile{}
	}
	for name := range m.Files {
		if !filepath.IsLocal(name) || name == "install.json" || strings.HasPrefix(filepath.ToSlash(name), "config/") || strings.HasPrefix(filepath.ToSlash(name), "state/") {
			return m, fmt.Errorf("invalid managed path %q", name)
		}
	}
	return m, nil
}

func matches(path string, record managedFile) bool {
	info, err := os.Lstat(path)
	if err != nil {
		return false
	}
	if record.Link != "" {
		target, err := os.Readlink(path)
		return err == nil && target == record.Link
	}
	if !info.Mode().IsRegular() {
		return false
	}
	data, err := os.ReadFile(path)
	return err == nil && hash(data) == record.Hash
}

func shellAndProfile(opts Options) (string, string, error) {
	shell := opts.Shell
	if shell == "auto" || shell == "" {
		if runtime.GOOS == "windows" {
			shell = "powershell"
		} else {
			shell = filepath.Base(os.Getenv("SHELL"))
			if shell == "." || shell == "" {
				shell = "bash"
			}
		}
	}
	if shell == "none" {
		return shell, "", nil
	}
	if shell != "bash" && shell != "zsh" && shell != "fish" && shell != "powershell" {
		return "", "", fmt.Errorf("unsupported shell %q; choose bash, zsh, fish, powershell or none", shell)
	}
	if opts.Profile != "" {
		profile, err := filepath.Abs(opts.Profile)
		if err != nil {
			return "", "", err
		}
		profile, err = resolveProfile(profile)
		return shell, profile, err
	}
	home := filepath.Dir(opts.Home)
	var profile string
	switch shell {
	case "bash":
		profile = filepath.Join(home, ".bashrc")
		if runtime.GOOS == "darwin" {
			profile = filepath.Join(home, ".bash_profile")
		}
	case "zsh":
		dir := os.Getenv("ZDOTDIR")
		if dir == "" {
			dir = home
		}
		profile = filepath.Join(dir, ".zshrc")
	case "fish":
		dir := os.Getenv("XDG_CONFIG_HOME")
		if dir == "" {
			dir = filepath.Join(home, ".config")
		}
		profile = filepath.Join(dir, "fish", "config.fish")
	case "powershell":
		if runtime.GOOS == "windows" {
			profile = filepath.Join(home, "Documents", "PowerShell", "Microsoft.PowerShell_profile.ps1")
		} else {
			profile = filepath.Join(home, ".config", "powershell", "Microsoft.PowerShell_profile.ps1")
		}
	}
	profile, err := resolveProfile(profile)
	return shell, profile, err
}

func resolveProfile(path string) (string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if os.IsNotExist(err) {
		return path, nil
	}
	return resolved, err
}

// BuiltinNames 返回业务命令集合，用于别名冲突和内部命令识别。
func BuiltinNames(business []*cobra.Command) map[string]bool {
	m := make(map[string]bool, len(business))
	for _, cmd := range business {
		m[cmd.Name()] = true
	}
	return m
}

// Install 执行“计划→全量冲突检查→写入→保存清单”的安装流程；别名仅以原生 Shell 函数形式写入。
func Install(opts Options, root *cobra.Command, business []*cobra.Command, aliases []ResolvedAlias, out io.Writer) error {
	old, err := loadManifest(opts.Home)
	if err != nil {
		return err
	}
	source, err := os.Executable()
	if err != nil {
		return err
	}
	binary, err := os.ReadFile(source)
	if err != nil {
		return err
	}
	windows := runtime.GOOS == "windows"
	binaryName := filepath.Join("bin", executableName(windows))
	files := map[string][]byte{binaryName: binary}
	links := map[string]string{}
	if !windows {
		for _, cmd := range business {
			if strings.ContainsAny(cmd.Name(), "/\\ \t\n") || cmd.Name() == "" {
				return fmt.Errorf("invalid command name %q", cmd.Name())
			}
			links[filepath.Join("bin", cmd.Name()+CommandSuffix)] = "gbin"
		}
	}
	shell, profile, err := shellAndProfile(opts)
	if err != nil {
		return err
	}
	if shell != "none" {
		generated, err := shellFiles(opts.Home, shell, windows, root, business, aliases)
		if err != nil {
			return err
		}
		for name, data := range generated {
			files[name] = data
		}
	}
	next := manifest{Shell: shell, Profile: profile, Files: map[string]managedFile{}, Profiles: append([]profileRecord(nil), old.Profiles...)}
	for name, data := range files {
		next.Files[name] = managedFile{Hash: hash(data)}
	}
	for name, target := range links {
		next.Files[name] = managedFile{Link: target}
	}
	for name, record := range next.Files {
		path := filepath.Join(opts.Home, name)
		if _, err := os.Lstat(path); os.IsNotExist(err) {
			continue
		} else if err != nil {
			return err
		}
		previous, owned := old.Files[name]
		if !matches(path, record) && (!owned || !matches(path, previous)) {
			return fmt.Errorf("install conflict: %s is not an unchanged gbin-managed file", path)
		}
	}
	stale := []string{}
	for name, record := range old.Files {
		if _, exists := next.Files[name]; exists {
			continue
		}
		path := filepath.Join(opts.Home, name)
		if _, err := os.Lstat(path); os.IsNotExist(err) {
			continue
		}
		if !matches(path, record) {
			return fmt.Errorf("stale managed file changed: %s", path)
		}
		stale = append(stale, name)
	}
	var profileData []byte
	profileMode := os.FileMode(0600)
	if profile != "" {
		data, readErr := os.ReadFile(profile)
		if readErr != nil && !os.IsNotExist(readErr) {
			return readErr
		}
		created := os.IsNotExist(readErr)
		if info, err := os.Stat(profile); err == nil {
			profileMode = info.Mode().Perm()
		}
		block := profileBlock(opts.Home, shell)
		previous := ""
		found := false
		for i := range next.Profiles {
			if next.Profiles[i].Path == profile {
				previous = next.Profiles[i].Block
				created = next.Profiles[i].Created
				next.Profiles[i].Block = block
				found = true
			}
		}
		updated, err := updateBlock(string(data), previous, block)
		if err != nil {
			return err
		}
		profileData = []byte(updated)
		if !found {
			next.Profiles = append(next.Profiles, profileRecord{profile, block, created})
		}
	}
	names := make([]string, 0, len(next.Files))
	for name := range next.Files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		fmt.Fprintf(out, "安装 %s\n", filepath.Join(opts.Home, name))
	}
	for _, name := range stale {
		fmt.Fprintf(out, "移除 %s\n", filepath.Join(opts.Home, name))
	}
	if profile != "" {
		fmt.Fprintf(out, "更新 %s\n", profile)
	}
	configPath := config.UserPath(filepath.Dir(opts.Home))
	fmt.Fprintf(out, "保留已有用户配置；不存在时创建 %s\n", configPath)
	if opts.DryRun {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(configPath), 0700); err != nil {
		return err
	}
	f, err := os.OpenFile(configPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err == nil {
		_, err = f.WriteString("# 用户配置：顶层键为命令名，按需读取。运行 \"gbin config example\" 查看格式与说明。\n{}\n")
		closeErr := f.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
	} else if !os.IsExist(err) {
		return err
	}
	for _, name := range names {
		path := filepath.Join(opts.Home, name)
		if matches(path, next.Files[name]) {
			continue
		}
		if target, ok := links[name]; ok {
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				return err
			}
			if _, err := os.Lstat(path); err == nil {
				if err := os.Remove(path); err != nil {
					return err
				}
			}
			if err := os.Symlink(target, path); err != nil {
				return err
			}
		} else {
			mode := os.FileMode(0600)
			if name == binaryName {
				mode = 0755
			}
			if err := fsutil.Write(path, files[name], mode); err != nil {
				return err
			}
		}
	}
	for _, name := range stale {
		if err := os.Remove(filepath.Join(opts.Home, name)); err != nil {
			return err
		}
	}
	if profile != "" {
		if err := fsutil.Write(profile, profileData, profileMode); err != nil {
			return err
		}
	}
	data, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return err
	}
	if err := fsutil.Write(filepath.Join(opts.Home, "install.json"), append(data, '\n'), 0600); err != nil {
		return err
	}
	printInstallSuccess(out, opts.Home, shell)
	return nil
}

func isTerminal(w io.Writer) bool {
	if os.Getenv("NO_COLOR") != "" || os.Getenv("TERM") == "dumb" {
		return false
	}
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return (info.Mode() & os.ModeCharDevice) != 0
}

func printInstallSuccess(out io.Writer, home, shell string) {
	tty := isTerminal(out)
	cmd := sourceCommand(home, shell)
	if cmd == "" {
		if tty {
			fmt.Fprintln(out, "\033[1;32m安装完成！\033[0m（未启用 Shell 集成）")
			return
		}
		fmt.Fprintln(out, "安装完成！（未启用 Shell 集成）")
		return
	}
	if tty {
		fmt.Fprintf(out, "\n\033[1;32m安装完成！\033[0m在当前终端执行以下命令立即生效（新开终端将自动生效）：\n  \033[1;36m%s\033[0m\n", cmd)
		return
	}
	fmt.Fprintf(out, "\n安装完成！在当前终端执行以下命令立即生效（新开终端将自动生效）：\n  %s\n", cmd)
}

// Uninstall 仅删除安装清单中属于本工具的文件，保留用户配置及 state/。
func Uninstall(home string, dryRun bool, out io.Writer) error {
	m, err := loadManifest(home)
	if err != nil {
		return err
	}
	if len(m.Files) == 0 {
		return fmt.Errorf("no installation record in %s", home)
	}
	profiles := map[string][]byte{}
	modes := map[string]os.FileMode{}
	for _, p := range m.Profiles {
		data, err := os.ReadFile(p.Path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		updated, err := updateBlock(string(data), p.Block, "")
		if err != nil {
			return err
		}
		profiles[p.Path] = []byte(updated)
		info, err := os.Stat(p.Path)
		if err != nil {
			return err
		}
		modes[p.Path] = info.Mode().Perm()
	}
	for name, record := range m.Files {
		path := filepath.Join(home, name)
		if _, err := os.Lstat(path); os.IsNotExist(err) {
			continue
		}
		if !matches(path, record) {
			return fmt.Errorf("managed file changed, leaving installation intact: %s", path)
		}
	}
	fmt.Fprintf(out, "Remove generated files and shell integration from %s; keep user configuration and state/.\n", home)
	if dryRun {
		return nil
	}
	for path, data := range profiles {
		if err := fsutil.Write(path, data, modes[path]); err != nil {
			return err
		}
	}
	for name := range m.Files {
		if err := fsutil.Remove(filepath.Join(home, name)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	if err := os.Remove(filepath.Join(home, "install.json")); err != nil {
		return err
	}
	_ = os.Remove(filepath.Join(home, "bin"))
	_ = os.Remove(filepath.Join(home, "shell"))
	return nil
}

// RefreshIfInstalled 在已安装 Shell 集成时按最新别名重新生成 shell/init.* 并更新清单；未安装则返回 (false, nil)。
func RefreshIfInstalled(home string, root *cobra.Command, business []*cobra.Command, aliases []ResolvedAlias) (bool, error) {
	m, err := loadManifest(home)
	if err != nil {
		return false, err
	}
	if len(m.Files) == 0 {
		return false, nil
	}
	if err := reloadFiles(home, root, business, aliases, io.Discard); err != nil {
		return true, err
	}
	return true, nil
}

func reloadFiles(home string, root *cobra.Command, business []*cobra.Command, aliases []ResolvedAlias, out io.Writer) error {
	m, err := loadManifest(home)
	if err != nil {
		return err
	}
	if len(m.Files) == 0 {
		return fmt.Errorf("run gbin install first")
	}
	shell := m.Shell
	profile := m.Profile
	if shell == "" {
		shell = "none"
		for _, candidate := range []string{"bash", "zsh", "fish", "powershell"} {
			if _, ok := m.Files[filepath.Join("shell", "init."+shellExt(candidate))]; ok {
				shell = candidate
				break
			}
			if _, ok := m.Files[filepath.Join("shell", "init."+candidate)]; ok {
				shell = candidate
				break
			}
		}
		if len(m.Profiles) > 0 {
			profile = m.Profiles[len(m.Profiles)-1].Path
		}
	}
	return Install(Options{Home: home, Shell: shell, Profile: profile}, root, business, aliases, out)
}
