// Package daemon 提供轻量的后台进程拉起、就绪握手、状态文件持久化与优雅停止能力（仅面向 macOS 与 Linux）。
package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/zengzhifei/gbin/internal/config"
	"github.com/zengzhifei/gbin/internal/fsutil"
)

const (
	defaultLaunchTimeout   = 5 * time.Second
	defaultGracefulTimeout = 3 * time.Second
	maxStartErrLogBytes    = 4096
)

// EnvKeys 定义父子进程之间传递后台运行上下文所使用的环境变量键名。
type EnvKeys struct {
	Prefix      string
	DaemonChild string
	ReadyFile   string
	LogFile     string
}

// LaunchOptions 定义后台拉起自身子进程的配置参数。
type LaunchOptions struct {
	StateDir string
	LogName  string
	Args     []string
	EnvKeys  EnvKeys
	ExtraEnv map[string]string
	Timeout  time.Duration
}

// StateRootFromHome 返回给定 gbin 根目录下的后台服务状态根目录（<home>/state/daemons）。
func StateRootFromHome(home string) string {
	return filepath.Join(home, "state", "daemons")
}

// StateRoot 返回默认后台服务状态根目录（~/.gbin/state/daemons）。
func StateRoot() (string, error) {
	home, err := config.Home()
	if err != nil {
		return "", err
	}
	return StateRootFromHome(home), nil
}

// StateDir 返回指定服务的专属状态目录（~/.gbin/state/daemons/<namespace>）。
func StateDir(namespace string) (string, error) {
	root, err := StateRoot()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, namespace), nil
}

// Entry 表示一个受 gbin 托管的运行中服务实例通用视图，用于跨命令汇总展示与停止。
type Entry struct {
	Service   string    `json:"service"`
	PID       int       `json:"pid"`
	URL       string    `json:"url"`
	Detail    string    `json:"detail,omitempty"`
	Daemon    bool      `json:"daemon"`
	LogFile   string    `json:"log_file,omitempty"`
	StartedAt time.Time `json:"started_at"`

	StateDir  string `json:"-"`
	StateFile string `json:"-"`
}

type rawStateRecord struct {
	Service   string    `json:"service"`
	PID       int       `json:"pid"`
	Host      string    `json:"host"`
	Port      int       `json:"port"`
	URL       string    `json:"url"`
	Detail    string    `json:"detail"`
	Dir       string    `json:"dir"`
	Provider  string    `json:"provider"`
	DataDir   string    `json:"data_dir"`
	Daemon    bool      `json:"daemon"`
	LogFile   string    `json:"log_file"`
	StartedAt time.Time `json:"started_at"`
}

// ListAll 扫描默认后台服务状态根目录（~/.gbin/state/daemons）下所有存活的 gbin 服务实例，并自动清理已失效的状态文件。
func ListAll() ([]Entry, error) {
	root, err := StateRoot()
	if err != nil {
		return nil, err
	}
	return ListAllFrom(root)
}

// ListAllFrom 扫描指定状态根目录下各子目录中的存活服务实例；非服务状态文件会被安全忽略。
func ListAllFrom(stateRoot string) ([]Entry, error) {
	subDirs, err := os.ReadDir(stateRoot)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}

	var entries []Entry
	for _, sub := range subDirs {
		if !sub.IsDir() || strings.HasPrefix(sub.Name(), ".") {
			continue
		}
		dirName := sub.Name()
		dirPath := filepath.Join(stateRoot, dirName)
		files, err := os.ReadDir(dirPath)
		if err != nil {
			continue
		}
		hasJSON := false
		for _, f := range files {
			if !f.IsDir() && strings.HasSuffix(f.Name(), ".json") {
				hasJSON = true
				break
			}
		}
		if !hasJSON {
			continue
		}

		lockPath := filepath.Join(dirPath, ".lock")
		err = fsutil.WithLock(lockPath, func() error {
			curFiles, err := os.ReadDir(dirPath)
			if err != nil {
				if os.IsNotExist(err) {
					return nil
				}
				return err
			}
			for _, f := range curFiles {
				if f.IsDir() || !strings.HasSuffix(f.Name(), ".json") {
					continue
				}
				name := f.Name()
				fullPath := filepath.Join(dirPath, name)
				data, err := os.ReadFile(fullPath)
				if err != nil {
					continue
				}
				var rec rawStateRecord
				if err := json.Unmarshal(data, &rec); err != nil {
					continue
				}
				// 仅处理明确包含 PID 且属于服务实例的状态文件，避免误碰非服务 JSON。
				if rec.PID <= 0 || (rec.Service == "" && !strings.HasPrefix(name, "pid-")) {
					continue
				}
				if !IsAlive(rec.PID) {
					_ = os.Remove(fullPath)
					continue
				}
				entries = append(entries, normalizeEntry(dirName, dirPath, name, rec))
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}

	sort.Slice(entries, func(i, j int) bool {
		if entries[i].Service != entries[j].Service {
			return entries[i].Service < entries[j].Service
		}
		if !entries[i].StartedAt.Equal(entries[j].StartedAt) {
			return entries[i].StartedAt.After(entries[j].StartedAt)
		}
		return entries[i].PID < entries[j].PID
	})
	return entries, nil
}

// StopEntry 优雅停止指定服务实例并清理其状态文件。
func StopEntry(entry Entry, gracefulTimeout time.Duration) error {
	if err := Stop(entry.PID, gracefulTimeout); err != nil {
		return err
	}
	if entry.StateDir != "" && entry.StateFile != "" {
		_ = RemoveState(entry.StateDir, entry.StateFile)
	}
	return nil
}

func normalizeEntry(dirName, dirPath, fileName string, rec rawStateRecord) Entry {
	service := strings.TrimSpace(rec.Service)
	if service == "" {
		service = dirName
	}
	u := strings.TrimSpace(rec.URL)
	if u == "" && rec.Port > 0 {
		host := strings.TrimSpace(rec.Host)
		if host == "" || host == "0.0.0.0" || host == "::" {
			host = "127.0.0.1"
		}
		u = "http://" + net.JoinHostPort(host, strconv.Itoa(rec.Port))
	}
	detail := strings.TrimSpace(rec.Detail)
	if detail == "" {
		switch {
		case rec.Provider != "" && rec.DataDir != "":
			detail = rec.Provider + " (" + rec.DataDir + ")"
		case rec.Provider != "":
			detail = rec.Provider
		case rec.Dir != "":
			detail = rec.Dir
		}
	}
	return Entry{
		Service:   service,
		PID:       rec.PID,
		URL:       u,
		Detail:    detail,
		Daemon:    rec.Daemon,
		LogFile:   rec.LogFile,
		StartedAt: rec.StartedAt,
		StateDir:  dirPath,
		StateFile: fileName,
	}
}

// IsChild 判断当前进程是否由 Launch 拉起的后台子进程。
func IsChild(keys EnvKeys) bool {
	return keys.DaemonChild != "" && os.Getenv(keys.DaemonChild) == "1"
}

// LogFile 返回当前后台子进程对应的日志文件路径。
func LogFile(keys EnvKeys) string {
	if keys.LogFile == "" {
		return ""
	}
	return os.Getenv(keys.LogFile)
}

// SignalReady 由后台子进程在监听就绪后调用，将实例信息原子写入就绪信号文件通知父进程。
func SignalReady(keys EnvKeys, payload any) error {
	if !IsChild(keys) || keys.ReadyFile == "" {
		return nil
	}
	readyFile := os.Getenv(keys.ReadyFile)
	if readyFile == "" {
		return nil
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return fsutil.Write(readyFile, data, 0o600)
}

// IsAlive 判断给定 PID 对应的进程是否存活。
func IsAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// Stop 向目标进程发送 SIGTERM 并等待其退出；超时后发送 SIGKILL 强制结束。
func Stop(pid int, gracefulTimeout time.Duration) error {
	if pid <= 0 {
		return fmt.Errorf("无效的进程 PID: %d", pid)
	}
	if gracefulTimeout <= 0 {
		gracefulTimeout = defaultGracefulTimeout
	}
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return err
	}

	deadline := time.Now().Add(gracefulTimeout)
	for time.Now().Before(deadline) {
		if !IsAlive(pid) {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}

	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	killDeadline := time.Now().Add(time.Second)
	for time.Now().Before(killDeadline) {
		if !IsAlive(pid) {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return fmt.Errorf("进程 %d 未在超时内退出", pid)
}

// SaveState 加文件锁并将状态对象以格式化 JSON 原子写入状态目录。
func SaveState(stateDir, filename string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	lockPath := filepath.Join(stateDir, ".lock")
	return fsutil.WithLock(lockPath, func() error {
		return fsutil.Write(filepath.Join(stateDir, filename), data, 0o600)
	})
}

// RemoveState 加文件锁并删除指定状态文件；文件不存在时视为成功。
func RemoveState(stateDir, filename string) error {
	lockPath := filepath.Join(stateDir, ".lock")
	return fsutil.WithLock(lockPath, func() error {
		err := os.Remove(filepath.Join(stateDir, filename))
		if os.IsNotExist(err) {
			return nil
		}
		return err
	})
}

// LoadState 读取单个状态文件并校验进程存活；若文件损坏或进程已退出，自动清理并返回 false。
func LoadState[T any](stateDir, filename string, pidOf func(T) int) (T, bool, error) {
	var zero T
	if _, err := os.Stat(stateDir); os.IsNotExist(err) {
		return zero, false, nil
	}

	var (
		result T
		found  bool
	)
	lockPath := filepath.Join(stateDir, ".lock")
	err := fsutil.WithLock(lockPath, func() error {
		fullPath := filepath.Join(stateDir, filename)
		data, err := os.ReadFile(fullPath)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		var state T
		if err := json.Unmarshal(data, &state); err != nil || !IsAlive(pidOf(state)) {
			_ = os.Remove(fullPath)
			return nil
		}
		result = state
		found = true
		return nil
	})
	if err != nil {
		return zero, false, err
	}
	return result, found, nil
}

// LoadStates 扫描状态目录中匹配前后缀的全部状态文件，返回存活实例并自动清理已失效文件。
func LoadStates[T any](stateDir, prefix, suffix string, pidOf func(T) int) ([]T, error) {
	if _, err := os.Stat(stateDir); os.IsNotExist(err) {
		return nil, nil
	}

	var states []T
	lockPath := filepath.Join(stateDir, ".lock")
	err := fsutil.WithLock(lockPath, func() error {
		entries, err := os.ReadDir(stateDir)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			name := entry.Name()
			if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, suffix) {
				continue
			}
			fullPath := filepath.Join(stateDir, name)
			data, err := os.ReadFile(fullPath)
			if err != nil {
				continue
			}
			var state T
			if err := json.Unmarshal(data, &state); err != nil || !IsAlive(pidOf(state)) {
				_ = os.Remove(fullPath)
				continue
			}
			states = append(states, state)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return states, nil
}

// Launch 以 Setsid 脱离终端拉起当前可执行文件的后台子进程，并等待子进程通过 READY_FILE 回传就绪状态。
func Launch[T any](opts LaunchOptions, isReady func(T) bool) (T, error) {
	var zero T
	exePath, err := os.Executable()
	if err != nil {
		return zero, fmt.Errorf("定位可执行文件失败: %w", err)
	}
	if realPath, err := filepath.EvalSymlinks(exePath); err == nil {
		exePath = realPath
	}
	return launchExecutable(exePath, opts, isReady)
}

func launchExecutable[T any](exePath string, opts LaunchOptions, isReady func(T) bool) (T, error) {
	var zero T
	if opts.StateDir == "" {
		return zero, errors.New("状态目录不能为空")
	}
	if opts.LogName == "" {
		return zero, errors.New("日志文件名不能为空")
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = defaultLaunchTimeout
	}

	if err := os.MkdirAll(opts.StateDir, 0o700); err != nil {
		return zero, fmt.Errorf("创建状态目录失败: %w", err)
	}

	logPath := filepath.Join(opts.StateDir, opts.LogName)
	var logOffset int64
	if info, err := os.Stat(logPath); err == nil {
		logOffset = info.Size()
	}

	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return zero, fmt.Errorf("打开日志文件失败: %w", err)
	}

	readyTmp, err := os.CreateTemp(opts.StateDir, ".ready-*")
	if err != nil {
		_ = logFile.Close()
		return zero, fmt.Errorf("创建就绪信号文件失败: %w", err)
	}
	readyPath := readyTmp.Name()
	_ = readyTmp.Close()
	_ = os.Remove(readyPath)
	defer os.Remove(readyPath)

	childEnv := buildChildEnv(opts.EnvKeys, readyPath, logPath, opts.ExtraEnv)

	child := exec.Command(exePath, opts.Args...)
	child.Stdout = logFile
	child.Stderr = logFile
	child.Env = childEnv
	child.SysProcAttr = &syscall.SysProcAttr{Setsid: true}

	if err := child.Start(); err != nil {
		_ = logFile.Close()
		return zero, fmt.Errorf("启动后台进程失败: %w", err)
	}
	_ = logFile.Close()

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- child.Wait()
	}()

	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if val, ok := readReadyPayload(readyPath, isReady); ok {
			return val, nil
		}
		select {
		case waitErr := <-waitCh:
			if val, ok := readReadyPayload(readyPath, isReady); ok {
				return val, nil
			}
			return zero, formatStartError(waitErr, logPath, logOffset)
		case <-time.After(20 * time.Millisecond):
		}
	}

	_ = child.Process.Kill()
	<-waitCh
	return zero, formatStartError(errors.New("等待后台服务就绪超时"), logPath, logOffset)
}

func buildChildEnv(keys EnvKeys, readyPath, logPath string, extra map[string]string) []string {
	var childEnv []string
	for _, kv := range os.Environ() {
		if keys.Prefix != "" && strings.HasPrefix(kv, keys.Prefix) {
			continue
		}
		childEnv = append(childEnv, kv)
	}
	if keys.DaemonChild != "" {
		childEnv = append(childEnv, keys.DaemonChild+"=1")
	}
	if keys.ReadyFile != "" {
		childEnv = append(childEnv, keys.ReadyFile+"="+readyPath)
	}
	if keys.LogFile != "" {
		childEnv = append(childEnv, keys.LogFile+"="+logPath)
	}
	for k, v := range extra {
		if k != "" {
			childEnv = append(childEnv, k+"="+v)
		}
	}
	return childEnv
}

func readReadyPayload[T any](readyPath string, isReady func(T) bool) (T, bool) {
	var zero T
	data, err := os.ReadFile(readyPath)
	if err != nil || len(data) == 0 {
		return zero, false
	}
	var val T
	if err := json.Unmarshal(data, &val); err != nil {
		return zero, false
	}
	if isReady != nil && !isReady(val) {
		return zero, false
	}
	return val, true
}

func formatStartError(err error, logPath string, offset int64) error {
	detail := readLogTail(logPath, offset)
	if detail != "" {
		return fmt.Errorf("后台启动失败 (%v): %s", err, detail)
	}
	return fmt.Errorf("后台启动失败: %w", err)
}

func readLogTail(logPath string, offset int64) string {
	data, err := os.ReadFile(logPath)
	if err != nil || len(data) == 0 {
		return ""
	}
	if offset > 0 && int64(len(data)) > offset {
		data = data[offset:]
	}
	if len(data) > maxStartErrLogBytes {
		data = data[len(data)-maxStartErrLogBytes:]
	}
	return strings.TrimSpace(string(data))
}
