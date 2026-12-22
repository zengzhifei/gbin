package daemon

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/zengzhifei/gbin/internal/fsutil"
)

const (
	autostartDirName  = ".autostart"
	autostartLogsName = "logs"
)

// AutostartEntry 表示一条受 gbin 托管的开机自启服务配置。
type AutostartEntry struct {
	Name      string    `json:"name"`
	Label     string    `json:"label"`
	Binary    string    `json:"binary"`
	Args      []string  `json:"args"`
	WorkDir   string    `json:"work_dir,omitempty"`
	KeepAlive bool      `json:"keep_alive"`
	LogFile   string    `json:"log_file"`
	UnitFile  string    `json:"unit_file"`
	CreatedAt time.Time `json:"created_at"`
}

// AutostartAddOptions 定义注册开机自启服务的参数。
type AutostartAddOptions struct {
	Name      string
	Args      []string
	WorkDir   string
	KeepAlive bool
	NoStart   bool
}

// AutostartManager 封装跨平台（macOS launchd / Linux systemd --user）开机自启服务管理。
type AutostartManager struct {
	Home     string
	UserHome string
	GOOS     string
	UID      int
	Binary   string
	PathEnv  string
	RunCmd   func(name string, args ...string) ([]byte, error)
}

// NewAutostartManager 创建默认开机自启服务管理器。
func NewAutostartManager(home string) (*AutostartManager, error) {
	userHome, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("定位用户主目录失败: %w", err)
	}
	bin, err := ResolveAutostartBinary(home)
	if err != nil {
		return nil, err
	}
	return &AutostartManager{
		Home:     home,
		UserHome: userHome,
		GOOS:     runtime.GOOS,
		UID:      os.Getuid(),
		Binary:   bin,
		PathEnv:  os.Getenv("PATH"),
		RunCmd:   defaultRunCmd,
	}, nil
}

func defaultRunCmd(name string, args ...string) ([]byte, error) {
	return exec.Command(name, args...).CombinedOutput()
}

// ResolveAutostartBinary 优先返回受管安装路径（<home>/bin/gbin），未安装时回退到当前可执行文件。
func ResolveAutostartBinary(home string) (string, error) {
	if home != "" {
		managed := filepath.Join(home, "bin", "gbin")
		if info, err := os.Stat(managed); err == nil && !info.IsDir() {
			return managed, nil
		}
	}
	exePath, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("定位 gbin 可执行文件失败: %w", err)
	}
	if realPath, err := filepath.EvalSymlinks(exePath); err == nil {
		exePath = realPath
	}
	return exePath, nil
}

// ValidateAutostartName 校验自启服务名称（仅允许字母数字开头，包含字母、数字、点、下划线、连字符）。
func ValidateAutostartName(name string) error {
	if name == "" {
		return errors.New("服务名称不能为空")
	}
	if len(name) > 64 {
		return errors.New("服务名称长度不能超过 64 个字符")
	}
	for i, r := range name {
		isAlphaNum := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		if i == 0 && !isAlphaNum {
			return fmt.Errorf("无效的服务名称 %q：必须以字母或数字开头", name)
		}
		if !isAlphaNum && r != '.' && r != '_' && r != '-' {
			return fmt.Errorf("无效的服务名称 %q：仅支持字母、数字、.、_、-", name)
		}
	}
	return nil
}

// ValidateAutostartArgs 校验自启目标命令参数，避免递归或传入后台守护标志。
func ValidateAutostartArgs(args []string) ([]string, error) {
	cleaned := append([]string(nil), args...)
	if len(cleaned) > 0 && cleaned[0] == "gbin" {
		cleaned = cleaned[1:]
	}
	if len(cleaned) == 0 {
		return nil, errors.New("请指定要开机自启的 gbin 子命令及参数")
	}
	subcmd := cleaned[0]
	if subcmd == "ps" || subcmd == "install" || subcmd == "uninstall" || subcmd == "update" {
		return nil, fmt.Errorf("不支持将管理命令 %q 注册为开机自启服务", subcmd)
	}
	switch subcmd {
	case "aiusage":
		for _, arg := range cleaned[1:] {
			if arg == "--daemon" || strings.HasPrefix(arg, "--daemon=") {
				return nil, errors.New("开机自启由系统服务管理器托管，请勿传入 --daemon（请改用前台模式，例如: aiusage agy --web）")
			}
		}
	case "httpfs":
		for _, arg := range cleaned[1:] {
			if arg == "-d" || arg == "--daemon" || strings.HasPrefix(arg, "--daemon=") {
				return nil, errors.New("开机自启由系统服务管理器托管，请勿传入 -d 或 --daemon（请改用前台模式，例如: httpfs ./dist -p 8080）")
			}
		}
	}
	return cleaned, nil
}

func (m *AutostartManager) storeDir() string {
	return filepath.Join(StateRootFromHome(m.Home), autostartDirName)
}

func (m *AutostartManager) logPath(name string) string {
	return filepath.Join(m.storeDir(), autostartLogsName, name+".log")
}

func (m *AutostartManager) metaPath(name string) string {
	return filepath.Join(m.storeDir(), name+".json")
}

func (m *AutostartManager) label(name string) (string, error) {
	switch m.GOOS {
	case "darwin":
		return "com.gbin." + name, nil
	case "linux":
		return "gbin-" + name + ".service", nil
	default:
		return "", fmt.Errorf("当前系统 %s 暂不支持开机自启管理（仅支持 macOS 与 Linux）", m.GOOS)
	}
}

func (m *AutostartManager) unitPath(name string) (string, error) {
	label, err := m.label(name)
	if err != nil {
		return "", err
	}
	switch m.GOOS {
	case "darwin":
		return filepath.Join(m.UserHome, "Library", "LaunchAgents", label+".plist"), nil
	case "linux":
		configHome := os.Getenv("XDG_CONFIG_HOME")
		if configHome == "" {
			configHome = filepath.Join(m.UserHome, ".config")
		}
		return filepath.Join(configHome, "systemd", "user", label), nil
	default:
		return "", fmt.Errorf("当前系统 %s 暂不支持开机自启管理（仅支持 macOS 与 Linux）", m.GOOS)
	}
}

func (m *AutostartManager) effectivePathEnv() string {
	var parts []string
	seen := map[string]bool{}
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" || seen[p] {
			return
		}
		seen[p] = true
		parts = append(parts, p)
	}
	if m.Home != "" {
		add(filepath.Join(m.Home, "bin"))
	}
	for _, p := range strings.Split(m.PathEnv, ":") {
		add(p)
	}
	for _, fallback := range []string{"/opt/homebrew/bin", "/usr/local/bin", "/usr/bin", "/bin", "/usr/sbin", "/sbin"} {
		add(fallback)
	}
	return strings.Join(parts, ":")
}

// Add 注册或更新一个开机自启服务，并按需立即启动。
func (m *AutostartManager) Add(opts AutostartAddOptions) (AutostartEntry, error) {
	var zero AutostartEntry
	if err := ValidateAutostartName(opts.Name); err != nil {
		return zero, err
	}
	cleanedArgs, err := ValidateAutostartArgs(opts.Args)
	if err != nil {
		return zero, err
	}
	label, err := m.label(opts.Name)
	if err != nil {
		return zero, err
	}
	unitFile, err := m.unitPath(opts.Name)
	if err != nil {
		return zero, err
	}

	workDir := strings.TrimSpace(opts.WorkDir)
	if workDir == "" {
		workDir, err = os.Getwd()
		if err != nil {
			workDir = m.UserHome
		}
	} else {
		workDir, err = filepath.Abs(workDir)
		if err != nil {
			return zero, fmt.Errorf("解析工作目录失败: %w", err)
		}
		info, statErr := os.Stat(workDir)
		if statErr != nil {
			return zero, fmt.Errorf("工作目录不可用: %w", statErr)
		}
		if !info.IsDir() {
			return zero, fmt.Errorf("工作目录不是文件夹: %s", workDir)
		}
	}

	entry := AutostartEntry{
		Name:      opts.Name,
		Label:     label,
		Binary:    m.Binary,
		Args:      cleanedArgs,
		WorkDir:   workDir,
		KeepAlive: opts.KeepAlive,
		LogFile:   m.logPath(opts.Name),
		UnitFile:  unitFile,
		CreatedAt: time.Now(),
	}

	if err := os.MkdirAll(filepath.Dir(entry.LogFile), 0o700); err != nil {
		return zero, fmt.Errorf("创建自启日志目录失败: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(entry.UnitFile), 0o755); err != nil {
		return zero, fmt.Errorf("创建系统服务配置目录失败: %w", err)
	}

	lockPath := filepath.Join(m.storeDir(), ".lock")
	err = fsutil.WithLock(lockPath, func() error {
		var content []byte
		switch m.GOOS {
		case "darwin":
			content = renderLaunchdPlist(entry, m.UserHome, m.effectivePathEnv())
		case "linux":
			content = renderSystemdUnit(entry, m.UserHome, m.effectivePathEnv())
		default:
			return fmt.Errorf("当前系统 %s 暂不支持开机自启管理", m.GOOS)
		}

		// 先卸载旧实例（若存在），确保覆盖更新时能干净重启。
		if m.GOOS == "darwin" {
			_, _ = m.runCmd("launchctl", "bootout", fmt.Sprintf("gui/%d/%s", m.UID, entry.Label))
		}

		if err := fsutil.Write(entry.UnitFile, content, 0o600); err != nil {
			return fmt.Errorf("写入系统服务配置文件失败: %w", err)
		}

		if err := m.activateUnit(entry, opts.NoStart); err != nil {
			return err
		}

		metaBytes, err := json.MarshalIndent(entry, "", "  ")
		if err != nil {
			return err
		}
		return fsutil.Write(m.metaPath(entry.Name), metaBytes, 0o600)
	})
	if err != nil {
		return zero, err
	}
	return entry, nil
}

// Remove 停止并移除指定名称的开机自启服务。
func (m *AutostartManager) Remove(name string) (AutostartEntry, error) {
	var zero AutostartEntry
	if err := ValidateAutostartName(name); err != nil {
		return zero, err
	}
	unitFile, err := m.unitPath(name)
	if err != nil {
		return zero, err
	}
	label, err := m.label(name)
	if err != nil {
		return zero, err
	}

	var removed AutostartEntry
	lockPath := filepath.Join(m.storeDir(), ".lock")
	err = fsutil.WithLock(lockPath, func() error {
		metaFile := m.metaPath(name)
		data, readErr := os.ReadFile(metaFile)
		if readErr != nil {
			if os.IsNotExist(readErr) {
				if _, statErr := os.Stat(unitFile); os.IsNotExist(statErr) {
					return fmt.Errorf("未找到名为 %q 的开机自启服务", name)
				}
				removed = AutostartEntry{Name: name, Label: label, UnitFile: unitFile}
			} else {
				return readErr
			}
		} else {
			if err := json.Unmarshal(data, &removed); err != nil {
				removed = AutostartEntry{Name: name, Label: label, UnitFile: unitFile}
			}
			if removed.UnitFile == "" {
				removed.UnitFile = unitFile
			}
			if removed.Label == "" {
				removed.Label = label
			}
		}

		m.deactivateUnit(removed)

		if err := os.Remove(removed.UnitFile); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("删除系统服务配置文件失败: %w", err)
		}
		if m.GOOS == "linux" {
			_, _ = m.runCmd("systemctl", "--user", "daemon-reload")
		}
		if err := os.Remove(metaFile); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	})
	if err != nil {
		return zero, err
	}
	return removed, nil
}

// List 返回所有已登记的开机自启服务配置，按名称升序排列。
func (m *AutostartManager) List() ([]AutostartEntry, error) {
	dir := m.storeDir()
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		return nil, nil
	}

	var entries []AutostartEntry
	lockPath := filepath.Join(dir, ".lock")
	err := fsutil.WithLock(lockPath, func() error {
		files, err := os.ReadDir(dir)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		for _, f := range files {
			if f.IsDir() || !strings.HasSuffix(f.Name(), ".json") {
				continue
			}
			data, err := os.ReadFile(filepath.Join(dir, f.Name()))
			if err != nil {
				continue
			}
			var entry AutostartEntry
			if err := json.Unmarshal(data, &entry); err != nil || entry.Name == "" {
				continue
			}
			entries = append(entries, entry)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Name < entries[j].Name
	})
	return entries, nil
}

// IsLoaded 检查指定自启服务当前是否已加载到系统服务管理器中。
func (m *AutostartManager) IsLoaded(entry AutostartEntry) bool {
	switch m.GOOS {
	case "darwin":
		_, err := m.runCmd("launchctl", "print", fmt.Sprintf("gui/%d/%s", m.UID, entry.Label))
		return err == nil
	case "linux":
		out, err := m.runCmd("systemctl", "--user", "is-enabled", entry.Label)
		return err == nil && strings.TrimSpace(string(out)) == "enabled"
	default:
		return false
	}
}

func (m *AutostartManager) activateUnit(entry AutostartEntry, noStart bool) error {
	switch m.GOOS {
	case "darwin":
		if noStart {
			return nil
		}
		out, err := m.runCmd("launchctl", "bootstrap", fmt.Sprintf("gui/%d", m.UID), entry.UnitFile)
		if err != nil {
			return fmt.Errorf("加载 launchd 服务失败: %w%s", err, formatCmdOutput(out))
		}
		return nil
	case "linux":
		if out, err := m.runCmd("systemctl", "--user", "daemon-reload"); err != nil {
			return fmt.Errorf("重载 systemd 用户服务失败: %w%s", err, formatCmdOutput(out))
		}
		args := []string{"--user", "enable"}
		if !noStart {
			args = append(args, "--now")
		}
		args = append(args, entry.Label)
		if out, err := m.runCmd("systemctl", args...); err != nil {
			return fmt.Errorf("启用 systemd 用户服务失败: %w%s", err, formatCmdOutput(out))
		}
		return nil
	default:
		return fmt.Errorf("当前系统 %s 暂不支持开机自启管理", m.GOOS)
	}
}

func (m *AutostartManager) deactivateUnit(entry AutostartEntry) {
	switch m.GOOS {
	case "darwin":
		_, _ = m.runCmd("launchctl", "bootout", fmt.Sprintf("gui/%d/%s", m.UID, entry.Label))
	case "linux":
		_, _ = m.runCmd("systemctl", "--user", "disable", "--now", entry.Label)
	}
}

func (m *AutostartManager) runCmd(name string, args ...string) ([]byte, error) {
	fn := m.RunCmd
	if fn == nil {
		fn = defaultRunCmd
	}
	return fn(name, args...)
}

func formatCmdOutput(out []byte) string {
	s := strings.TrimSpace(string(out))
	if s == "" {
		return ""
	}
	return " (" + s + ")"
}

func xmlEscape(s string) string {
	var buf bytes.Buffer
	_ = xml.EscapeText(&buf, []byte(s))
	return buf.String()
}

func renderLaunchdPlist(entry AutostartEntry, userHome, pathEnv string) []byte {
	var b bytes.Buffer
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n")
	b.WriteString(`<plist version="1.0">` + "\n")
	b.WriteString("<dict>\n")
	fmt.Fprintf(&b, "  <key>Label</key>\n  <string>%s</string>\n", xmlEscape(entry.Label))
	b.WriteString("  <key>ProgramArguments</key>\n  <array>\n")
	fmt.Fprintf(&b, "    <string>%s</string>\n", xmlEscape(entry.Binary))
	for _, arg := range entry.Args {
		fmt.Fprintf(&b, "    <string>%s</string>\n", xmlEscape(arg))
	}
	b.WriteString("  </array>\n")
	if entry.WorkDir != "" {
		fmt.Fprintf(&b, "  <key>WorkingDirectory</key>\n  <string>%s</string>\n", xmlEscape(entry.WorkDir))
	}
	b.WriteString("  <key>EnvironmentVariables</key>\n  <dict>\n")
	if userHome != "" {
		fmt.Fprintf(&b, "    <key>HOME</key>\n    <string>%s</string>\n", xmlEscape(userHome))
	}
	if pathEnv != "" {
		fmt.Fprintf(&b, "    <key>PATH</key>\n    <string>%s</string>\n", xmlEscape(pathEnv))
	}
	b.WriteString("  </dict>\n")
	b.WriteString("  <key>RunAtLoad</key>\n  <true/>\n")
	if entry.KeepAlive {
		b.WriteString("  <key>KeepAlive</key>\n  <true/>\n")
	} else {
		b.WriteString("  <key>KeepAlive</key>\n  <false/>\n")
	}
	fmt.Fprintf(&b, "  <key>StandardOutPath</key>\n  <string>%s</string>\n", xmlEscape(entry.LogFile))
	fmt.Fprintf(&b, "  <key>StandardErrorPath</key>\n  <string>%s</string>\n", xmlEscape(entry.LogFile))
	b.WriteString("</dict>\n")
	b.WriteString("</plist>\n")
	return b.Bytes()
}

func systemdQuote(s string) string {
	return strconv.Quote(s)
}

func renderSystemdUnit(entry AutostartEntry, userHome, pathEnv string) []byte {
	var cmdParts []string
	cmdParts = append(cmdParts, systemdQuote(entry.Binary))
	for _, arg := range entry.Args {
		cmdParts = append(cmdParts, systemdQuote(arg))
	}

	restartPolicy := "no"
	if entry.KeepAlive {
		restartPolicy = "on-failure"
	}

	var b bytes.Buffer
	b.WriteString("[Unit]\n")
	fmt.Fprintf(&b, "Description=gbin autostart service (%s)\n", entry.Name)
	b.WriteString("After=network.target\n\n")

	b.WriteString("[Service]\n")
	b.WriteString("Type=simple\n")
	if entry.WorkDir != "" {
		fmt.Fprintf(&b, "WorkingDirectory=%s\n", systemdQuote(entry.WorkDir))
	}
	if userHome != "" {
		fmt.Fprintf(&b, "Environment=%s\n", systemdQuote("HOME="+userHome))
	}
	if pathEnv != "" {
		fmt.Fprintf(&b, "Environment=%s\n", systemdQuote("PATH="+pathEnv))
	}
	fmt.Fprintf(&b, "ExecStart=%s\n", strings.Join(cmdParts, " "))
	fmt.Fprintf(&b, "Restart=%s\n", restartPolicy)
	if entry.KeepAlive {
		b.WriteString("RestartSec=3\n")
	}
	fmt.Fprintf(&b, "StandardOutput=append:%s\n", entry.LogFile)
	fmt.Fprintf(&b, "StandardError=append:%s\n\n", entry.LogFile)

	b.WriteString("[Install]\n")
	b.WriteString("WantedBy=default.target\n")
	return b.Bytes()
}
