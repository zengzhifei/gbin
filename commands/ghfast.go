package commands

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/zengzhifei/gbin/internal/config"
	"github.com/zengzhifei/gbin/internal/fsutil"
	"github.com/zengzhifei/gbin/internal/registry"
)

func init() {
	registry.Register(registry.Spec{
		New:       NewGhfast,
		ConfigDoc: ghfastConfigDoc,
	})
}

const ghfastConfigDoc = `# ghfast：GitHub 访问加速配置（可选）
# - 未配置时使用内置国内可达 Hosts 源、3s 测速超时与 7 天过期提醒。
ghfast:
  hosts:
    # 自定义 Hosts 源 URL 列表（配置后覆盖默认内置源）
    sources:
      - https://raw.hellogithub.com/hosts
      - https://gitlab.com/ineo6/hosts/-/raw/master/next-hosts
      - https://hosts.gitcdn.top/hosts.txt
    # 单次拉取与 TCP 测速超时时间（如 3s、5s）
    timeout: 3s
    # 超过该天数未更新时，ghfast status 会给出刷新提示
    stale_days: 7`

const (
	ghfastDefaultHostsFile = "/etc/hosts"
	ghfastDefaultTimeout   = 3 * time.Second
	ghfastDefaultStaleDays = 7
	ghfastDefaultProbePort = 443
	ghfastMaxSourceBytes   = 2 << 20 // 2 MiB
	ghfastMaxConcurrency   = 32

	ghfastBlockBegin = "# >>> gbin ghfast hosts >>>"
	ghfastBlockEnd   = "# <<< gbin ghfast hosts <<<"
	ghfastUpdatedKey = "# updated_at:"
)

var defaultGhfastHostsSources = []string{
	"https://raw.hellogithub.com/hosts",
	"https://gitlab.com/ineo6/hosts/-/raw/master/next-hosts",
	"https://hosts.gitcdn.top/hosts.txt",
	"https://cdn.jsdelivr.net/gh/ineo6/hosts@master/next-hosts",
}

type ghfastConfig struct {
	Hosts ghfastHostsConfig `yaml:"hosts"`
}

type ghfastHostsConfig struct {
	Sources   []string `yaml:"sources"`
	Timeout   string   `yaml:"timeout"`
	StaleDays int      `yaml:"stale_days"`
	HostsFile string   `yaml:"hosts_file"`
}

type ghfastHostsEntry struct {
	Host string `json:"host"`
	IP   string `json:"ip"`
}

type ghfastManagedBlock struct {
	Found     bool
	UpdatedAt time.Time
	Entries   []ghfastHostsEntry
	StartLine int
	EndLine   int
}

type ghfastSourceResult struct {
	URL     string `json:"url"`
	OK      bool   `json:"ok"`
	Entries int    `json:"entries"`
	Error   string `json:"error,omitempty"`
}

type ghfastHostResult struct {
	Host       string  `json:"host"`
	IP         string  `json:"ip,omitempty"`
	LatencyMS  float64 `json:"latency_ms,omitempty"`
	Candidates int     `json:"candidates"`
	Status     string  `json:"status"` // selected | skipped | not_tested
}

type ghfastHostsStatus struct {
	Enabled   bool               `json:"enabled"`
	HostsFile string             `json:"hosts_file"`
	Entries   int                `json:"entries"`
	UpdatedAt string             `json:"updated_at,omitempty"`
	AgeDays   int                `json:"age_days,omitempty"`
	StaleDays int                `json:"stale_days"`
	Stale     bool               `json:"stale"`
	Items     []ghfastHostsEntry `json:"items,omitempty"`
}

type ghfastStatusReport struct {
	Hosts ghfastHostsStatus `json:"hosts"`
}

type ghfastUpdateReport struct {
	HostsFile  string               `json:"hosts_file"`
	DryRun     bool                 `json:"dry_run"`
	Tested     bool                 `json:"tested"`
	UpdatedAt  string               `json:"updated_at"`
	Sources    []ghfastSourceResult `json:"sources"`
	Selected   []ghfastHostResult   `json:"selected"`
	Skipped    []ghfastHostResult   `json:"skipped,omitempty"`
	DNSFlushed bool                 `json:"dns_flushed"`
	DNSNote    string               `json:"dns_note,omitempty"`
	Preview    string               `json:"preview,omitempty"`
}

type ghfastCleanReport struct {
	HostsFile  string `json:"hosts_file"`
	DryRun     bool   `json:"dry_run"`
	Removed    bool   `json:"removed"`
	Entries    int    `json:"entries"`
	DNSFlushed bool   `json:"dns_flushed"`
	DNSNote    string `json:"dns_note,omitempty"`
}

type ghfastHostsRuntimeOpts struct {
	hostsFile string
	sources   []string
	timeout   time.Duration
	probePort int
	dryRun    bool
	noTest    bool
	jsonOut   bool
}

// NewGhfast 创建 GitHub 访问加速管理命令（当前支持 Hosts 优选，预留 Git 等模块扩展）。
func NewGhfast() *cobra.Command {
	var (
		jsonOut   bool
		hostsFile string
	)

	cmd := &cobra.Command{
		Use:   "ghfast",
		Short: "GitHub 访问加速管理（Hosts 优选与状态检查）",
		Example: `  gbin ghfast                         # 查看当前 GitHub 加速状态总览
  gbin ghfast status                  # 同上，查看加速状态
  gbin ghfast hosts                   # 拉取多源、并发测速优选并更新 /etc/hosts
  gbin ghfast hosts update --dry-run  # 仅预览优选结果，不写入 /etc/hosts（免 sudo）
  gbin ghfast hosts test              # 仅测速对比候选 IP 延迟，不修改系统文件
  gbin ghfast hosts clean             # 清除 /etc/hosts 中的受管区块并刷新 DNS 缓存`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runGhfastStatus(cmd, hostsFile, jsonOut)
		},
	}

	cmd.Flags().BoolVar(&jsonOut, "json", false, "以 JSON 格式输出结果")
	cmd.Flags().StringVar(&hostsFile, "hosts-file", "", "指定 hosts 文件路径（默认 /etc/hosts）")
	_ = cmd.Flags().MarkHidden("hosts-file")

	cmd.AddCommand(newGhfastStatusCmd())
	cmd.AddCommand(newGhfastHostsCmd())
	return cmd
}

func newGhfastStatusCmd() *cobra.Command {
	var (
		jsonOut   bool
		hostsFile string
	)
	cmd := &cobra.Command{
		Use:   "status",
		Short: "查看当前 GitHub 加速状态总览",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runGhfastStatus(cmd, hostsFile, jsonOut)
		},
	}
	cmd.Flags().BoolVar(&jsonOut, "json", false, "以 JSON 格式输出结果")
	cmd.Flags().StringVar(&hostsFile, "hosts-file", "", "指定 hosts 文件路径（默认 /etc/hosts）")
	_ = cmd.Flags().MarkHidden("hosts-file")
	return cmd
}

func newGhfastHostsCmd() *cobra.Command {
	opts := &ghfastHostsRuntimeOpts{}

	cmd := &cobra.Command{
		Use:   "hosts",
		Short: "管理 GitHub Hosts 优选（默认执行 update）",
		Example: `  gbin ghfast hosts                   # 拉取、测速优选并更新 /etc/hosts
  gbin ghfast hosts update --dry-run  # 预览写入内容（免 sudo）
  gbin ghfast hosts update --no-test  # 跳过测速直接按源顺序写入
  gbin ghfast hosts test              # 仅测速查看延迟，不写入
  gbin ghfast hosts clean             # 清理受管区块并还原`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runGhfastHostsUpdate(cmd, opts)
		},
	}
	bindGhfastUpdateFlags(cmd, opts)

	cmd.AddCommand(newGhfastHostsUpdateCmd())
	cmd.AddCommand(newGhfastHostsTestCmd())
	cmd.AddCommand(newGhfastHostsCleanCmd())
	return cmd
}

func newGhfastHostsUpdateCmd() *cobra.Command {
	opts := &ghfastHostsRuntimeOpts{}
	cmd := &cobra.Command{
		Use:   "update",
		Short: "拉取多源、并发测速优选并更新系统 Hosts",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runGhfastHostsUpdate(cmd, opts)
		},
	}
	bindGhfastUpdateFlags(cmd, opts)
	return cmd
}

func newGhfastHostsTestCmd() *cobra.Command {
	opts := &ghfastHostsRuntimeOpts{}
	cmd := &cobra.Command{
		Use:   "test",
		Short: "仅拉取并测速候选 IP，不修改系统 Hosts",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.dryRun = true
			return runGhfastHostsUpdate(cmd, opts)
		},
	}
	cmd.Flags().StringSliceVar(&opts.sources, "source", nil, "临时指定 Hosts 源 URL（可重复传入）")
	cmd.Flags().DurationVar(&opts.timeout, "timeout", 0, "单次拉取与测速超时时间（默认 3s）")
	cmd.Flags().BoolVar(&opts.jsonOut, "json", false, "以 JSON 格式输出结果")
	cmd.Flags().StringVar(&opts.hostsFile, "hosts-file", "", "指定 hosts 文件路径（默认 /etc/hosts）")
	cmd.Flags().IntVar(&opts.probePort, "probe-port", ghfastDefaultProbePort, "TCP 测速端口")
	_ = cmd.Flags().MarkHidden("hosts-file")
	_ = cmd.Flags().MarkHidden("probe-port")
	return cmd
}

func newGhfastHostsCleanCmd() *cobra.Command {
	var (
		dryRun    bool
		jsonOut   bool
		hostsFile string
	)
	cmd := &cobra.Command{
		Use:   "clean",
		Short: "清除 /etc/hosts 中的受管区块并刷新 DNS 缓存",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runGhfastHostsClean(cmd, hostsFile, dryRun, jsonOut)
		},
	}
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "仅预览清理结果，不修改文件")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "以 JSON 格式输出结果")
	cmd.Flags().StringVar(&hostsFile, "hosts-file", "", "指定 hosts 文件路径（默认 /etc/hosts）")
	_ = cmd.Flags().MarkHidden("hosts-file")
	return cmd
}

func bindGhfastUpdateFlags(cmd *cobra.Command, opts *ghfastHostsRuntimeOpts) {
	cmd.Flags().BoolVar(&opts.dryRun, "dry-run", false, "仅预览将写入的受管区块，不修改文件（免 sudo）")
	cmd.Flags().BoolVar(&opts.noTest, "no-test", false, "跳过 TCP 测速，按源顺序直接选取 IP")
	cmd.Flags().StringSliceVar(&opts.sources, "source", nil, "临时指定 Hosts 源 URL（可重复传入）")
	cmd.Flags().DurationVar(&opts.timeout, "timeout", 0, "单次拉取与测速超时时间（默认 3s）")
	cmd.Flags().BoolVar(&opts.jsonOut, "json", false, "以 JSON 格式输出结果")
	cmd.Flags().StringVar(&opts.hostsFile, "hosts-file", "", "指定 hosts 文件路径（默认 /etc/hosts）")
	cmd.Flags().IntVar(&opts.probePort, "probe-port", ghfastDefaultProbePort, "TCP 测速端口")
	_ = cmd.Flags().MarkHidden("hosts-file")
	_ = cmd.Flags().MarkHidden("probe-port")
}

func loadGhfastConfig() (ghfastConfig, error) {
	var cfg ghfastConfig
	if err := config.LoadSection("ghfast", &cfg); err != nil {
		return ghfastConfig{}, err
	}
	return cfg, nil
}

func resolveGhfastSettings(cfg ghfastConfig, hostsFileFlag string, sourcesFlag []string, timeoutFlag time.Duration) (hostsFile string, sources []string, timeout time.Duration, staleDays int, err error) {
	hostsFile = strings.TrimSpace(hostsFileFlag)
	if hostsFile == "" {
		hostsFile = strings.TrimSpace(cfg.Hosts.HostsFile)
	}
	if hostsFile == "" {
		hostsFile = ghfastDefaultHostsFile
	}

	if len(sourcesFlag) > 0 {
		for _, s := range sourcesFlag {
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				sources = append(sources, trimmed)
			}
		}
	} else if len(cfg.Hosts.Sources) > 0 {
		for _, s := range cfg.Hosts.Sources {
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				sources = append(sources, trimmed)
			}
		}
	}
	if len(sources) == 0 {
		sources = append([]string(nil), defaultGhfastHostsSources...)
	}

	timeout = timeoutFlag
	if timeout <= 0 && strings.TrimSpace(cfg.Hosts.Timeout) != "" {
		d, parseErr := time.ParseDuration(strings.TrimSpace(cfg.Hosts.Timeout))
		if parseErr != nil || d <= 0 {
			return "", nil, 0, 0, fmt.Errorf("配置项 ghfast.hosts.timeout 无效: %q", cfg.Hosts.Timeout)
		}
		timeout = d
	}
	if timeout <= 0 {
		timeout = ghfastDefaultTimeout
	}

	staleDays = cfg.Hosts.StaleDays
	if staleDays <= 0 {
		staleDays = ghfastDefaultStaleDays
	}
	return hostsFile, sources, timeout, staleDays, nil
}

func runGhfastStatus(cmd *cobra.Command, hostsFileFlag string, jsonOut bool) error {
	cfg, err := loadGhfastConfig()
	if err != nil {
		return err
	}
	hostsFile, _, _, staleDays, err := resolveGhfastSettings(cfg, hostsFileFlag, nil, 0)
	if err != nil {
		return err
	}

	raw, err := os.ReadFile(hostsFile)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("读取 %s 失败: %w", hostsFile, err)
	}

	block, err := parseManagedHostsBlock(string(raw))
	if err != nil {
		return fmt.Errorf("解析 %s 受管区块失败: %w", hostsFile, err)
	}

	st := ghfastHostsStatus{
		Enabled:   block.Found,
		HostsFile: hostsFile,
		Entries:   len(block.Entries),
		StaleDays: staleDays,
		Items:     block.Entries,
	}
	if block.Found && !block.UpdatedAt.IsZero() {
		st.UpdatedAt = block.UpdatedAt.Format(time.RFC3339)
		age := time.Since(block.UpdatedAt)
		if age < 0 {
			age = 0
		}
		st.AgeDays = int(age / (24 * time.Hour))
		st.Stale = st.AgeDays >= staleDays
	}

	report := ghfastStatusReport{Hosts: st}
	if jsonOut {
		return writeGhfastJSON(cmd.OutOrStdout(), report)
	}

	out := cmd.OutOrStdout()
	fmt.Fprintln(out, "GitHub 访问加速状态")
	if !st.Enabled {
		fmt.Fprintf(out, "  Hosts 优选: 未启用（文件: %s）\n", st.HostsFile)
		fmt.Fprintln(out, "  提示: 执行 `ghfast hosts update` 拉取并测速写入最新 GitHub Hosts")
		return nil
	}

	fmt.Fprintf(out, "  Hosts 优选: 已启用（%d 条映射，文件: %s）\n", st.Entries, st.HostsFile)
	if !block.UpdatedAt.IsZero() {
		fmt.Fprintf(out, "  上次更新:   %s（距今 %d 天）\n", block.UpdatedAt.Local().Format("2006-01-02 15:04:05"), st.AgeDays)
		if st.Stale {
			fmt.Fprintf(out, "  提醒:       已超过 %d 天未更新，建议执行 `ghfast hosts update` 刷新\n", st.StaleDays)
		}
	}
	return nil
}

func runGhfastHostsUpdate(cmd *cobra.Command, opts *ghfastHostsRuntimeOpts) error {
	cfg, err := loadGhfastConfig()
	if err != nil {
		return err
	}
	hostsFile, sources, timeout, _, err := resolveGhfastSettings(cfg, opts.hostsFile, opts.sources, opts.timeout)
	if err != nil {
		return err
	}
	probePort := opts.probePort
	if probePort <= 0 || probePort > 65535 {
		return fmt.Errorf("无效的测速端口: %d", probePort)
	}

	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}

	sourceResults, candidates := fetchAllHostsSources(ctx, sources, timeout)
	if len(candidates) == 0 {
		var details []string
		for _, r := range sourceResults {
			if r.Error != "" {
				details = append(details, fmt.Sprintf("  - %s: %s", r.URL, r.Error))
			} else {
				details = append(details, fmt.Sprintf("  - %s: 未解析到有效 hosts 条目", r.URL))
			}
		}
		return fmt.Errorf("所有 Hosts 源均拉取失败或无有效条目:\n%s\n提示: 可通过 `gbin config edit ghfast` 配置自定义源", strings.Join(details, "\n"))
	}

	var selected, skipped []ghfastHostResult
	if opts.noTest {
		selected = selectWithoutProbe(candidates)
	} else {
		selected, skipped = probeAndSelectHosts(ctx, candidates, probePort, timeout)
	}

	if len(selected) == 0 {
		return fmt.Errorf("测速完成，但所有 %d 个域名的候选 IP 均不可达（超时 %s），未修改 %s", len(skipped), timeout, hostsFile)
	}

	now := time.Now().Round(time.Second)
	entries := make([]ghfastHostsEntry, 0, len(selected))
	for _, item := range selected {
		entries = append(entries, ghfastHostsEntry{Host: item.Host, IP: item.IP})
	}
	blockText := renderManagedHostsBlock(entries, now)

	report := ghfastUpdateReport{
		HostsFile: hostsFile,
		DryRun:    opts.dryRun,
		Tested:    !opts.noTest,
		UpdatedAt: now.Format(time.RFC3339),
		Sources:   sourceResults,
		Selected:  selected,
		Skipped:   skipped,
	}

	if opts.dryRun {
		report.Preview = blockText
		if opts.jsonOut {
			return writeGhfastJSON(cmd.OutOrStdout(), report)
		}
		printGhfastUpdateReport(cmd.OutOrStdout(), report, cmd.Name() == "test")
		return nil
	}

	existingBytes, err := os.ReadFile(hostsFile)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("读取 %s 失败: %w", hostsFile, err)
	}
	updatedContent, err := upsertManagedHostsBlock(string(existingBytes), blockText)
	if err != nil {
		return fmt.Errorf("更新 %s 受管区块失败: %w", hostsFile, err)
	}

	usedSudo, err := writeHostsFile(hostsFile, []byte(updatedContent))
	if err != nil {
		return err
	}

	if hostsFile == ghfastDefaultHostsFile {
		flushed, note := flushSystemDNSCache(usedSudo)
		report.DNSFlushed = flushed
		report.DNSNote = note
	}

	if opts.jsonOut {
		return writeGhfastJSON(cmd.OutOrStdout(), report)
	}
	printGhfastUpdateReport(cmd.OutOrStdout(), report, false)
	return nil
}

func runGhfastHostsClean(cmd *cobra.Command, hostsFileFlag string, dryRun, jsonOut bool) error {
	cfg, err := loadGhfastConfig()
	if err != nil {
		return err
	}
	hostsFile, _, _, _, err := resolveGhfastSettings(cfg, hostsFileFlag, nil, 0)
	if err != nil {
		return err
	}

	existingBytes, err := os.ReadFile(hostsFile)
	if err != nil {
		if os.IsNotExist(err) {
			report := ghfastCleanReport{HostsFile: hostsFile, DryRun: dryRun, Removed: false}
			if jsonOut {
				return writeGhfastJSON(cmd.OutOrStdout(), report)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "未找到 %s，无需清理。\n", hostsFile)
			return nil
		}
		return fmt.Errorf("读取 %s 失败: %w", hostsFile, err)
	}

	block, err := parseManagedHostsBlock(string(existingBytes))
	if err != nil {
		return fmt.Errorf("解析 %s 受管区块失败: %w", hostsFile, err)
	}

	report := ghfastCleanReport{
		HostsFile: hostsFile,
		DryRun:    dryRun,
		Removed:   block.Found,
		Entries:   len(block.Entries),
	}

	if !block.Found {
		if jsonOut {
			return writeGhfastJSON(cmd.OutOrStdout(), report)
		}
		fmt.Fprintf(cmd.OutOrStdout(), "未检测到 gbin 管理的 GitHub Hosts 区块（%s），无需清理。\n", hostsFile)
		return nil
	}

	if dryRun {
		if jsonOut {
			return writeGhfastJSON(cmd.OutOrStdout(), report)
		}
		fmt.Fprintf(cmd.OutOrStdout(), "[dry-run] 将从 %s 移除 %d 条受管 GitHub Hosts 映射。\n", hostsFile, report.Entries)
		return nil
	}

	cleaned, err := removeManagedHostsBlock(string(existingBytes))
	if err != nil {
		return err
	}

	usedSudo, err := writeHostsFile(hostsFile, []byte(cleaned))
	if err != nil {
		return err
	}

	if hostsFile == ghfastDefaultHostsFile {
		flushed, note := flushSystemDNSCache(usedSudo)
		report.DNSFlushed = flushed
		report.DNSNote = note
	}

	if jsonOut {
		return writeGhfastJSON(cmd.OutOrStdout(), report)
	}
	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "已从 %s 清除 %d 条受管 GitHub Hosts 映射。\n", hostsFile, report.Entries)
	if report.DNSNote != "" {
		fmt.Fprintf(out, "DNS 缓存: %s\n", report.DNSNote)
	}
	return nil
}

func fetchAllHostsSources(ctx context.Context, sources []string, timeout time.Duration) ([]ghfastSourceResult, map[string][]string) {
	results := make([]ghfastSourceResult, len(sources))
	parsedList := make([][]ghfastHostsEntry, len(sources))

	client := &http.Client{Timeout: timeout}
	var wg sync.WaitGroup
	for i, src := range sources {
		wg.Add(1)
		go func(idx int, rawURL string) {
			defer wg.Done()
			entries, err := fetchOneHostsSource(ctx, client, rawURL)
			res := ghfastSourceResult{URL: rawURL}
			if err != nil {
				res.Error = err.Error()
			} else {
				res.OK = true
				res.Entries = len(entries)
				parsedList[idx] = entries
			}
			results[idx] = res
		}(i, src)
	}
	wg.Wait()

	// 按配置/内置源顺序合并并去重，确保 --no-test 或延迟相同时优先级可预期。
	candidates := make(map[string][]string)
	seen := make(map[string]map[string]struct{})
	for _, entries := range parsedList {
		for _, e := range entries {
			if _, ok := seen[e.Host]; !ok {
				seen[e.Host] = make(map[string]struct{})
			}
			if _, dup := seen[e.Host][e.IP]; dup {
				continue
			}
			seen[e.Host][e.IP] = struct{}{}
			candidates[e.Host] = append(candidates[e.Host], e.IP)
		}
	}
	return results, candidates
}

func fetchOneHostsSource(ctx context.Context, client *http.Client, rawURL string) ([]ghfastHostsEntry, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "gbin-ghfast/1.0")

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, ghfastMaxSourceBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > ghfastMaxSourceBytes {
		return nil, fmt.Errorf("响应体超过 %d 字节限制", ghfastMaxSourceBytes)
	}
	return parseHostsEntries(string(body)), nil
}

func parseHostsEntries(text string) []ghfastHostsEntry {
	var out []ghfastHostsEntry
	scanner := bufio.NewScanner(strings.NewReader(text))
	for scanner.Scan() {
		line := scanner.Text()
		if idx := strings.IndexByte(line, '#'); idx >= 0 {
			line = line[:idx]
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		addr, err := netip.ParseAddr(fields[0])
		if err != nil || !addr.IsValid() || addr.IsUnspecified() {
			continue
		}
		ip := addr.String()
		for _, rawHost := range fields[1:] {
			host := strings.ToLower(strings.TrimSuffix(rawHost, "."))
			if !isValidHostname(host) {
				continue
			}
			out = append(out, ghfastHostsEntry{Host: host, IP: ip})
		}
	}
	return out
}

func isValidHostname(host string) bool {
	if len(host) == 0 || len(host) > 253 {
		return false
	}
	if strings.HasPrefix(host, ".") || strings.HasSuffix(host, ".") || strings.Contains(host, "..") {
		return false
	}
	for i := 0; i < len(host); i++ {
		c := host[i]
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		if !isLower && !isDigit && c != '.' && c != '-' {
			return false
		}
	}
	return true
}

func selectWithoutProbe(candidates map[string][]string) []ghfastHostResult {
	hosts := sortedKeys(candidates)
	selected := make([]ghfastHostResult, 0, len(hosts))
	for _, host := range hosts {
		ips := candidates[host]
		if len(ips) == 0 {
			continue
		}
		selected = append(selected, ghfastHostResult{
			Host:       host,
			IP:         ips[0],
			Candidates: len(ips),
			Status:     "not_tested",
		})
	}
	return selected
}

type ipProbeResult struct {
	ok      bool
	latency time.Duration
}

func probeAndSelectHosts(ctx context.Context, candidates map[string][]string, port int, timeout time.Duration) (selected, skipped []ghfastHostResult) {
	uniqueIPSet := make(map[string]struct{})
	for _, ips := range candidates {
		for _, ip := range ips {
			uniqueIPSet[ip] = struct{}{}
		}
	}
	uniqueIPs := make([]string, 0, len(uniqueIPSet))
	for ip := range uniqueIPSet {
		uniqueIPs = append(uniqueIPs, ip)
	}

	probeResults := make(map[string]ipProbeResult, len(uniqueIPs))
	var mu sync.Mutex
	sem := make(chan struct{}, ghfastMaxConcurrency)
	var wg sync.WaitGroup
	portStr := strconv.Itoa(port)

	for _, ip := range uniqueIPs {
		wg.Add(1)
		go func(targetIP string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			dialer := &net.Dialer{Timeout: timeout}
			start := time.Now()
			conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(targetIP, portStr))
			elapsed := time.Since(start)
			if err == nil {
				_ = conn.Close()
			}
			mu.Lock()
			probeResults[targetIP] = ipProbeResult{
				ok:      err == nil,
				latency: elapsed,
			}
			mu.Unlock()
		}(ip)
	}
	wg.Wait()

	hosts := sortedKeys(candidates)
	for _, host := range hosts {
		ips := candidates[host]
		var bestIP string
		var bestLatency time.Duration
		found := false
		for _, ip := range ips {
			res := probeResults[ip]
			if !res.ok {
				continue
			}
			if !found || res.latency < bestLatency {
				bestIP = ip
				bestLatency = res.latency
				found = true
			}
		}
		if found {
			selected = append(selected, ghfastHostResult{
				Host:       host,
				IP:         bestIP,
				LatencyMS:  float64(bestLatency.Microseconds()) / 1000.0,
				Candidates: len(ips),
				Status:     "selected",
			})
		} else {
			skipped = append(skipped, ghfastHostResult{
				Host:       host,
				Candidates: len(ips),
				Status:     "skipped",
			})
		}
	}
	return selected, skipped
}

func sortedKeys(m map[string][]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func renderManagedHostsBlock(entries []ghfastHostsEntry, updatedAt time.Time) string {
	var b strings.Builder
	b.WriteString(ghfastBlockBegin)
	b.WriteByte('\n')
	b.WriteString(ghfastUpdatedKey)
	b.WriteByte(' ')
	b.WriteString(updatedAt.Format(time.RFC3339))
	b.WriteByte('\n')
	b.WriteString("# managed by gbin ghfast; do not edit inside this block\n")

	maxIPLen := 0
	for _, e := range entries {
		if len(e.IP) > maxIPLen {
			maxIPLen = len(e.IP)
		}
	}
	if maxIPLen < 15 {
		maxIPLen = 15
	}
	for _, e := range entries {
		fmt.Fprintf(&b, "%-*s %s\n", maxIPLen, e.IP, e.Host)
	}
	b.WriteString(ghfastBlockEnd)
	b.WriteByte('\n')
	return b.String()
}

func parseManagedHostsBlock(content string) (ghfastManagedBlock, error) {
	normalized := strings.ReplaceAll(content, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")

	startIdx := -1
	endIdx := -1
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == ghfastBlockBegin {
			if startIdx >= 0 {
				return ghfastManagedBlock{}, errors.New("检测到重复的起始标记")
			}
			startIdx = i
		} else if trimmed == ghfastBlockEnd {
			if startIdx < 0 {
				return ghfastManagedBlock{}, errors.New("检测到缺少起始标记的结束标记")
			}
			endIdx = i
			break
		}
	}

	if startIdx < 0 && endIdx < 0 {
		return ghfastManagedBlock{Found: false}, nil
	}
	if startIdx >= 0 && endIdx < 0 {
		return ghfastManagedBlock{}, errors.New("受管区块缺少结束标记，请检查 hosts 文件")
	}

	block := ghfastManagedBlock{
		Found:     true,
		StartLine: startIdx,
		EndLine:   endIdx,
	}
	inner := strings.Join(lines[startIdx+1:endIdx], "\n")
	for _, line := range lines[startIdx+1 : endIdx] {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, ghfastUpdatedKey) {
			val := strings.TrimSpace(strings.TrimPrefix(trimmed, ghfastUpdatedKey))
			if ts, err := time.Parse(time.RFC3339, val); err == nil {
				block.UpdatedAt = ts
			}
		}
	}
	block.Entries = parseHostsEntries(inner)
	return block, nil
}

func upsertManagedHostsBlock(existing, blockText string) (string, error) {
	block, err := parseManagedHostsBlock(existing)
	if err != nil {
		return "", err
	}

	cleanBlock := strings.TrimRight(blockText, "\n")
	if !block.Found {
		trimmed := strings.TrimRight(strings.ReplaceAll(existing, "\r\n", "\n"), "\n")
		if trimmed == "" {
			return cleanBlock + "\n", nil
		}
		return trimmed + "\n\n" + cleanBlock + "\n", nil
	}

	normalized := strings.ReplaceAll(existing, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")
	var out []string
	out = append(out, lines[:block.StartLine]...)
	out = append(out, strings.Split(cleanBlock, "\n")...)
	if block.EndLine+1 < len(lines) {
		out = append(out, lines[block.EndLine+1:]...)
	}
	result := strings.TrimRight(strings.Join(out, "\n"), "\n")
	return result + "\n", nil
}

func removeManagedHostsBlock(existing string) (string, error) {
	block, err := parseManagedHostsBlock(existing)
	if err != nil {
		return "", err
	}
	if !block.Found {
		return existing, nil
	}

	normalized := strings.ReplaceAll(existing, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")
	before := lines[:block.StartLine]
	var after []string
	if block.EndLine+1 < len(lines) {
		after = lines[block.EndLine+1:]
	}

	// 去掉区块前后多余的空白行，避免清理后留下连续空行。
	for len(before) > 0 && strings.TrimSpace(before[len(before)-1]) == "" {
		before = before[:len(before)-1]
	}
	for len(after) > 0 && strings.TrimSpace(after[0]) == "" {
		after = after[1:]
	}

	var out []string
	out = append(out, before...)
	if len(before) > 0 && len(after) > 0 {
		out = append(out, "")
	}
	out = append(out, after...)

	result := strings.TrimRight(strings.Join(out, "\n"), "\n")
	if result == "" {
		return "", nil
	}
	return result + "\n", nil
}

func writeHostsFile(path string, data []byte) (usedSudo bool, err error) {
	mode := os.FileMode(0o644)
	if info, statErr := os.Stat(path); statErr == nil {
		mode = info.Mode().Perm()
	}

	// 非系统默认 /etc/hosts 优先原子写；/etc/hosts 直接尝试原地覆写以兼容容器 bind-mount。
	if path != ghfastDefaultHostsFile {
		err = fsutil.Write(path, data, mode)
	} else {
		err = os.WriteFile(path, data, mode)
	}
	if err == nil {
		return false, nil
	}
	if !os.IsPermission(err) {
		return false, fmt.Errorf("写入 %s 失败: %w", path, err)
	}

	if _, lookErr := exec.LookPath("sudo"); lookErr != nil {
		return false, fmt.Errorf("写入 %s 权限不足，且未找到 sudo 命令: %w", path, err)
	}

	// 先单独执行 sudo -v 走交互式鉴权，避免后续写入 stdin 与密码提示冲突。
	validate := exec.Command("sudo", "-v")
	validate.Stdin = os.Stdin
	validate.Stdout = os.Stdout
	validate.Stderr = os.Stderr
	if vErr := validate.Run(); vErr != nil {
		return true, fmt.Errorf("sudo 鉴权失败，未能写入 %s: %w", path, vErr)
	}

	writeCmd := exec.Command("sudo", "sh", "-c", `cat > "$1"`, "_", path)
	writeCmd.Stdin = bytes.NewReader(data)
	writeCmd.Stderr = os.Stderr
	if wErr := writeCmd.Run(); wErr != nil {
		return true, fmt.Errorf("通过 sudo 写入 %s 失败: %w", path, wErr)
	}
	return true, nil
}

func flushSystemDNSCache(useSudo bool) (bool, string) {
	switch runtime.GOOS {
	case "darwin":
		_ = exec.Command("dscacheutil", "-flushcache").Run()
		var cmd *exec.Cmd
		if useSudo {
			cmd = exec.Command("sudo", "killall", "-HUP", "mDNSResponder")
		} else {
			cmd = exec.Command("killall", "-HUP", "mDNSResponder")
		}
		if err := cmd.Run(); err != nil {
			return false, fmt.Sprintf("刷新 macOS DNS 缓存失败（%v），可手动执行 sudo killall -HUP mDNSResponder", err)
		}
		return true, "已刷新 macOS DNS 缓存"

	case "linux":
		candidates := [][]string{
			{"resolvectl", "flush-caches"},
			{"systemd-resolve", "--flush-caches"},
			{"nscd", "-i", "hosts"},
		}
		for _, argv := range candidates {
			if _, err := exec.LookPath(argv[0]); err != nil {
				continue
			}
			var cmd *exec.Cmd
			if useSudo {
				cmd = exec.Command("sudo", argv...)
			} else {
				cmd = exec.Command(argv[0], argv[1:]...)
			}
			if err := cmd.Run(); err != nil {
				return false, fmt.Sprintf("执行 %s 刷新 DNS 缓存失败（%v）", strings.Join(argv, " "), err)
			}
			return true, fmt.Sprintf("已通过 %s 刷新 DNS 缓存", argv[0])
		}
		return false, "未检测到 systemd-resolved/nscd，无需手动刷新（Hosts 已生效）"

	default:
		return false, ""
	}
}

func printGhfastUpdateReport(w io.Writer, report ghfastUpdateReport, testOnly bool) {
	okSources := 0
	for _, s := range report.Sources {
		if s.OK {
			okSources++
		}
	}
	fmt.Fprintf(w, "数据源: %d/%d 成功\n", okSources, len(report.Sources))
	for _, s := range report.Sources {
		if s.OK {
			fmt.Fprintf(w, "  [OK]   %s (%d 条)\n", s.URL, s.Entries)
		} else {
			fmt.Fprintf(w, "  [FAIL] %s (%s)\n", s.URL, s.Error)
		}
	}

	fmt.Fprintln(w)
	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	if report.Tested {
		fmt.Fprintln(tw, "域名\t优选 IP\t延迟\t候选数")
		for _, item := range report.Selected {
			fmt.Fprintf(tw, "%s\t%s\t%.1fms\t%d\n", item.Host, item.IP, item.LatencyMS, item.Candidates)
		}
	} else {
		fmt.Fprintln(tw, "域名\t选用 IP\t候选数")
		for _, item := range report.Selected {
			fmt.Fprintf(tw, "%s\t%s\t%d\n", item.Host, item.IP, item.Candidates)
		}
	}
	_ = tw.Flush()

	if len(report.Skipped) > 0 {
		names := make([]string, 0, len(report.Skipped))
		for _, item := range report.Skipped {
			names = append(names, item.Host)
		}
		fmt.Fprintf(w, "\n已跳过 %d 个不可达域名: %s\n", len(report.Skipped), strings.Join(names, ", "))
	}

	fmt.Fprintln(w)
	switch {
	case testOnly:
		fmt.Fprintf(w, "测速完成：可用 %d 个域名，跳过 %d 个不可达域名（未修改 %s）。\n", len(report.Selected), len(report.Skipped), report.HostsFile)
	case report.DryRun:
		fmt.Fprintf(w, "[dry-run] 预览将写入 %s 的受管区块（共 %d 条）：\n\n%s", report.HostsFile, len(report.Selected), report.Preview)
	default:
		fmt.Fprintf(w, "已更新 %s（共 %d 条受管映射）。\n", report.HostsFile, len(report.Selected))
		if report.DNSNote != "" {
			fmt.Fprintf(w, "DNS 缓存: %s\n", report.DNSNote)
		}
	}
}

func writeGhfastJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}
