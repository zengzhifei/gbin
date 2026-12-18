package commands

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"text/tabwriter"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"github.com/zengzhifei/gbin/internal/daemon"
	"github.com/zengzhifei/gbin/internal/registry"
)

func init() {
	registry.Register(registry.Spec{New: NewAiusage})
}

const (
	aiusageBySession = "session"
	aiusageByDay     = "day"
	aiusageByModel   = "model"
	aiusageByProject = "project"

	aiusageUnassignedProject = "(未关联项目)"
	aiusageDefaultHost       = "127.0.0.1"
	aiusageDefaultPort       = 8910
)

var aiusageDaemonEnv = daemon.EnvKeys{
	Prefix:      "GBIN_AIUSAGE_",
	DaemonChild: "GBIN_AIUSAGE_DAEMON_CHILD",
	ReadyFile:   "GBIN_AIUSAGE_READY_FILE",
	LogFile:     "GBIN_AIUSAGE_LOG_FILE",
}

type aiusageInstance struct {
	Service   string    `json:"service,omitempty"`
	Provider  string    `json:"provider"`
	PID       int       `json:"pid"`
	Host      string    `json:"host"`
	Port      int       `json:"port"`
	URL       string    `json:"url"`
	Detail    string    `json:"detail,omitempty"`
	DataDir   string    `json:"data_dir"`
	Daemon    bool      `json:"daemon"`
	LogFile   string    `json:"log_file,omitempty"`
	StartedAt time.Time `json:"started_at"`
}

type aiusageOptions struct {
	by      string
	top     int
	days    int
	model   string
	project string
	id      string
	flat    bool
	jsonOut bool
	dataDir string
	web     bool
	daemon  bool
	status  bool
	stop    bool
	host    string
	port    int
	noOpen  bool
}

type aiusageNameCount struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}

type aiusageMetrics struct {
	Steps         int     `json:"steps"`
	UncachedInput int64   `json:"uncached_input"`
	CacheRead     int64   `json:"cache_read"`
	TotalInput    int64   `json:"total_input"`
	Output        int64   `json:"output"`
	TotalTokens   int64   `json:"total_tokens"`
	CacheHitRate  float64 `json:"cache_hit_rate"`
}

type aiusageStep struct {
	SessionID     string             `json:"session_id"`
	IsSubagent    bool               `json:"is_subagent"`
	StepIndex     int                `json:"step_index"`
	Type          string             `json:"type"`
	Status        string             `json:"status"`
	Model         string             `json:"model"`
	CreatedAt     time.Time          `json:"created_at"`
	UncachedInput int64              `json:"uncached_input"`
	CacheRead     int64              `json:"cache_read"`
	TotalInput    int64              `json:"total_input"`
	Output        int64              `json:"output"`
	TotalTokens   int64              `json:"total_tokens"`
	CacheHitRate  float64            `json:"cache_hit_rate"`
	ToolCalls     int                `json:"tool_calls"`
	Tools         []aiusageNameCount `json:"tools,omitempty"`
	MCPs          []aiusageNameCount `json:"mcps,omitempty"`
	Skills        []aiusageNameCount `json:"skills,omitempty"`
}

type aiusageRawSession struct {
	ID           string
	ParentID     string
	Title        string
	FallbackDesc string
	Projects     []string
	ProjectPaths []string
	LastModified time.Time
	Steps        []aiusageStep
}

type aiusageSubagent struct {
	ID           string         `json:"id"`
	Title        string         `json:"title,omitempty"`
	LastActivity time.Time      `json:"last_activity,omitempty"`
	Metrics      aiusageMetrics `json:"metrics"`
}

type aiusageSession struct {
	ID            string             `json:"id"`
	ParentID      string             `json:"parent_id,omitempty"`
	Title         string             `json:"title"`
	Projects      []string           `json:"projects,omitempty"`
	ProjectPaths  []string           `json:"project_paths,omitempty"`
	LastActivity  time.Time          `json:"last_activity"`
	Models        []string           `json:"models,omitempty"`
	SubagentCount int                `json:"subagent_count"`
	Subagents     []aiusageSubagent  `json:"subagents,omitempty"`
	MCPs          []aiusageNameCount `json:"mcps,omitempty"`
	Skills        []aiusageNameCount `json:"skills,omitempty"`
	Metrics       aiusageMetrics     `json:"metrics"`
	Steps         []aiusageStep      `json:"steps,omitempty"`
}

type aiusageGroup struct {
	Key          string         `json:"key"`
	SessionCount int            `json:"session_count"`
	Metrics      aiusageMetrics `json:"metrics"`
}

type aiusageSummary struct {
	SessionCount  int            `json:"session_count"`
	SubagentCount int            `json:"subagent_count"`
	Metrics       aiusageMetrics `json:"metrics"`
}

type aiusageReport struct {
	Provider    string           `json:"provider"`
	DataDir     string           `json:"data_dir"`
	GeneratedAt time.Time        `json:"generated_at"`
	Flat        bool             `json:"flat"`
	By          string           `json:"by"`
	Summary     aiusageSummary   `json:"summary"`
	Sessions    []aiusageSession `json:"sessions,omitempty"`
	Groups      []aiusageGroup   `json:"groups,omitempty"`
	ByDay       []aiusageGroup   `json:"by_day,omitempty"`
	ByModel     []aiusageGroup   `json:"by_model,omitempty"`
	ByProject   []aiusageGroup   `json:"by_project,omitempty"`
	Models      []string         `json:"models,omitempty"`
	Projects    []string         `json:"projects,omitempty"`
}

type aiusageProvider interface {
	Name() string
	Description() string
	DefaultDataDir() (string, error)
	Load(dataDir string) ([]aiusageRawSession, error)
}

var aiusageProviders = map[string]aiusageProvider{
	"agy":   agyUsageProvider{},
	"codex": codexUsageProvider{},
}

func availableAiusageProviders() []string {
	names := make([]string, 0, len(aiusageProviders))
	for name := range aiusageProviders {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// NewAiusage 定义通用 AI Token 用量与缓存命中率统计命令。
func NewAiusage() *cobra.Command {
	opts := aiusageOptions{
		by:   aiusageBySession,
		top:  20,
		host: aiusageDefaultHost,
		port: aiusageDefaultPort,
	}

	cmd := &cobra.Command{
		Use:   "aiusage <provider>",
		Short: "统计 AI 工具会话的 Token 用量与缓存命中率（支持终端查看与网页仪表盘）",
		Long: "读取本机 AI 工具的会话记录，统计未命中输入、缓存读取、输出 Token 及缓存命中率。\n" +
			"默认按主会话归并子代理并输出终端报表，支持按天/模型/项目聚合、单会话逐轮下钻及 --web 实时网页仪表盘（顶部支持 Tab 切换不同 provider）。\n" +
			"当前支持的 provider: agy (Antigravity)、codex (Codex 未压缩会话)。",
		Example: "  gbin aiusage agy                      # 查看 Antigravity 最近 20 个会话的 Token 与缓存统计\n" +
			"  gbin aiusage codex                    # 查看 Codex 最近 20 个未压缩会话的 Token 与缓存统计\n" +
			"  gbin aiusage agy --by day             # 按天汇总查看每日 Token 消耗与缓存命中率\n" +
			"  gbin aiusage codex --by model -d 7    # 查看近 7 天 Codex 各模型 Token 分布\n" +
			"  gbin aiusage agy --id d0f87b          # 下钻查看指定会话每一步的缓存波动\n" +
			"  gbin aiusage agy --flat --json        # 拆分展示主会话与子代理并输出 JSON\n" +
			"  gbin aiusage agy --web                # 启动本地实时统计网页仪表盘（顶部支持切换 AGY / CODEX）\n" +
			"  gbin aiusage codex --web              # 启动仪表盘并默认打开 CODEX 标签页\n" +
			"  gbin aiusage agy --daemon             # 后台启动本地实时统计网页仪表盘\n" +
			"  gbin aiusage agy --status             # 查看后台仪表盘运行状态\n" +
			"  gbin aiusage agy --stop               # 停止后台运行的仪表盘",
		Args: func(c *cobra.Command, args []string) error {
			names := strings.Join(availableAiusageProviders(), ", ")
			if len(args) == 0 {
				return fmt.Errorf("请指定 provider（当前可用: %s），例如: gbin aiusage agy", names)
			}
			if len(args) > 1 {
				return fmt.Errorf("最多只能指定 1 个 provider，收到 %d 个参数", len(args))
			}
			return nil
		},
		ValidArgsFunction: func(c *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
			if len(args) > 0 {
				return nil, cobra.ShellCompDirectiveNoFileComp
			}
			var completions []string
			for _, name := range availableAiusageProviders() {
				if strings.HasPrefix(name, strings.ToLower(toComplete)) {
					completions = append(completions, fmt.Sprintf("%s\t%s", name, aiusageProviders[name].Description()))
				}
			}
			return completions, cobra.ShellCompDirectiveNoFileComp
		},
		RunE: func(c *cobra.Command, args []string) error {
			providerName := strings.ToLower(strings.TrimSpace(args[0]))
			provider, ok := aiusageProviders[providerName]
			if !ok {
				return fmt.Errorf("不支持的 provider %q（当前可用: %s）", args[0], strings.Join(availableAiusageProviders(), ", "))
			}

			if err := validateAiusageOptions(&opts); err != nil {
				return err
			}

			if opts.status {
				return runAiusageStatus(c.OutOrStdout(), provider)
			}
			if opts.stop {
				return runAiusageStop(c.OutOrStdout(), provider)
			}

			dataDir := strings.TrimSpace(opts.dataDir)
			if dataDir == "" {
				var err error
				dataDir, err = provider.DefaultDataDir()
				if err != nil {
					return err
				}
			}

			if opts.daemon && !daemon.IsChild(aiusageDaemonEnv) {
				return runAiusageDaemon(c, provider, dataDir, opts)
			}
			if opts.web {
				return runAiusageWeb(c, provider, dataDir, opts)
			}

			rawSessions, err := provider.Load(dataDir)
			if err != nil {
				return err
			}

			if opts.id != "" {
				session, err := buildAiusageSessionDetail(rawSessions, opts, time.Now())
				if err != nil {
					return err
				}
				if opts.jsonOut {
					return writeAiusageJSON(c.OutOrStdout(), session)
				}
				return printAiusageSessionDetail(c.OutOrStdout(), provider.Name(), dataDir, session)
			}

			report := buildAiusageReport(provider.Name(), dataDir, rawSessions, opts, time.Now())
			if opts.jsonOut {
				return writeAiusageJSON(c.OutOrStdout(), report)
			}
			return printAiusageReport(c.OutOrStdout(), report, opts.top)
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&opts.by, "by", aiusageBySession, "聚合维度：session|day|model|project")
	flags.IntVarP(&opts.top, "top", "n", 20, "展示条数上限（0 表示全部）")
	flags.IntVarP(&opts.days, "days", "d", 0, "仅统计最近 N 天（0 表示全部）")
	flags.StringVar(&opts.model, "model", "", "按模型名称关键词过滤（不区分大小写）")
	flags.StringVar(&opts.project, "project", "", "按项目名称或路径关键词过滤（不区分大小写）")
	flags.StringVar(&opts.id, "id", "", "查看指定会话（支持 ID 前缀匹配）的逐轮步进明细")
	flags.BoolVar(&opts.flat, "flat", false, "不归并子代理，平铺展示所有会话")
	flags.BoolVar(&opts.jsonOut, "json", false, "以 JSON 格式输出结果")
	flags.StringVar(&opts.dataDir, "data-dir", "", "覆盖默认数据目录路径")
	flags.BoolVar(&opts.web, "web", false, "启动本地实时统计网页仪表盘")
	flags.BoolVar(&opts.daemon, "daemon", false, "后台启动本地实时统计网页仪表盘（自动启用 --web，日志写入 ~/.gbin/state/daemons/aiusage/）")
	flags.BoolVar(&opts.status, "status", false, "查看当前 provider 运行中的网页仪表盘状态")
	flags.BoolVar(&opts.stop, "stop", false, "停止当前 provider 运行中的网页仪表盘")
	flags.StringVar(&opts.host, "host", aiusageDefaultHost, "Web 仪表盘监听地址")
	flags.IntVar(&opts.port, "port", aiusageDefaultPort, "Web 仪表盘监听端口")
	flags.BoolVar(&opts.noOpen, "no-open", false, "启动 Web 仪表盘时不自动打开浏览器")

	return cmd
}

func validateAiusageOptions(opts *aiusageOptions) error {
	opts.by = strings.ToLower(strings.TrimSpace(opts.by))
	switch opts.by {
	case aiusageBySession, aiusageByDay, aiusageByModel, aiusageByProject:
	default:
		return fmt.Errorf("--by 仅支持 session、day、model 或 project，收到 %q", opts.by)
	}
	if opts.top < 0 {
		return fmt.Errorf("--top 不能为负数: %d", opts.top)
	}
	if opts.days < 0 {
		return fmt.Errorf("--days 不能为负数: %d", opts.days)
	}
	if opts.port < 0 || opts.port > 65535 {
		return fmt.Errorf("--port 端口超出有效范围 (0-65535): %d", opts.port)
	}
	controlCount := 0
	if opts.daemon {
		controlCount++
	}
	if opts.status {
		controlCount++
	}
	if opts.stop {
		controlCount++
	}
	if controlCount > 1 {
		return fmt.Errorf("--daemon、--status 与 --stop 不能同时使用")
	}
	if opts.status || opts.stop {
		flagName := "--status"
		if opts.stop {
			flagName = "--stop"
		}
		if opts.web {
			return fmt.Errorf("%s 与 --web 不能同时使用", flagName)
		}
		if opts.jsonOut {
			return fmt.Errorf("%s 与 --json 不能同时使用", flagName)
		}
		if strings.TrimSpace(opts.id) != "" {
			return fmt.Errorf("%s 与 --id 不能同时使用", flagName)
		}
	}
	if opts.daemon {
		opts.web = true
	}
	if opts.web && opts.jsonOut {
		return fmt.Errorf("--web 与 --json 不能同时使用")
	}
	if opts.web && strings.TrimSpace(opts.id) != "" {
		return fmt.Errorf("--web 与 --id 不能同时使用")
	}
	opts.id = strings.TrimSpace(opts.id)
	opts.model = strings.TrimSpace(opts.model)
	opts.project = strings.TrimSpace(opts.project)
	opts.host = strings.TrimSpace(opts.host)
	if opts.host == "" {
		opts.host = aiusageDefaultHost
	}
	return nil
}

// agyUsageProvider 采集 Antigravity 桌面端与 CLI 的本地会话 Token 数据。
type agyUsageProvider struct{}

func (agyUsageProvider) Name() string        { return "agy" }
func (agyUsageProvider) Description() string { return "Antigravity 本地会话用量统计" }

func (agyUsageProvider) DefaultDataDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("获取用户主目录失败: %w", err)
	}
	return filepath.Join(home, ".gemini", "antigravity"), nil
}

type agySummaryRow struct {
	ConversationID       string `json:"conversation_id"`
	Title                string `json:"title"`
	WorkspaceURIs        string `json:"workspace_uris"`
	ParentConversationID string `json:"parent_conversation_id"`
	LastModifiedTime     string `json:"last_modified_time"`
}

func (agyUsageProvider) Load(dataDir string) ([]aiusageRawSession, error) {
	info, err := os.Stat(dataDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("数据目录不存在: %s", dataDir)
		}
		return nil, fmt.Errorf("访问数据目录失败: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("数据路径不是目录: %s", dataDir)
	}

	metaMap := loadAgySummaryDB(filepath.Join(dataDir, "conversation_summaries.db"))
	sessionsByID := make(map[string]*aiusageRawSession)

	for id, row := range metaMap {
		projects, paths := parseAgyWorkspaceURIs(row.WorkspaceURIs)
		sessionsByID[id] = &aiusageRawSession{
			ID:           id,
			ParentID:     strings.TrimSpace(row.ParentConversationID),
			Title:        strings.TrimSpace(row.Title),
			Projects:     projects,
			ProjectPaths: paths,
			LastModified: parseAgyTimestamp(row.LastModifiedTime),
		}
	}

	knownMCPServers := loadAgyKnownMCPServers(dataDir)
	brainDir := filepath.Join(dataDir, "brain")
	entries, err := os.ReadDir(brainDir)
	if err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("读取会话目录失败: %w", err)
	}

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		convID := entry.Name()
		transcriptPath := filepath.Join(brainDir, convID, ".system_generated", "logs", "transcript.jsonl")
		steps, fallbackDesc, lastTS, err := parseAgyTranscript(convID, transcriptPath, knownMCPServers)
		if err != nil {
			continue
		}

		sess, exists := sessionsByID[convID]
		if !exists {
			sess = &aiusageRawSession{ID: convID}
			sessionsByID[convID] = sess
		}
		sess.FallbackDesc = fallbackDesc
		sess.Steps = steps
		if lastTS.After(sess.LastModified) {
			sess.LastModified = lastTS
		}
	}

	out := make([]aiusageRawSession, 0, len(sessionsByID))
	for _, sess := range sessionsByID {
		out = append(out, *sess)
	}
	return out, nil
}

var (
	agySummaryCacheMu sync.RWMutex
	agySummaryCache   = make(map[string]map[string]agySummaryRow)
)

func cloneAgySummaryMap(src map[string]agySummaryRow) map[string]agySummaryRow {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string]agySummaryRow, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func getCachedAgySummaryDB(dbPath string) map[string]agySummaryRow {
	agySummaryCacheMu.RLock()
	defer agySummaryCacheMu.RUnlock()
	if cached := cloneAgySummaryMap(agySummaryCache[dbPath]); cached != nil {
		return cached
	}
	return make(map[string]agySummaryRow)
}

func loadAgySummaryDB(dbPath string) map[string]agySummaryRow {
	if _, err := os.Stat(dbPath); err != nil {
		return make(map[string]agySummaryRow)
	}
	if _, err := exec.LookPath("sqlite3"); err != nil {
		return make(map[string]agySummaryRow)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	query := "SELECT conversation_id, title, workspace_uris, parent_conversation_id, last_modified_time FROM conversation_summaries;"
	cmd := exec.CommandContext(ctx, "sqlite3", "-readonly", "-json", "-cmd", ".timeout 3000", dbPath, query)
	out, err := cmd.Output()
	if err != nil || len(strings.TrimSpace(string(out))) == 0 {
		return getCachedAgySummaryDB(dbPath)
	}

	var rows []agySummaryRow
	if err := json.Unmarshal(out, &rows); err != nil {
		return getCachedAgySummaryDB(dbPath)
	}
	result := make(map[string]agySummaryRow, len(rows))
	for _, row := range rows {
		id := strings.TrimSpace(row.ConversationID)
		if id == "" {
			continue
		}
		result[id] = row
	}
	if len(result) > 0 {
		agySummaryCacheMu.Lock()
		agySummaryCache[dbPath] = cloneAgySummaryMap(result)
		agySummaryCacheMu.Unlock()
	}
	return result
}

func parseAgyWorkspaceURIs(raw string) ([]string, []string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	var uris []string
	if err := json.Unmarshal([]byte(raw), &uris); err != nil {
		return nil, nil
	}

	projectSeen := make(map[string]struct{})
	pathSeen := make(map[string]struct{})
	var projects []string
	var paths []string

	for _, item := range uris {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		decodedPath := item
		if u, err := url.Parse(item); err == nil && u.Scheme == "file" {
			if p, err := url.PathUnescape(u.Path); err == nil && p != "" {
				decodedPath = p
			} else if u.Path != "" {
				decodedPath = u.Path
			}
		}
		decodedPath = strings.TrimRight(decodedPath, "/")
		if decodedPath == "" {
			continue
		}
		if _, ok := pathSeen[decodedPath]; !ok {
			pathSeen[decodedPath] = struct{}{}
			paths = append(paths, decodedPath)
		}
		base := filepath.Base(decodedPath)
		if base != "" && base != "." && base != "/" {
			if _, ok := projectSeen[base]; !ok {
				projectSeen[base] = struct{}{}
				projects = append(projects, base)
			}
		}
	}
	return projects, paths
}

type agyToolCall struct {
	Name string          `json:"name"`
	Args json.RawMessage `json:"args"`
}

type agyTranscriptEntry struct {
	StepIndex       int           `json:"step_index"`
	Source          string        `json:"source"`
	Type            string        `json:"type"`
	Status          string        `json:"status"`
	CreatedAt       string        `json:"created_at"`
	Content         string        `json:"content"`
	Model           string        `json:"model"`
	InputTokens     int64         `json:"input_tokens"`
	CacheReadTokens int64         `json:"cache_read_tokens"`
	OutputTokens    int64         `json:"output_tokens"`
	ToolCalls       []agyToolCall `json:"tool_calls"`
}

func loadAgyKnownMCPServers(dataDir string) []string {
	entries, err := os.ReadDir(filepath.Join(dataDir, "mcp"))
	if err != nil {
		return nil
	}
	var servers []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := strings.TrimSpace(entry.Name())
		if name != "" {
			servers = append(servers, name)
		}
	}
	sort.Slice(servers, func(i, j int) bool {
		if len(servers[i]) != len(servers[j]) {
			return len(servers[i]) > len(servers[j])
		}
		return servers[i] < servers[j]
	})
	return servers
}

func extractJSONStringField(rawArgs json.RawMessage, keys ...string) string {
	trimmed := strings.TrimSpace(string(rawArgs))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(rawArgs, &m); err != nil {
		return ""
	}
	for _, k := range keys {
		rawVal, ok := m[k]
		if !ok {
			continue
		}
		var s string
		if err := json.Unmarshal(rawVal, &s); err != nil {
			continue
		}
		s = strings.TrimSpace(s)
		if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
			var unquoted string
			if err := json.Unmarshal([]byte(s), &unquoted); err == nil {
				s = strings.TrimSpace(unquoted)
			}
		}
		if s != "" {
			return s
		}
	}
	return ""
}

func extractAgyMCPServer(tc agyToolCall, knownServers []string) string {
	switch tc.Name {
	case "call_mcp_tool", "list_resources", "read_resource":
		return extractJSONStringField(tc.Args, "ServerName", "serverName", "server_name")
	}
	if strings.HasPrefix(tc.Name, "mcp_") {
		rest := strings.TrimPrefix(tc.Name, "mcp_")
		for _, srv := range knownServers {
			if strings.HasPrefix(rest, srv+"_") {
				return srv
			}
		}
		if idx := strings.IndexByte(rest, '_'); idx > 0 {
			return rest[:idx]
		}
		return rest
	}
	return ""
}

func extractAgyToolLabel(tc agyToolCall, knownServers []string) string {
	name := strings.TrimSpace(tc.Name)
	if name == "" {
		return ""
	}
	switch name {
	case "call_mcp_tool":
		srv := extractJSONStringField(tc.Args, "ServerName", "serverName", "server_name")
		tool := extractJSONStringField(tc.Args, "ToolName", "toolName", "tool_name")
		if srv != "" && tool != "" {
			return srv + ":" + tool
		}
		if srv != "" {
			return srv + ":call_mcp_tool"
		}
		return "call_mcp_tool"
	case "list_resources", "read_resource":
		srv := extractJSONStringField(tc.Args, "ServerName", "serverName", "server_name")
		if srv != "" {
			return srv + ":" + name
		}
		return name
	}
	if strings.HasPrefix(name, "mcp_") {
		rest := strings.TrimPrefix(name, "mcp_")
		for _, srv := range knownServers {
			if strings.HasPrefix(rest, srv+"_") {
				tool := strings.TrimPrefix(rest, srv+"_")
				if tool != "" {
					return srv + ":" + tool
				}
				return srv
			}
		}
		if idx := strings.IndexByte(rest, '_'); idx > 0 && idx+1 < len(rest) {
			return rest[:idx] + ":" + rest[idx+1:]
		}
		return rest
	}
	return name
}

func extractAgySkillName(tc agyToolCall) string {
	if tc.Name != "read_file" && tc.Name != "view_file" {
		return ""
	}
	rawPath := extractJSONStringField(tc.Args, "Path", "AbsolutePath", "path")
	if rawPath == "" {
		return ""
	}
	norm := strings.ReplaceAll(rawPath, "\\", "/")
	norm = strings.TrimRight(norm, "/")
	if norm == "" {
		return ""
	}
	if !strings.EqualFold(path.Base(norm), "SKILL.md") {
		return ""
	}
	skillName := path.Base(path.Dir(norm))
	if skillName == "" || skillName == "." || skillName == "/" {
		return ""
	}
	return skillName
}

func aggregateNameCounts(counts map[string]int) []aiusageNameCount {
	if len(counts) == 0 {
		return nil
	}
	out := make([]aiusageNameCount, 0, len(counts))
	for name, cnt := range counts {
		if name == "" || cnt <= 0 {
			continue
		}
		out = append(out, aiusageNameCount{Name: name, Count: cnt})
	}
	if len(out) == 0 {
		return nil
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Name < out[j].Name
	})
	return out
}

func parseAgyTranscript(convID, path string, knownMCPServers []string) ([]aiusageStep, string, time.Time, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, "", time.Time{}, err
	}
	defer f.Close()

	reader := bufio.NewReaderSize(f, 64*1024)
	var steps []aiusageStep
	var fallbackDesc string
	var lastTS time.Time

	for {
		line, readErr := reader.ReadBytes('\n')
		trimmed := strings.TrimSpace(string(line))
		if trimmed != "" {
			var entry agyTranscriptEntry
			if err := json.Unmarshal([]byte(trimmed), &entry); err == nil {
				ts := parseAgyTimestamp(entry.CreatedAt)
				if ts.After(lastTS) {
					lastTS = ts
				}
				if fallbackDesc == "" && (entry.Source == "USER" || entry.Type == "USER_INPUT") {
					cleaned := entry.Content
					if idx := strings.Index(cleaned, "<ADDITIONAL_METADATA>"); idx >= 0 {
						cleaned = cleaned[:idx]
					}
					cleaned = strings.ReplaceAll(cleaned, "<USER_REQUEST>", "")
					cleaned = strings.ReplaceAll(cleaned, "</USER_REQUEST>", "")
					fallbackDesc = truncateOneLine(cleaned, 50)
				}
				if entry.InputTokens > 0 || entry.CacheReadTokens > 0 || entry.OutputTokens > 0 {
					modelName := strings.TrimSpace(entry.Model)
					if modelName == "" && entry.Type == "CHECKPOINT" {
						modelName = "(checkpoint)"
					}
					totalInput := entry.InputTokens + entry.CacheReadTokens
					toolCounts := make(map[string]int)
					mcpCounts := make(map[string]int)
					skillCounts := make(map[string]int)
					for _, tc := range entry.ToolCalls {
						if lbl := extractAgyToolLabel(tc, knownMCPServers); lbl != "" {
							toolCounts[lbl]++
						}
						if srv := extractAgyMCPServer(tc, knownMCPServers); srv != "" {
							mcpCounts[srv]++
						}
						if sk := extractAgySkillName(tc); sk != "" {
							skillCounts[sk]++
						}
					}
					steps = append(steps, aiusageStep{
						SessionID:     convID,
						StepIndex:     entry.StepIndex,
						Type:          entry.Type,
						Status:        entry.Status,
						Model:         modelName,
						CreatedAt:     ts,
						UncachedInput: entry.InputTokens,
						CacheRead:     entry.CacheReadTokens,
						TotalInput:    totalInput,
						Output:        entry.OutputTokens,
						TotalTokens:   totalInput + entry.OutputTokens,
						CacheHitRate:  calcCacheHitRate(entry.CacheReadTokens, totalInput),
						ToolCalls:     len(entry.ToolCalls),
						Tools:         aggregateNameCounts(toolCounts),
						MCPs:          aggregateNameCounts(mcpCounts),
						Skills:        aggregateNameCounts(skillCounts),
					})
				}
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return steps, fallbackDesc, lastTS, readErr
		}
	}

	return steps, fallbackDesc, lastTS, nil
}

func parseAgyTimestamp(raw string) time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05-07:00",
		"2006-01-02 15:04:05",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, raw); err == nil {
			return t
		}
	}
	return time.Time{}
}

// codexUsageProvider 采集 Codex 本地未压缩会话（sessions/**/*.jsonl）的 Token 数据。
type codexUsageProvider struct{}

func (codexUsageProvider) Name() string        { return "codex" }
func (codexUsageProvider) Description() string { return "Codex 本地未压缩会话用量统计" }

func (codexUsageProvider) DefaultDataDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("获取用户主目录失败: %w", err)
	}
	return filepath.Join(home, ".codex"), nil
}

type codexThreadRow struct {
	ID               string `json:"id"`
	Title            string `json:"title"`
	CWD              string `json:"cwd"`
	UpdatedAt        int64  `json:"updated_at"`
	FirstUserMessage string `json:"first_user_message"`
	Model            string `json:"model"`
}

type codexSpawnEdgeRow struct {
	ParentThreadID string `json:"parent_thread_id"`
	ChildThreadID  string `json:"child_thread_id"`
}

type codexStateDBData struct {
	threads map[string]codexThreadRow
	parents map[string]string
}

type codexSessionIndexRow struct {
	ID         string `json:"id"`
	ThreadName string `json:"thread_name"`
	UpdatedAt  string `json:"updated_at"`
}

type codexParsedRollout struct {
	SessionID    string
	ParentID     string
	CWDList      []string
	FallbackDesc string
	LastTS       time.Time
	Steps        []aiusageStep
}

type codexRolloutCacheEntry struct {
	dataDir string
	modTime int64
	size    int64
	parsed  codexParsedRollout
}

var (
	codexStateCacheMu sync.RWMutex
	codexStateCache   = make(map[string]codexStateDBData)

	codexRolloutCacheMu sync.RWMutex
	codexRolloutCache   = make(map[string]codexRolloutCacheEntry)

	codexSkillPathRe = regexp.MustCompile("(?i)([^/\\s\"'`\\\\]+)[/\\\\]SKILL\\.md")
)

func (codexUsageProvider) Load(dataDir string) ([]aiusageRawSession, error) {
	info, err := os.Stat(dataDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("数据目录不存在: %s", dataDir)
		}
		return nil, fmt.Errorf("访问数据目录失败: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("数据路径不是目录: %s", dataDir)
	}

	threadsMap, parentMap := loadCodexStateDB(filepath.Join(dataDir, "state_5.sqlite"))
	indexMap := loadCodexSessionIndex(filepath.Join(dataDir, "session_index.jsonl"))

	sessionsDir := filepath.Join(dataDir, "sessions")
	type rolloutFile struct {
		path    string
		modTime int64
		size    int64
	}
	var files []rolloutFile
	if _, statErr := os.Stat(sessionsDir); statErr == nil {
		if walkErr := filepath.WalkDir(sessionsDir, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() {
				return nil
			}
			// 仅统计未压缩的 .jsonl 会话，跳过 .jsonl.zst 与其他文件
			if !strings.HasSuffix(strings.ToLower(d.Name()), ".jsonl") {
				return nil
			}
			fi, infoErr := d.Info()
			if infoErr != nil {
				return nil
			}
			files = append(files, rolloutFile{
				path:    p,
				modTime: fi.ModTime().UnixNano(),
				size:    fi.Size(),
			})
			return nil
		}); walkErr != nil {
			return nil, fmt.Errorf("遍历 Codex 会话目录失败: %w", walkErr)
		}
	} else if !os.IsNotExist(statErr) {
		return nil, fmt.Errorf("访问 Codex 会话目录失败: %w", statErr)
	}

	cleanDataDir := filepath.Clean(dataDir)
	parsedByIdx := make([]codexParsedRollout, len(files))
	validMask := make([]bool, len(files))
	currentPaths := make(map[string]struct{}, len(files))

	var missIndices []int
	codexRolloutCacheMu.RLock()
	for i, rf := range files {
		currentPaths[rf.path] = struct{}{}
		if cached, ok := codexRolloutCache[rf.path]; ok &&
			cached.dataDir == cleanDataDir &&
			cached.modTime == rf.modTime &&
			cached.size == rf.size {
			parsedByIdx[i] = cached.parsed
			validMask[i] = true
			continue
		}
		missIndices = append(missIndices, i)
	}
	codexRolloutCacheMu.RUnlock()

	if len(missIndices) > 0 {
		workers := runtime.GOMAXPROCS(0)
		if workers < 2 {
			workers = 2
		}
		if workers > 8 {
			workers = 8
		}
		if workers > len(missIndices) {
			workers = len(missIndices)
		}

		jobs := make(chan int, len(missIndices))
		for _, idx := range missIndices {
			jobs <- idx
		}
		close(jobs)

		var wg sync.WaitGroup
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for idx := range jobs {
					parsed, parseErr := parseCodexRollout(files[idx].path)
					if parseErr != nil {
						continue
					}
					parsedByIdx[idx] = parsed
					validMask[idx] = true
				}
			}()
		}
		wg.Wait()
	}

	codexRolloutCacheMu.Lock()
	for k, v := range codexRolloutCache {
		if v.dataDir == cleanDataDir {
			if _, ok := currentPaths[k]; !ok {
				delete(codexRolloutCache, k)
			}
		}
	}
	for _, idx := range missIndices {
		if !validMask[idx] {
			continue
		}
		rf := files[idx]
		codexRolloutCache[rf.path] = codexRolloutCacheEntry{
			dataDir: cleanDataDir,
			modTime: rf.modTime,
			size:    rf.size,
			parsed:  parsedByIdx[idx],
		}
	}
	codexRolloutCacheMu.Unlock()

	out := make([]aiusageRawSession, 0, len(files))
	for i := range files {
		if !validMask[i] {
			continue
		}
		parsed := parsedByIdx[i]
		if parsed.SessionID == "" {
			continue
		}

		threadRow := threadsMap[parsed.SessionID]
		idxRow := indexMap[parsed.SessionID]

		parentID := strings.TrimSpace(parsed.ParentID)
		if parentID == "" {
			parentID = strings.TrimSpace(parentMap[parsed.SessionID])
		}

		title := strings.TrimSpace(threadRow.Title)
		if title == "" {
			title = strings.TrimSpace(idxRow.ThreadName)
		}
		fallbackDesc := parsed.FallbackDesc
		if fallbackDesc == "" {
			if msg := cleanCodexUserText(threadRow.FirstUserMessage); msg != "" {
				fallbackDesc = truncateOneLine(msg, 50)
			}
		}

		var rawDirs []string
		rawDirs = append(rawDirs, parsed.CWDList...)
		if strings.TrimSpace(threadRow.CWD) != "" {
			rawDirs = append(rawDirs, threadRow.CWD)
		}
		projects, projectPaths := normalizeProjectDirs(rawDirs)

		lastMod := parsed.LastTS
		if threadRow.UpdatedAt > 0 {
			ts := time.Unix(threadRow.UpdatedAt, 0)
			if ts.After(lastMod) {
				lastMod = ts
			}
		}
		if idxTS := parseAgyTimestamp(idxRow.UpdatedAt); idxTS.After(lastMod) {
			lastMod = idxTS
		}

		steps := append([]aiusageStep(nil), parsed.Steps...)
		dbModel := strings.TrimSpace(threadRow.Model)
		if dbModel != "" {
			for j := range steps {
				if steps[j].Model == "" {
					steps[j].Model = dbModel
				}
			}
		}

		out = append(out, aiusageRawSession{
			ID:           parsed.SessionID,
			ParentID:     parentID,
			Title:        title,
			FallbackDesc: fallbackDesc,
			Projects:     projects,
			ProjectPaths: projectPaths,
			LastModified: lastMod,
			Steps:        steps,
		})
	}
	return out, nil
}

func cloneCodexStateData(src codexStateDBData) codexStateDBData {
	threads := make(map[string]codexThreadRow, len(src.threads))
	for k, v := range src.threads {
		threads[k] = v
	}
	parents := make(map[string]string, len(src.parents))
	for k, v := range src.parents {
		parents[k] = v
	}
	return codexStateDBData{threads: threads, parents: parents}
}

func getCachedCodexStateDB(dbPath string) (map[string]codexThreadRow, map[string]string) {
	codexStateCacheMu.RLock()
	defer codexStateCacheMu.RUnlock()
	if cached, ok := codexStateCache[dbPath]; ok {
		cloned := cloneCodexStateData(cached)
		return cloned.threads, cloned.parents
	}
	return make(map[string]codexThreadRow), make(map[string]string)
}

func runSQLiteReadonlyJSON(dbPath, query string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sqlite3", "-readonly", "-json", "-cmd", ".timeout 3000", dbPath, query)
	return cmd.Output()
}

func loadCodexStateDB(dbPath string) (map[string]codexThreadRow, map[string]string) {
	if _, err := os.Stat(dbPath); err != nil {
		return make(map[string]codexThreadRow), make(map[string]string)
	}
	if _, err := exec.LookPath("sqlite3"); err != nil {
		return make(map[string]codexThreadRow), make(map[string]string)
	}

	threadOut, err := runSQLiteReadonlyJSON(dbPath, "SELECT id, title, cwd, updated_at, first_user_message, model FROM threads;")
	if err != nil {
		return getCachedCodexStateDB(dbPath)
	}
	var threadRows []codexThreadRow
	if len(strings.TrimSpace(string(threadOut))) > 0 {
		if err := json.Unmarshal(threadOut, &threadRows); err != nil {
			return getCachedCodexStateDB(dbPath)
		}
	}

	edgeOut, err := runSQLiteReadonlyJSON(dbPath, "SELECT parent_thread_id, child_thread_id FROM thread_spawn_edges;")
	if err != nil {
		return getCachedCodexStateDB(dbPath)
	}
	var edgeRows []codexSpawnEdgeRow
	if len(strings.TrimSpace(string(edgeOut))) > 0 {
		if err := json.Unmarshal(edgeOut, &edgeRows); err != nil {
			return getCachedCodexStateDB(dbPath)
		}
	}

	threads := make(map[string]codexThreadRow, len(threadRows))
	for _, r := range threadRows {
		id := strings.TrimSpace(r.ID)
		if id == "" {
			continue
		}
		r.ID = id
		threads[id] = r
	}
	parents := make(map[string]string, len(edgeRows))
	for _, e := range edgeRows {
		child := strings.TrimSpace(e.ChildThreadID)
		parent := strings.TrimSpace(e.ParentThreadID)
		if child != "" && parent != "" {
			parents[child] = parent
		}
	}

	if len(threads) > 0 || len(parents) > 0 {
		data := codexStateDBData{threads: threads, parents: parents}
		codexStateCacheMu.Lock()
		codexStateCache[dbPath] = cloneCodexStateData(data)
		codexStateCacheMu.Unlock()
	}
	return threads, parents
}

func loadCodexSessionIndex(indexPath string) map[string]codexSessionIndexRow {
	result := make(map[string]codexSessionIndexRow)
	f, err := os.Open(indexPath)
	if err != nil {
		return result
	}
	defer f.Close()

	reader := bufio.NewReaderSize(f, 64*1024)
	for {
		line, readErr := reader.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			var row codexSessionIndexRow
			if err := json.Unmarshal(trimmed, &row); err == nil {
				id := strings.TrimSpace(row.ID)
				if id != "" {
					row.ID = id
					result[id] = row
				}
			}
		}
		if readErr != nil {
			break
		}
	}
	return result
}

func normalizeProjectDirs(dirs []string) ([]string, []string) {
	projectSeen := make(map[string]struct{})
	pathSeen := make(map[string]struct{})
	var projects []string
	var paths []string

	for _, raw := range dirs {
		p := strings.TrimSpace(raw)
		if p == "" {
			continue
		}
		p = strings.TrimRight(p, "/")
		if p == "" {
			continue
		}
		if _, ok := pathSeen[p]; !ok {
			pathSeen[p] = struct{}{}
			paths = append(paths, p)
		}
		base := filepath.Base(p)
		if base != "" && base != "." && base != "/" {
			if _, ok := projectSeen[base]; !ok {
				projectSeen[base] = struct{}{}
				projects = append(projects, base)
			}
		}
	}
	return projects, paths
}

type codexRolloutEnvelope struct {
	Timestamp string          `json:"timestamp"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
}

type codexSessionMetaPayload struct {
	ID                    string          `json:"id"`
	SessionID             string          `json:"session_id"`
	CWD                   string          `json:"cwd"`
	RuntimeWorkspaceRoots []string        `json:"runtime_workspace_roots"`
	Source                json.RawMessage `json:"source"`
	Model                 string          `json:"model"`
}

type codexTurnContextPayload struct {
	CWD   string `json:"cwd"`
	Model string `json:"model"`
}

type codexContentItem struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type codexResponseItemPayload struct {
	Type      string             `json:"type"`
	Role      string             `json:"role"`
	Content   []codexContentItem `json:"content"`
	Name      string             `json:"name"`
	Arguments string             `json:"arguments"`
	Input     string             `json:"input"`
	Server    string             `json:"server"`
	Tool      string             `json:"tool"`
}

type codexTokenUsage struct {
	InputTokens       int64 `json:"input_tokens"`
	CachedInputTokens int64 `json:"cached_input_tokens"`
	OutputTokens      int64 `json:"output_tokens"`
	TotalTokens       int64 `json:"total_tokens"`
}

type codexTokenInfo struct {
	TotalTokenUsage *codexTokenUsage `json:"total_token_usage"`
	LastTokenUsage  *codexTokenUsage `json:"last_token_usage"`
}

type codexEventMsgPayload struct {
	Type    string          `json:"type"`
	Message string          `json:"message"`
	Info    *codexTokenInfo `json:"info"`
}

var (
	kwCodexSessionMeta    = []byte(`"session_meta"`)
	kwCodexTurnContext    = []byte(`"turn_context"`)
	kwCodexTokenCount     = []byte(`"token_count"`)
	kwCodexFunctionCall   = []byte(`"function_call"`)
	kwCodexCustomToolCall = []byte(`"custom_tool_call"`)
	kwCodexMCPToolCall    = []byte(`"mcp_tool_call"`)
	kwCodexUserMessage    = []byte(`"user_message"`)
	kwCodexMessage        = []byte(`"message"`)
	kwCodexUserRole       = []byte(`"user"`)
)

func shouldParseCodexLine(line []byte, needFallbackDesc bool) bool {
	if bytes.Contains(line, kwCodexTokenCount) ||
		bytes.Contains(line, kwCodexTurnContext) ||
		bytes.Contains(line, kwCodexSessionMeta) ||
		bytes.Contains(line, kwCodexCustomToolCall) ||
		bytes.Contains(line, kwCodexFunctionCall) ||
		bytes.Contains(line, kwCodexMCPToolCall) ||
		bytes.Contains(line, kwCodexUserMessage) {
		return true
	}
	if needFallbackDesc && bytes.Contains(line, kwCodexMessage) && bytes.Contains(line, kwCodexUserRole) {
		return true
	}
	return false
}

func cleanCodexUserText(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	systemPrefixes := []string{
		"# AGENTS.md",
		"<environment_context>",
		"<INSTRUCTIONS>",
		"<permissions",
		"<user_instructions>",
	}
	for _, prefix := range systemPrefixes {
		if strings.HasPrefix(trimmed, prefix) {
			return ""
		}
	}
	return trimmed
}

func extractCodexParentID(rawSource json.RawMessage) string {
	trimmed := bytes.TrimSpace(rawSource)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return ""
	}
	var src struct {
		Subagent *struct {
			ThreadSpawn *struct {
				ParentThreadID string `json:"parent_thread_id"`
			} `json:"thread_spawn"`
		} `json:"subagent"`
	}
	if err := json.Unmarshal(trimmed, &src); err != nil {
		return ""
	}
	if src.Subagent != nil && src.Subagent.ThreadSpawn != nil {
		return strings.TrimSpace(src.Subagent.ThreadSpawn.ParentThreadID)
	}
	return ""
}

func extractCodexToolAndMCP(p codexResponseItemPayload) (toolLabel, mcpServer string) {
	if p.Type == "mcp_tool_call" {
		srv := strings.TrimSpace(p.Server)
		tool := strings.TrimSpace(p.Tool)
		if srv != "" {
			if tool != "" {
				return srv + ":" + tool, srv
			}
			return srv, srv
		}
		if tool != "" {
			return tool, ""
		}
		return "mcp_tool_call", ""
	}

	name := strings.TrimSpace(p.Name)
	if name == "" {
		return "", ""
	}
	if strings.HasPrefix(name, "mcp__") {
		rest := strings.TrimPrefix(name, "mcp__")
		if idx := strings.Index(rest, "__"); idx > 0 {
			srv := rest[:idx]
			tool := rest[idx+2:]
			if tool != "" {
				return srv + ":" + tool, srv
			}
			return srv, srv
		}
		return rest, rest
	}
	if strings.HasPrefix(name, "mcp_") {
		rest := strings.TrimPrefix(name, "mcp_")
		if idx := strings.IndexByte(rest, '_'); idx > 0 {
			srv := rest[:idx]
			tool := rest[idx+1:]
			if tool != "" {
				return srv + ":" + tool, srv
			}
			return srv, srv
		}
		return rest, rest
	}
	return name, ""
}

func extractCodexSkills(text string) []string {
	if !strings.Contains(strings.ToLower(text), "skill.md") {
		return nil
	}
	matches := codexSkillPathRe.FindAllStringSubmatch(text, -1)
	if len(matches) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(matches))
	var out []string
	for _, m := range matches {
		if len(m) < 2 {
			continue
		}
		sk := strings.TrimSpace(m[1])
		if sk == "" || sk == "." || sk == ".." {
			continue
		}
		if _, ok := seen[sk]; !ok {
			seen[sk] = struct{}{}
			out = append(out, sk)
		}
	}
	return out
}

func fallbackCodexSessionIDFromPath(filePath string) string {
	base := filepath.Base(filePath)
	base = strings.TrimSuffix(base, filepath.Ext(base))
	// 典型格式: rollout-2026-12-18T05-58-55-01a28603-f125-7e11-948c-bd3e710b9d2e
	if len(base) > 36 && base[len(base)-37] == '-' {
		return base[len(base)-36:]
	}
	return strings.TrimPrefix(base, "rollout-")
}

func parseCodexRollout(filePath string) (codexParsedRollout, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return codexParsedRollout{}, err
	}
	defer f.Close()

	reader := bufio.NewReaderSize(f, 128*1024)
	var out codexParsedRollout
	cwdSeen := make(map[string]struct{})
	addCWD := func(dir string) {
		dir = strings.TrimRight(strings.TrimSpace(dir), "/")
		if dir == "" {
			return
		}
		if _, ok := cwdSeen[dir]; !ok {
			cwdSeen[dir] = struct{}{}
			out.CWDList = append(out.CWDList, dir)
		}
	}

	var defaultModel string
	var currentModel string
	var hasPrevTotal bool
	var prevTotal codexTokenUsage
	stepIndex := 0

	pendingTools := make(map[string]int)
	pendingMCPs := make(map[string]int)
	pendingSkills := make(map[string]int)
	pendingToolCalls := 0

	for {
		line, readErr := reader.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 && shouldParseCodexLine(trimmed, out.FallbackDesc == "") {
			var env codexRolloutEnvelope
			if err := json.Unmarshal(trimmed, &env); err == nil {
				ts := parseAgyTimestamp(env.Timestamp)
				if ts.After(out.LastTS) {
					out.LastTS = ts
				}

				switch env.Type {
				case "session_meta":
					var meta codexSessionMetaPayload
					if err := json.Unmarshal(env.Payload, &meta); err == nil {
						if sid := strings.TrimSpace(meta.ID); sid != "" {
							out.SessionID = sid
						} else if sid := strings.TrimSpace(meta.SessionID); sid != "" {
							out.SessionID = sid
						}
						if p := extractCodexParentID(meta.Source); p != "" {
							out.ParentID = p
						}
						addCWD(meta.CWD)
						for _, r := range meta.RuntimeWorkspaceRoots {
							addCWD(r)
						}
						if m := strings.TrimSpace(meta.Model); m != "" {
							defaultModel = m
						}
					}

				case "turn_context":
					var tc codexTurnContextPayload
					if err := json.Unmarshal(env.Payload, &tc); err == nil {
						addCWD(tc.CWD)
						if m := strings.TrimSpace(tc.Model); m != "" {
							currentModel = m
						}
					}

				case "response_item":
					var item codexResponseItemPayload
					if err := json.Unmarshal(env.Payload, &item); err == nil {
						switch item.Type {
						case "function_call", "custom_tool_call", "mcp_tool_call":
							pendingToolCalls++
							if lbl, srv := extractCodexToolAndMCP(item); lbl != "" {
								pendingTools[lbl]++
								if srv != "" {
									pendingMCPs[srv]++
								}
							}
							rawArgs := item.Arguments
							if rawArgs == "" {
								rawArgs = item.Input
							}
							for _, sk := range extractCodexSkills(rawArgs) {
								pendingSkills[sk]++
							}
						case "message":
							if out.FallbackDesc == "" && item.Role == "user" {
								for _, ci := range item.Content {
									if msg := cleanCodexUserText(ci.Text); msg != "" {
										out.FallbackDesc = truncateOneLine(msg, 50)
										break
									}
								}
							}
						}
					}

				case "event_msg":
					var ev codexEventMsgPayload
					if err := json.Unmarshal(env.Payload, &ev); err == nil {
						switch ev.Type {
						case "user_message":
							if out.FallbackDesc == "" {
								if msg := cleanCodexUserText(ev.Message); msg != "" {
									out.FallbackDesc = truncateOneLine(msg, 50)
								}
							}
						case "token_count":
							if ev.Info == nil {
								break
							}
							var tot codexTokenUsage
							if ev.Info.TotalTokenUsage != nil {
								tot = *ev.Info.TotalTokenUsage
							}
							if hasPrevTotal && ev.Info.TotalTokenUsage != nil &&
								tot.InputTokens == prevTotal.InputTokens &&
								tot.CachedInputTokens == prevTotal.CachedInputTokens &&
								tot.OutputTokens == prevTotal.OutputTokens &&
								tot.TotalTokens == prevTotal.TotalTokens {
								break
							}

							var usage codexTokenUsage
							if ev.Info.LastTokenUsage != nil {
								usage = *ev.Info.LastTokenUsage
							}
							if usage.InputTokens == 0 && usage.CachedInputTokens == 0 && usage.OutputTokens == 0 && usage.TotalTokens == 0 && hasPrevTotal && ev.Info.TotalTokenUsage != nil {
								if d := tot.InputTokens - prevTotal.InputTokens; d > 0 {
									usage.InputTokens = d
								}
								if d := tot.CachedInputTokens - prevTotal.CachedInputTokens; d > 0 {
									usage.CachedInputTokens = d
								}
								if d := tot.OutputTokens - prevTotal.OutputTokens; d > 0 {
									usage.OutputTokens = d
								}
							}

							if ev.Info.TotalTokenUsage != nil {
								prevTotal = tot
								hasPrevTotal = true
							}

							totalInput := usage.InputTokens
							if totalInput < 0 {
								totalInput = 0
							}
							cacheRead := usage.CachedInputTokens
							if cacheRead < 0 {
								cacheRead = 0
							}
							if cacheRead > totalInput {
								cacheRead = totalInput
							}
							uncached := totalInput - cacheRead
							output := usage.OutputTokens
							if output < 0 {
								output = 0
							}

							if totalInput == 0 && output == 0 {
								break
							}

							stepIndex++
							modelName := currentModel
							if modelName == "" {
								modelName = defaultModel
							}
							sessID := out.SessionID
							if sessID == "" {
								sessID = fallbackCodexSessionIDFromPath(filePath)
							}
							out.Steps = append(out.Steps, aiusageStep{
								SessionID:     sessID,
								StepIndex:     stepIndex,
								Type:          "TOKEN_COUNT",
								Status:        "DONE",
								Model:         modelName,
								CreatedAt:     ts,
								UncachedInput: uncached,
								CacheRead:     cacheRead,
								TotalInput:    totalInput,
								Output:        output,
								TotalTokens:   totalInput + output,
								CacheHitRate:  calcCacheHitRate(cacheRead, totalInput),
								ToolCalls:     pendingToolCalls,
								Tools:         aggregateNameCounts(pendingTools),
								MCPs:          aggregateNameCounts(pendingMCPs),
								Skills:        aggregateNameCounts(pendingSkills),
							})
							pendingTools = make(map[string]int)
							pendingMCPs = make(map[string]int)
							pendingSkills = make(map[string]int)
							pendingToolCalls = 0
						}
					}
				}
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return out, readErr
		}
	}

	if out.SessionID == "" {
		out.SessionID = fallbackCodexSessionIDFromPath(filePath)
	}
	for i := range out.Steps {
		if out.Steps[i].SessionID == "" || out.Steps[i].SessionID != out.SessionID {
			out.Steps[i].SessionID = out.SessionID
		}
	}
	return out, nil
}

func truncateOneLine(s string, maxRunes int) string {
	s = strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	return string(runes[:maxRunes]) + "..."
}

func calcCacheHitRate(cacheRead, totalInput int64) float64 {
	if totalInput <= 0 {
		return 0
	}
	return float64(cacheRead) * 100 / float64(totalInput)
}

func calcMetricsFromSteps(steps []aiusageStep) aiusageMetrics {
	var m aiusageMetrics
	m.Steps = len(steps)
	for _, st := range steps {
		m.UncachedInput += st.UncachedInput
		m.CacheRead += st.CacheRead
		m.Output += st.Output
	}
	m.TotalInput = m.UncachedInput + m.CacheRead
	m.TotalTokens = m.TotalInput + m.Output
	m.CacheHitRate = calcCacheHitRate(m.CacheRead, m.TotalInput)
	return m
}

func resolveRootSessionID(id string, byID map[string]aiusageRawSession) string {
	cur := id
	visited := map[string]struct{}{cur: {}}
	for {
		sess, ok := byID[cur]
		if !ok || sess.ParentID == "" || sess.ParentID == cur {
			return cur
		}
		if _, seen := visited[sess.ParentID]; seen {
			return cur
		}
		visited[sess.ParentID] = struct{}{}
		cur = sess.ParentID
	}
}

func resolveSessionTitle(raw aiusageRawSession) string {
	if raw.Title != "" {
		return raw.Title
	}
	if raw.FallbackDesc != "" {
		return raw.FallbackDesc
	}
	if len(raw.ID) >= 8 {
		return "会话 " + raw.ID[:8]
	}
	return "会话 " + raw.ID
}

func collectSessions(rawList []aiusageRawSession, opts aiusageOptions, now time.Time) ([]aiusageSession, []string, []string) {
	byID := make(map[string]aiusageRawSession, len(rawList))
	for _, r := range rawList {
		byID[r.ID] = r
	}

	var cutoff time.Time
	if opts.days > 0 {
		cutoff = now.Add(-time.Duration(opts.days) * 24 * time.Hour)
	}
	modelNeedle := strings.ToLower(opts.model)
	projectNeedle := strings.ToLower(opts.project)

	filterSteps := func(steps []aiusageStep, rootID string) []aiusageStep {
		var filtered []aiusageStep
		for _, st := range steps {
			if !cutoff.IsZero() && (st.CreatedAt.IsZero() || st.CreatedAt.Before(cutoff)) {
				continue
			}
			if modelNeedle != "" && !strings.Contains(strings.ToLower(st.Model), modelNeedle) {
				continue
			}
			copyStep := st
			copyStep.IsSubagent = st.SessionID != rootID
			filtered = append(filtered, copyStep)
		}
		return filtered
	}

	modelSet := make(map[string]struct{})
	projectSet := make(map[string]struct{})

	type aggContainer struct {
		root      aiusageRawSession
		steps     []aiusageStep
		subagents map[string][]aiusageStep
		lastAct   time.Time
	}

	containers := make(map[string]*aggContainer)
	for _, raw := range rawList {
		for _, st := range raw.Steps {
			if st.Model != "" {
				modelSet[st.Model] = struct{}{}
			}
		}
		for _, p := range raw.Projects {
			if p != "" {
				projectSet[p] = struct{}{}
			}
		}

		rootID := raw.ID
		if !opts.flat {
			rootID = resolveRootSessionID(raw.ID, byID)
		}
		rootMeta, ok := byID[rootID]
		if !ok {
			rootMeta = raw
			rootMeta.ID = rootID
		}
		if projectNeedle != "" && !matchProject(rootMeta, projectNeedle) {
			continue
		}

		steps := filterSteps(raw.Steps, rootID)
		if len(steps) == 0 {
			continue
		}

		c, exists := containers[rootID]
		if !exists {
			c = &aggContainer{
				root:      rootMeta,
				subagents: make(map[string][]aiusageStep),
				lastAct:   rootMeta.LastModified,
			}
			containers[rootID] = c
		}
		c.steps = append(c.steps, steps...)
		if raw.ID != rootID {
			c.subagents[raw.ID] = append(c.subagents[raw.ID], steps...)
		}
		for _, st := range steps {
			if st.CreatedAt.After(c.lastAct) {
				c.lastAct = st.CreatedAt
			}
		}
		if raw.LastModified.After(c.lastAct) {
			c.lastAct = raw.LastModified
		}
	}

	sessions := make([]aiusageSession, 0, len(containers))
	for _, c := range containers {
		sort.Slice(c.steps, func(i, j int) bool {
			if !c.steps[i].CreatedAt.Equal(c.steps[j].CreatedAt) {
				return c.steps[i].CreatedAt.Before(c.steps[j].CreatedAt)
			}
			if c.steps[i].SessionID != c.steps[j].SessionID {
				return c.steps[i].SessionID < c.steps[j].SessionID
			}
			return c.steps[i].StepIndex < c.steps[j].StepIndex
		})

		sessModelSet := make(map[string]struct{})
		sessMCPCounts := make(map[string]int)
		sessSkillCounts := make(map[string]int)
		for _, st := range c.steps {
			if st.Model != "" {
				sessModelSet[st.Model] = struct{}{}
			}
			for _, m := range st.MCPs {
				sessMCPCounts[m.Name] += m.Count
			}
			for _, sk := range st.Skills {
				sessSkillCounts[sk.Name] += sk.Count
			}
		}
		models := sortedMapKeys(sessModelSet)

		subagents := make([]aiusageSubagent, 0, len(c.subagents))
		for subID, subSteps := range c.subagents {
			subMeta := byID[subID]
			var lastSub time.Time
			for _, st := range subSteps {
				if st.CreatedAt.After(lastSub) {
					lastSub = st.CreatedAt
				}
			}
			subagents = append(subagents, aiusageSubagent{
				ID:           subID,
				Title:        resolveSessionTitle(subMeta),
				LastActivity: lastSub,
				Metrics:      calcMetricsFromSteps(subSteps),
			})
		}
		sort.Slice(subagents, func(i, j int) bool {
			if subagents[i].Metrics.TotalTokens != subagents[j].Metrics.TotalTokens {
				return subagents[i].Metrics.TotalTokens > subagents[j].Metrics.TotalTokens
			}
			return subagents[i].ID < subagents[j].ID
		})

		sessions = append(sessions, aiusageSession{
			ID:            c.root.ID,
			ParentID:      c.root.ParentID,
			Title:         resolveSessionTitle(c.root),
			Projects:      c.root.Projects,
			ProjectPaths:  c.root.ProjectPaths,
			LastActivity:  c.lastAct,
			Models:        models,
			SubagentCount: len(subagents),
			Subagents:     subagents,
			MCPs:          aggregateNameCounts(sessMCPCounts),
			Skills:        aggregateNameCounts(sessSkillCounts),
			Metrics:       calcMetricsFromSteps(c.steps),
			Steps:         c.steps,
		})
	}

	sort.Slice(sessions, func(i, j int) bool {
		if !sessions[i].LastActivity.Equal(sessions[j].LastActivity) {
			return sessions[i].LastActivity.After(sessions[j].LastActivity)
		}
		return sessions[i].ID < sessions[j].ID
	})

	return sessions, sortedMapKeys(modelSet), sortedMapKeys(projectSet)
}

func matchProject(raw aiusageRawSession, needle string) bool {
	for _, p := range raw.Projects {
		if strings.Contains(strings.ToLower(p), needle) {
			return true
		}
	}
	for _, p := range raw.ProjectPaths {
		if strings.Contains(strings.ToLower(p), needle) {
			return true
		}
	}
	return false
}

func sortedMapKeys(m map[string]struct{}) []string {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func buildAiusageReport(provider, dataDir string, rawList []aiusageRawSession, opts aiusageOptions, now time.Time) aiusageReport {
	sessions, allModels, allProjects := collectSessions(rawList, opts, now)

	var allSteps []aiusageStep
	subagentCount := 0
	for _, s := range sessions {
		subagentCount += s.SubagentCount
		allSteps = append(allSteps, s.Steps...)
	}

	byDay := aggregateGroups(sessions, aiusageByDay)
	byModel := aggregateGroups(sessions, aiusageByModel)
	byProject := aggregateGroups(sessions, aiusageByProject)

	var groups []aiusageGroup
	switch opts.by {
	case aiusageByDay:
		groups = byDay
	case aiusageByModel:
		groups = byModel
	case aiusageByProject:
		groups = byProject
	}

	// CLI 列表输出不保留庞大的 steps 明细以保持 JSON 与内存精简，但保留汇总字段。
	outSessions := make([]aiusageSession, len(sessions))
	for i, s := range sessions {
		copySess := s
		copySess.Steps = nil
		outSessions[i] = copySess
	}

	if opts.top > 0 {
		if opts.by == aiusageBySession && len(outSessions) > opts.top {
			outSessions = outSessions[:opts.top]
		}
		if opts.by != aiusageBySession && len(groups) > opts.top {
			groups = groups[:opts.top]
		}
	}

	return aiusageReport{
		Provider:    provider,
		DataDir:     dataDir,
		GeneratedAt: now,
		Flat:        opts.flat,
		By:          opts.by,
		Summary: aiusageSummary{
			SessionCount:  len(sessions),
			SubagentCount: subagentCount,
			Metrics:       calcMetricsFromSteps(allSteps),
		},
		Sessions:  outSessions,
		Groups:    groups,
		ByDay:     byDay,
		ByModel:   byModel,
		ByProject: byProject,
		Models:    allModels,
		Projects:  allProjects,
	}
}

func aggregateGroups(sessions []aiusageSession, dimension string) []aiusageGroup {
	type bucket struct {
		steps    []aiusageStep
		sessions map[string]struct{}
	}
	buckets := make(map[string]*bucket)
	addStep := func(key, sessID string, st aiusageStep) {
		b, ok := buckets[key]
		if !ok {
			b = &bucket{sessions: make(map[string]struct{})}
			buckets[key] = b
		}
		b.steps = append(b.steps, st)
		b.sessions[sessID] = struct{}{}
	}

	for _, s := range sessions {
		switch dimension {
		case aiusageByDay:
			for _, st := range s.Steps {
				dayKey := "(未知日期)"
				if !st.CreatedAt.IsZero() {
					dayKey = st.CreatedAt.Local().Format("2006-01-02")
				}
				addStep(dayKey, s.ID, st)
			}
		case aiusageByModel:
			for _, st := range s.Steps {
				modelKey := st.Model
				if modelKey == "" {
					modelKey = "(未知模型)"
				}
				addStep(modelKey, s.ID, st)
			}
		case aiusageByProject:
			projKey := aiusageUnassignedProject
			if len(s.Projects) > 0 {
				projKey = strings.Join(s.Projects, ", ")
			}
			for _, st := range s.Steps {
				addStep(projKey, s.ID, st)
			}
		}
	}

	groups := make([]aiusageGroup, 0, len(buckets))
	for key, b := range buckets {
		groups = append(groups, aiusageGroup{
			Key:          key,
			SessionCount: len(b.sessions),
			Metrics:      calcMetricsFromSteps(b.steps),
		})
	}

	sort.Slice(groups, func(i, j int) bool {
		if dimension == aiusageByDay {
			if groups[i].Key != groups[j].Key {
				return groups[i].Key > groups[j].Key
			}
			return false
		}
		if groups[i].Metrics.TotalTokens != groups[j].Metrics.TotalTokens {
			return groups[i].Metrics.TotalTokens > groups[j].Metrics.TotalTokens
		}
		return groups[i].Key < groups[j].Key
	})

	return groups
}

func buildAiusageSessionDetail(rawList []aiusageRawSession, opts aiusageOptions, now time.Time) (aiusageSession, error) {
	sessions, _, _ := collectSessions(rawList, opts, now)
	query := strings.ToLower(strings.TrimSpace(opts.id))
	var matches []aiusageSession
	for _, s := range sessions {
		if strings.EqualFold(s.ID, query) {
			return s, nil
		}
		if strings.HasPrefix(strings.ToLower(s.ID), query) {
			matches = append(matches, s)
		}
	}
	if len(matches) == 0 {
		return aiusageSession{}, fmt.Errorf("未找到匹配的会话 ID: %s", opts.id)
	}
	if len(matches) > 1 {
		var candidates []string
		for _, m := range matches {
			candidates = append(candidates, m.ID)
		}
		return aiusageSession{}, fmt.Errorf("会话 ID 前缀 %q 匹配到多个会话，请提供更长前缀：%s", opts.id, strings.Join(candidates, ", "))
	}
	return matches[0], nil
}

func writeAiusageJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func formatCompactTokens(n int64) string {
	switch {
	case n >= 1_000_000_000:
		return fmt.Sprintf("%.2fB", float64(n)/1_000_000_000)
	case n >= 1_000_000:
		return fmt.Sprintf("%.2fM", float64(n)/1_000_000)
	case n >= 1_000:
		return fmt.Sprintf("%.1fK", float64(n)/1_000)
	default:
		return strconv.FormatInt(n, 10)
	}
}

func formatTimeShort(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.Local().Format("01-02 15:04")
}

func printAiusageReport(w io.Writer, report aiusageReport, top int) error {
	modeLabel := "合并子代理"
	if report.Flat {
		modeLabel = "平铺拆分"
	}
	fmt.Fprintf(w, "AI 用量统计 (%s | %s)\n", report.Provider, modeLabel)
	fmt.Fprintf(w, "数据目录: %s\n", report.DataDir)
	m := report.Summary.Metrics
	if report.Flat {
		fmt.Fprintf(w, "总览: %d 个会话 | %d 步请求 | 未命中输入 %s | 缓存读取 %s | 输出 %s | 总计 %s | 缓存命中率 %.1f%%\n\n",
			report.Summary.SessionCount, m.Steps,
			formatCompactTokens(m.UncachedInput), formatCompactTokens(m.CacheRead),
			formatCompactTokens(m.Output), formatCompactTokens(m.TotalTokens), m.CacheHitRate)
	} else {
		fmt.Fprintf(w, "总览: %d 个主会话（含 %d 个子代理） | %d 步请求 | 未命中输入 %s | 缓存读取 %s | 输出 %s | 总计 %s | 缓存命中率 %.1f%%\n\n",
			report.Summary.SessionCount, report.Summary.SubagentCount, m.Steps,
			formatCompactTokens(m.UncachedInput), formatCompactTokens(m.CacheRead),
			formatCompactTokens(m.Output), formatCompactTokens(m.TotalTokens), m.CacheHitRate)
	}

	if report.Summary.SessionCount == 0 {
		fmt.Fprintln(w, "暂无符合条件的会话用量数据。")
		return nil
	}

	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	switch report.By {
	case aiusageBySession:
		fmt.Fprintln(tw, "ID\t最后活跃\t步数\t子代理\t未命中输入\t缓存读取\t输出\t命中率\t项目\t标题")
		for _, s := range report.Sessions {
			proj := "-"
			if len(s.Projects) > 0 {
				proj = strings.Join(s.Projects, ",")
			}
			shortID := s.ID
			if len(shortID) > 8 {
				shortID = shortID[:8]
			}
			fmt.Fprintf(tw, "%s\t%s\t%d\t%d\t%s\t%s\t%s\t%.1f%%\t%s\t%s\n",
				shortID,
				formatTimeShort(s.LastActivity),
				s.Metrics.Steps,
				s.SubagentCount,
				formatCompactTokens(s.Metrics.UncachedInput),
				formatCompactTokens(s.Metrics.CacheRead),
				formatCompactTokens(s.Metrics.Output),
				s.Metrics.CacheHitRate,
				truncateOneLine(proj, 20),
				truncateOneLine(s.Title, 42),
			)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
		if top > 0 && report.Summary.SessionCount > len(report.Sessions) {
			fmt.Fprintf(w, "\n仅显示前 %d 条（共 %d 条），可用 --top 0 查看全部，或 --id <ID前缀> 查看单会话明细。\n", len(report.Sessions), report.Summary.SessionCount)
		}
	default:
		header := map[string]string{
			aiusageByDay:     "日期",
			aiusageByModel:   "模型",
			aiusageByProject: "项目",
		}[report.By]
		fmt.Fprintf(tw, "%s\t会话数\t步数\t未命中输入\t缓存读取\t输出\t总计\t命中率\n", header)
		for _, g := range report.Groups {
			fmt.Fprintf(tw, "%s\t%d\t%d\t%s\t%s\t%s\t%s\t%.1f%%\n",
				g.Key,
				g.SessionCount,
				g.Metrics.Steps,
				formatCompactTokens(g.Metrics.UncachedInput),
				formatCompactTokens(g.Metrics.CacheRead),
				formatCompactTokens(g.Metrics.Output),
				formatCompactTokens(g.Metrics.TotalTokens),
				g.Metrics.CacheHitRate,
			)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}
	return nil
}

func formatNameCounts(items []aiusageNameCount) string {
	if len(items) == 0 {
		return "-"
	}
	parts := make([]string, len(items))
	for i, it := range items {
		parts[i] = fmt.Sprintf("%s(%d)", it.Name, it.Count)
	}
	return strings.Join(parts, ", ")
}

func formatStepTools(st aiusageStep) string {
	if len(st.Tools) > 0 {
		return truncateOneLine(formatNameCounts(st.Tools), 60)
	}
	if st.ToolCalls > 0 {
		return strconv.Itoa(st.ToolCalls)
	}
	return "-"
}

func printAiusageSessionDetail(w io.Writer, provider, dataDir string, s aiusageSession) error {
	proj := aiusageUnassignedProject
	if len(s.Projects) > 0 {
		proj = strings.Join(s.Projects, ", ")
	}
	fmt.Fprintf(w, "会话详情 (%s): %s\n", provider, s.ID)
	fmt.Fprintf(w, "标题: %s\n", s.Title)
	fmt.Fprintf(w, "项目: %s | 模型: %s | 最后活跃: %s\n", proj, strings.Join(s.Models, ", "), formatTimeShort(s.LastActivity))
	fmt.Fprintf(w, "MCP: %s | Skill: %s\n", formatNameCounts(s.MCPs), formatNameCounts(s.Skills))
	fmt.Fprintf(w, "汇总: %d 步 | 子代理 %d 个 | 未命中输入 %s | 缓存读取 %s | 输出 %s | 总计 %s | 缓存命中率 %.1f%%\n",
		s.Metrics.Steps, s.SubagentCount,
		formatCompactTokens(s.Metrics.UncachedInput), formatCompactTokens(s.Metrics.CacheRead),
		formatCompactTokens(s.Metrics.Output), formatCompactTokens(s.Metrics.TotalTokens),
		s.Metrics.CacheHitRate)
	fmt.Fprintf(w, "数据目录: %s\n\n", dataDir)

	if len(s.Subagents) > 0 {
		fmt.Fprintln(w, "子代理明细:")
		twSub := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
		fmt.Fprintln(twSub, "子代理ID\t步数\t未命中输入\t缓存读取\t输出\t命中率")
		for _, sub := range s.Subagents {
			shortID := sub.ID
			if len(shortID) > 8 {
				shortID = shortID[:8]
			}
			fmt.Fprintf(twSub, "%s\t%d\t%s\t%s\t%s\t%.1f%%\n",
				shortID,
				sub.Metrics.Steps,
				formatCompactTokens(sub.Metrics.UncachedInput),
				formatCompactTokens(sub.Metrics.CacheRead),
				formatCompactTokens(sub.Metrics.Output),
				sub.Metrics.CacheHitRate,
			)
		}
		if err := twSub.Flush(); err != nil {
			return err
		}
		fmt.Fprintln(w)
	}

	fmt.Fprintln(w, "逐轮步进明细:")
	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "时间\t归属\t步骤\t模型\t未命中输入\t缓存读取\t输出\t命中率\t工具")
	for i := len(s.Steps) - 1; i >= 0; i-- {
		st := s.Steps[i]
		owner := "主会话"
		if st.IsSubagent {
			shortSub := st.SessionID
			if len(shortSub) > 8 {
				shortSub = shortSub[:8]
			}
			owner = "sub:" + shortSub
		}
		fmt.Fprintf(tw, "%s\t%s\t%d\t%s\t%s\t%s\t%s\t%.1f%%\t%s\n",
			formatTimeShort(st.CreatedAt),
			owner,
			st.StepIndex,
			st.Model,
			formatCompactTokens(st.UncachedInput),
			formatCompactTokens(st.CacheRead),
			formatCompactTokens(st.Output),
			st.CacheHitRate,
			formatStepTools(st),
		)
	}
	return tw.Flush()
}

func aiusageStateDir() (string, error) {
	return daemon.StateDir("aiusage")
}

func aiusageInstanceFilename(providerName string) string {
	return providerName + ".json"
}

func saveAiusageInstance(inst aiusageInstance) error {
	stateDir, err := aiusageStateDir()
	if err != nil {
		return err
	}
	return daemon.SaveState(stateDir, aiusageInstanceFilename(inst.Provider), inst)
}

func removeAiusageInstance(providerName string) error {
	stateDir, err := aiusageStateDir()
	if err != nil {
		return err
	}
	return daemon.RemoveState(stateDir, aiusageInstanceFilename(providerName))
}

func removeAiusageInstanceIfPID(providerName string, pid int) {
	inst, ok, err := loadAliveAiusageInstance(providerName)
	if err != nil {
		return
	}
	if !ok || inst.PID == pid {
		_ = removeAiusageInstance(providerName)
	}
}

func loadAliveAiusageInstance(providerName string) (aiusageInstance, bool, error) {
	stateDir, err := aiusageStateDir()
	if err != nil {
		return aiusageInstance{}, false, err
	}
	return daemon.LoadState(stateDir, aiusageInstanceFilename(providerName), func(inst aiusageInstance) int {
		return inst.PID
	})
}

func runAiusageStatus(out io.Writer, provider aiusageProvider) error {
	inst, ok, err := loadAliveAiusageInstance(provider.Name())
	if err != nil {
		return err
	}
	if !ok {
		_, err := fmt.Fprintf(out, "AI 用量仪表盘 (%s) 未在运行\n", provider.Name())
		return err
	}
	mode := "前台"
	if inst.Daemon {
		mode = "后台"
	}
	fmt.Fprintf(out, "AI 用量仪表盘 (%s) 运行中（%s | PID: %d）\n", inst.Provider, mode, inst.PID)
	fmt.Fprintf(out, "访问地址: %s\n", inst.URL)
	fmt.Fprintf(out, "数据目录: %s\n", inst.DataDir)
	if !inst.StartedAt.IsZero() {
		fmt.Fprintf(out, "启动时间: %s\n", inst.StartedAt.Local().Format("2006-01-02 15:04:05"))
	}
	if inst.LogFile != "" {
		fmt.Fprintf(out, "日志文件: %s\n", inst.LogFile)
	}
	fmt.Fprintf(out, "停止命令: gbin aiusage %s --stop\n", inst.Provider)
	return nil
}

func runAiusageStop(out io.Writer, provider aiusageProvider) error {
	inst, ok, err := loadAliveAiusageInstance(provider.Name())
	if err != nil {
		return err
	}
	if !ok {
		_, err := fmt.Fprintf(out, "AI 用量仪表盘 (%s) 未在运行\n", provider.Name())
		return err
	}
	if err := daemon.Stop(inst.PID, 3*time.Second); err != nil {
		return fmt.Errorf("停止 AI 用量仪表盘失败 (PID %d): %w", inst.PID, err)
	}
	_ = removeAiusageInstance(provider.Name())
	_, err = fmt.Fprintf(out, "已停止 AI 用量仪表盘 (%s) (PID: %d, 地址: %s)\n", inst.Provider, inst.PID, inst.URL)
	return err
}

func runAiusageDaemon(cmd *cobra.Command, provider aiusageProvider, dataDir string, opts aiusageOptions) error {
	out := cmd.OutOrStdout()
	if existing, ok, err := loadAliveAiusageInstance(provider.Name()); err != nil {
		return err
	} else if ok {
		mode := "前台"
		if existing.Daemon {
			mode = "后台"
		}
		fmt.Fprintf(out, "AI 用量仪表盘 (%s) 已在运行（%s | PID: %d）: %s\n", existing.Provider, mode, existing.PID, existing.URL)
		if existing.LogFile != "" {
			fmt.Fprintf(out, "日志文件: %s\n", existing.LogFile)
		}
		if diffs := diffAiusageInstanceFlags(cmd, existing, dataDir, opts); len(diffs) > 0 {
			fmt.Fprintf(out, "提示: 本次指定的参数（%s）与运行中实例不一致，如需切换请先执行 gbin aiusage %s --stop\n",
				strings.Join(diffs, "、"), provider.Name())
		}
		if !opts.noOpen {
			openBrowser(existing.URL)
		}
		return nil
	}

	if opts.port != 0 {
		for _, otherName := range availableAiusageProviders() {
			if otherName == provider.Name() {
				continue
			}
			otherInst, ok, err := loadAliveAiusageInstance(otherName)
			if err != nil || !ok {
				continue
			}
			if otherInst.Host == opts.host && otherInst.Port == opts.port {
				targetURL := strings.TrimRight(otherInst.URL, "/") + "/?provider=" + url.QueryEscape(provider.Name())
				fmt.Fprintf(out, "已复用运行中的 AI 用量仪表盘 (%s | PID: %d): %s\n", otherInst.Provider, otherInst.PID, targetURL)
				if !opts.noOpen {
					openBrowser(targetURL)
				}
				return nil
			}
		}
	}

	if _, err := provider.Load(dataDir); err != nil {
		return err
	}

	stateDir, err := aiusageStateDir()
	if err != nil {
		return fmt.Errorf("定位状态目录失败: %w", err)
	}

	childArgs := []string{
		"aiusage", provider.Name(),
		"--web", "--no-open",
		"--host", opts.host,
		"--port", strconv.Itoa(opts.port),
		"--data-dir", dataDir,
	}
	if opts.flat {
		childArgs = append(childArgs, "--flat")
	}
	if opts.days > 0 {
		childArgs = append(childArgs, "--days", strconv.Itoa(opts.days))
	}
	if opts.model != "" {
		childArgs = append(childArgs, "--model", opts.model)
	}
	if opts.project != "" {
		childArgs = append(childArgs, "--project", opts.project)
	}

	inst, err := daemon.Launch(daemon.LaunchOptions{
		StateDir: stateDir,
		LogName:  fmt.Sprintf("aiusage-%s.log", provider.Name()),
		Args:     childArgs,
		EnvKeys:  aiusageDaemonEnv,
	}, func(inst aiusageInstance) bool {
		return inst.PID > 0 && inst.Port > 0
	})
	if err != nil {
		return err
	}

	fmt.Fprintf(out, "AI 用量仪表盘 (%s) 已在后台启动 (PID: %d): %s\n", inst.Provider, inst.PID, inst.URL)
	fmt.Fprintf(out, "数据目录: %s\n", inst.DataDir)
	if inst.LogFile != "" {
		fmt.Fprintf(out, "日志文件: %s\n", inst.LogFile)
	}
	fmt.Fprintf(out, "查看状态: gbin aiusage %s --status | 停止服务: gbin aiusage %s --stop\n", inst.Provider, inst.Provider)

	if !opts.noOpen {
		openBrowser(inst.URL)
	}
	return nil
}

func diffAiusageInstanceFlags(cmd *cobra.Command, existing aiusageInstance, dataDir string, opts aiusageOptions) []string {
	var diffs []string
	flags := cmd.Flags()
	if flags.Changed("host") && opts.host != existing.Host {
		diffs = append(diffs, fmt.Sprintf("--host=%s", opts.host))
	}
	if flags.Changed("port") && opts.port != existing.Port {
		diffs = append(diffs, fmt.Sprintf("--port=%d", opts.port))
	}
	if flags.Changed("data-dir") && filepath.Clean(dataDir) != filepath.Clean(existing.DataDir) {
		diffs = append(diffs, fmt.Sprintf("--data-dir=%s", dataDir))
	}
	return diffs
}

func runAiusageWeb(cmd *cobra.Command, provider aiusageProvider, dataDir string, opts aiusageOptions) error {
	if _, err := provider.Load(dataDir); err != nil {
		return err
	}

	addr := net.JoinHostPort(opts.host, strconv.Itoa(opts.port))
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("监听地址 %s 失败: %w", addr, err)
	}
	defer ln.Close()

	displayHost := opts.host
	if displayHost == "0.0.0.0" || displayHost == "::" {
		displayHost = "127.0.0.1"
	}
	actualPort := ln.Addr().(*net.TCPAddr).Port
	baseURL := fmt.Sprintf("http://%s", net.JoinHostPort(displayHost, strconv.Itoa(actualPort)))

	daemonChild := daemon.IsChild(aiusageDaemonEnv)
	inst := aiusageInstance{
		Service:   "aiusage",
		Provider:  provider.Name(),
		PID:       os.Getpid(),
		Host:      opts.host,
		Port:      actualPort,
		URL:       baseURL,
		Detail:    fmt.Sprintf("%s (%s)", provider.Name(), dataDir),
		DataDir:   dataDir,
		Daemon:    daemonChild,
		LogFile:   daemon.LogFile(aiusageDaemonEnv),
		StartedAt: time.Now(),
	}
	if err := saveAiusageInstance(inst); err != nil {
		return fmt.Errorf("保存实例状态失败: %w", err)
	}
	defer removeAiusageInstanceIfPID(provider.Name(), inst.PID)

	mux := newAiusageWebMux(provider, dataDir, opts)
	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	baseCtx := cmd.Context()
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	ctx, stop := signal.NotifyContext(baseCtx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		if serveErr := srv.Serve(ln); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
			return
		}
		errCh <- nil
	}()

	_ = daemon.SignalReady(aiusageDaemonEnv, inst)

	fmt.Fprintf(cmd.OutOrStdout(), "AI 用量仪表盘 (%s) 已启动: %s\n", provider.Name(), baseURL)
	fmt.Fprintf(cmd.OutOrStdout(), "数据目录: %s（每 5 秒自动刷新，按 Ctrl+C 退出）\n", dataDir)

	if !opts.noOpen && !daemonChild {
		openBrowserAsync(baseURL)
	}

	select {
	case serveErr := <-errCh:
		return serveErr
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
		return <-errCh
	}
}

func openBrowser(targetURL string) {
	var c *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		c = exec.Command("open", targetURL)
	case "linux":
		c = exec.Command("xdg-open", targetURL)
	default:
		return
	}
	_ = c.Start()
}

func openBrowserAsync(targetURL string) {
	go openBrowser(targetURL)
}

type aiusageWebProviderInfo struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	DataDir     string `json:"data_dir"`
	Available   bool   `json:"available"`
}

type aiusageWebProvidersResp struct {
	DefaultProvider string                   `json:"default_provider"`
	Providers       []aiusageWebProviderInfo `json:"providers"`
}

var errUnknownWebProvider = errors.New("unknown provider")

func resolveWebProvider(queryProvider string, defaultProvider aiusageProvider, defaultDataDir string) (aiusageProvider, string, error) {
	name := strings.ToLower(strings.TrimSpace(queryProvider))
	if name == "" || name == defaultProvider.Name() {
		return defaultProvider, defaultDataDir, nil
	}
	p, ok := aiusageProviders[name]
	if !ok {
		return nil, "", fmt.Errorf("%w: 不支持的 provider %q（当前可用: %s）", errUnknownWebProvider, queryProvider, strings.Join(availableAiusageProviders(), ", "))
	}
	dir, err := p.DefaultDataDir()
	if err != nil {
		return nil, "", err
	}
	return p, dir, nil
}

func newAiusageWebMux(provider aiusageProvider, dataDir string, defaultOpts aiusageOptions) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, aiusageWebHTML)
	})

	mux.HandleFunc("/api/providers", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
			return
		}
		names := availableAiusageProviders()
		items := make([]aiusageWebProviderInfo, 0, len(names))
		for _, name := range names {
			p := aiusageProviders[name]
			dir := ""
			if name == provider.Name() {
				dir = dataDir
			} else if d, err := p.DefaultDataDir(); err == nil {
				dir = d
			}
			avail := false
			if dir != "" {
				if fi, err := os.Stat(dir); err == nil && fi.IsDir() {
					avail = true
				}
			}
			items = append(items, aiusageWebProviderInfo{
				Name:        name,
				Description: p.Description(),
				DataDir:     dir,
				Available:   avail,
			})
		}
		writeWebJSON(w, http.StatusOK, aiusageWebProvidersResp{
			DefaultProvider: provider.Name(),
			Providers:       items,
		})
	})

	mux.HandleFunc("/api/overview", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
			return
		}
		q := r.URL.Query()
		targetProvider, targetDataDir, err := resolveWebProvider(q.Get("provider"), provider, dataDir)
		if err != nil {
			status := http.StatusInternalServerError
			if errors.Is(err, errUnknownWebProvider) {
				status = http.StatusBadRequest
			}
			writeWebJSONError(w, status, err.Error())
			return
		}

		reqOpts := aiusageOptions{
			by:      aiusageBySession,
			top:     0,
			days:    defaultOpts.days,
			model:   strings.TrimSpace(q.Get("model")),
			project: strings.TrimSpace(q.Get("project")),
			flat:    defaultOpts.flat,
		}
		if daysStr := strings.TrimSpace(q.Get("days")); daysStr != "" {
			if d, err := strconv.Atoi(daysStr); err == nil && d >= 0 {
				reqOpts.days = d
			}
		}
		if flatStr := strings.TrimSpace(q.Get("flat")); flatStr != "" {
			reqOpts.flat = flatStr == "1" || strings.EqualFold(flatStr, "true")
		}

		rawSessions, err := targetProvider.Load(targetDataDir)
		if err != nil {
			status := http.StatusInternalServerError
			if targetProvider.Name() != provider.Name() {
				status = http.StatusNotFound
			}
			writeWebJSONError(w, status, err.Error())
			return
		}

		report := buildAiusageReport(targetProvider.Name(), targetDataDir, rawSessions, reqOpts, time.Now())
		if search := strings.ToLower(strings.TrimSpace(q.Get("q"))); search != "" {
			var filtered []aiusageSession
			for _, s := range report.Sessions {
				if matchAiusageSearch(s, search) {
					filtered = append(filtered, s)
				}
			}
			report.Sessions = filtered
		}
		writeWebJSON(w, http.StatusOK, report)
	})

	mux.HandleFunc("/api/session/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
			return
		}
		id := strings.TrimPrefix(r.URL.Path, "/api/session/")
		id = strings.TrimSpace(id)
		if id == "" {
			writeWebJSONError(w, http.StatusBadRequest, "缺少会话 ID")
			return
		}

		q := r.URL.Query()
		targetProvider, targetDataDir, err := resolveWebProvider(q.Get("provider"), provider, dataDir)
		if err != nil {
			status := http.StatusInternalServerError
			if errors.Is(err, errUnknownWebProvider) {
				status = http.StatusBadRequest
			}
			writeWebJSONError(w, status, err.Error())
			return
		}

		reqOpts := aiusageOptions{
			id:      id,
			model:   strings.TrimSpace(q.Get("model")),
			project: strings.TrimSpace(q.Get("project")),
			flat:    defaultOpts.flat,
			days:    defaultOpts.days,
		}
		if daysStr := strings.TrimSpace(q.Get("days")); daysStr != "" {
			if d, err := strconv.Atoi(daysStr); err == nil && d >= 0 {
				reqOpts.days = d
			}
		}
		if flatStr := strings.TrimSpace(q.Get("flat")); flatStr != "" {
			reqOpts.flat = flatStr == "1" || strings.EqualFold(flatStr, "true")
		}

		rawSessions, err := targetProvider.Load(targetDataDir)
		if err != nil {
			status := http.StatusInternalServerError
			if targetProvider.Name() != provider.Name() {
				status = http.StatusNotFound
			}
			writeWebJSONError(w, status, err.Error())
			return
		}
		detail, err := buildAiusageSessionDetail(rawSessions, reqOpts, time.Now())
		if err != nil {
			writeWebJSONError(w, http.StatusNotFound, err.Error())
			return
		}
		writeWebJSON(w, http.StatusOK, detail)
	})

	return mux
}

func matchAiusageSearch(s aiusageSession, search string) bool {
	if strings.Contains(strings.ToLower(s.Title), search) ||
		strings.Contains(strings.ToLower(s.ID), search) ||
		strings.Contains(strings.ToLower(strings.Join(s.Projects, ",")), search) {
		return true
	}
	for _, m := range s.MCPs {
		if strings.Contains(strings.ToLower(m.Name), search) {
			return true
		}
	}
	for _, sk := range s.Skills {
		if strings.Contains(strings.ToLower(sk.Name), search) {
			return true
		}
	}
	return false
}

func writeWebJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeWebJSONError(w http.ResponseWriter, status int, msg string) {
	writeWebJSON(w, status, map[string]string{"error": msg})
}

const aiusageWebHTML = `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>AI 用量与缓存命中率仪表盘</title>
<style>
  :root {
    --bg: #0b1020;
    --panel: #12192d;
    --panel-2: #18223d;
    --border: #243152;
    --text: #e6ecf8;
    --muted: #8b98b8;
    --accent: #60a5fa;
    --cache: #34d399;
    --uncached: #f59e0b;
    --output: #a78bfa;
    --danger: #f87171;
  }
  * { box-sizing: border-box; }
  body {
    margin: 0;
    font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, "PingFang SC", "Microsoft YaHei", sans-serif;
    background: var(--bg);
    color: var(--text);
    line-height: 1.5;
  }
  .container { max-width: 1360px; margin: 0 auto; padding: 20px 24px 40px; }
  .header { display: flex; flex-wrap: wrap; justify-content: space-between; align-items: center; gap: 12px; margin-bottom: 18px; }
  .title-wrap h1 { margin: 0; font-size: 20px; font-weight: 600; display: flex; align-items: center; gap: 10px; }
  .badge { font-size: 12px; padding: 2px 8px; border-radius: 999px; background: rgba(96,165,250,0.16); color: var(--accent); border: 1px solid rgba(96,165,250,0.35); }
  .subtitle { font-size: 12px; color: var(--muted); margin-top: 4px; word-break: break-all; }
  .header-right { display: flex; flex-wrap: wrap; align-items: center; gap: 12px; }
  .provider-tabs { display: inline-flex; gap: 4px; padding: 4px; border-radius: 10px; background: var(--panel); border: 1px solid var(--border); }
  .provider-tab {
    background: transparent; border: 1px solid transparent; color: var(--muted);
    border-radius: 7px; padding: 5px 12px; font-size: 12px; font-weight: 600; letter-spacing: 0.04em;
  }
  .provider-tab:hover { color: var(--text); border-color: transparent; background: rgba(96,165,250,0.08); }
  .provider-tab.active { background: rgba(96,165,250,0.18); color: var(--accent); border-color: rgba(96,165,250,0.38); }
  .provider-tab.unavailable { opacity: 0.55; }
  .controls {
    display: flex; flex-wrap: wrap; gap: 10px; align-items: center;
    background: var(--panel); border: 1px solid var(--border); border-radius: 12px; padding: 12px 14px; margin-bottom: 18px;
  }
  select, input[type="text"], button {
    background: var(--panel-2); color: var(--text); border: 1px solid var(--border);
    border-radius: 8px; padding: 6px 10px; font-size: 13px; outline: none;
  }
  select:focus, input[type="text"]:focus { border-color: var(--accent); }
  button { cursor: pointer; transition: border-color .15s, background .15s; }
  button:hover { border-color: var(--accent); }
  .toggle { display: inline-flex; align-items: center; gap: 6px; font-size: 13px; color: var(--muted); cursor: pointer; user-select: none; }
  .spacer { flex: 1; }
  .kpis { display: grid; grid-template-columns: repeat(auto-fit, minmax(190px, 1fr)); gap: 12px; margin-bottom: 18px; }
  .kpi {
    background: var(--panel); border: 1px solid var(--border); border-radius: 12px; padding: 14px 16px;
  }
  .kpi-label { font-size: 12px; color: var(--muted); }
  .kpi-val { font-size: 24px; font-weight: 700; margin-top: 4px; font-variant-numeric: tabular-nums; }
  .kpi-sub { font-size: 12px; color: var(--muted); margin-top: 4px; }
  .bar { height: 6px; background: var(--panel-2); border-radius: 999px; overflow: hidden; margin-top: 8px; }
  .bar-fill { height: 100%; background: var(--cache); border-radius: 999px; transition: width .25s ease; }
  .grid-2 { display: grid; grid-template-columns: 1.5fr 1fr; gap: 14px; margin-bottom: 18px; }
  @media (max-width: 980px) { .grid-2 { grid-template-columns: 1fr; } }
  .card { background: var(--panel); border: 1px solid var(--border); border-radius: 12px; padding: 14px 16px; overflow: hidden; }
  .card-title { font-size: 14px; font-weight: 600; margin: 0 0 10px; display: flex; justify-content: space-between; align-items: center; }
  .legend { display: flex; gap: 12px; font-size: 12px; color: var(--muted); font-weight: 400; }
  .dot { display: inline-block; width: 9px; height: 9px; border-radius: 2px; margin-right: 4px; vertical-align: middle; }
  table { width: 100%; border-collapse: collapse; font-size: 13px; }
  th, td { text-align: left; padding: 8px 10px; border-bottom: 1px solid var(--border); font-variant-numeric: tabular-nums; }
  th { color: var(--muted); font-weight: 500; font-size: 12px; white-space: nowrap; }
  th.sortable { cursor: pointer; user-select: none; }
  th.sortable:hover { color: var(--text); }
  tr.row-click { cursor: pointer; }
  tr.row-click:hover { background: rgba(96,165,250,0.08); }
  .num { text-align: right; white-space: nowrap; }
  .hit-pill { display: inline-block; padding: 2px 7px; border-radius: 999px; font-size: 12px; font-weight: 600; }
  .hit-high { background: rgba(52,211,153,0.16); color: var(--cache); }
  .hit-mid { background: rgba(245,158,11,0.16); color: var(--uncached); }
  .hit-low { background: rgba(248,113,113,0.16); color: var(--danger); }
  .tags { display: flex; flex-wrap: wrap; gap: 4px; margin-top: 4px; }
  .tag { display: inline-flex; align-items: center; gap: 4px; font-size: 11px; padding: 1px 6px; border-radius: 999px; font-family: ui-monospace, SFMono-Regular, Menlo, monospace; border: 1px solid transparent; }
  .tag-mcp { background: rgba(96,165,250,0.14); color: var(--accent); border-color: rgba(96,165,250,0.28); }
  .tag-skill { background: rgba(167,139,250,0.14); color: var(--output); border-color: rgba(167,139,250,0.28); }
  .tag-tool { background: rgba(148,163,184,0.14); color: var(--text); border-color: rgba(148,163,184,0.28); }
  .tag-cnt { opacity: 0.78; font-size: 10px; }
  .muted { color: var(--muted); }
  .nowrap { white-space: nowrap; }
  .mono { font-family: ui-monospace, SFMono-Regular, Menlo, monospace; font-size: 12px; }
  .drawer-backdrop {
    position: fixed; inset: 0; background: rgba(3,7,18,0.65); display: none; justify-content: flex-end; z-index: 50;
  }
  .drawer-backdrop.open { display: flex; }
  .drawer {
    width: min(1120px, 96vw); height: 100%; background: var(--panel); border-left: 1px solid var(--border);
    padding: 20px 22px; overflow-y: auto; overscroll-behavior: contain; display: flex; flex-direction: column; gap: 16px;
  }
  .drawer > * { flex-shrink: 0; }
  .drawer-header { display: flex; justify-content: space-between; align-items: flex-start; gap: 12px; }
  .drawer-header > div { min-width: 0; flex: 1; }
  .drawer-header h2 { margin: 0; font-size: 18px; overflow-wrap: anywhere; word-break: break-word; }
  .close-btn {
    flex-shrink: 0; width: 32px; height: 32px; padding: 0;
    display: inline-flex; align-items: center; justify-content: center;
    font-size: 20px; line-height: 1; color: var(--muted);
  }
  .close-btn:hover { color: var(--text); }
  .table-wrap { overflow-x: auto; }
  svg { width: 100%; height: auto; display: block; }
</style>
</head>
<body>
<div class="container">
  <div class="header">
    <div class="title-wrap">
      <h1>AI 用量与缓存命中率仪表盘 <span class="badge" id="providerBadge">-</span></h1>
      <div class="subtitle" id="metaLine">加载中...</div>
    </div>
    <div class="header-right">
      <div class="provider-tabs" id="providerTabs" role="tablist" aria-label="AI Provider"></div>
      <div class="subtitle" id="refreshStatus"></div>
    </div>
  </div>

  <div class="controls">
    <select id="daysSelect" title="时间范围">
      <option value="0">全部时间</option>
      <option value="1">最近 24 小时</option>
      <option value="7">最近 7 天</option>
      <option value="30">最近 30 天</option>
    </select>
    <select id="modelSelect" title="筛选模型"><option value="">全部模型</option></select>
    <select id="projectSelect" title="筛选项目"><option value="">全部项目</option></select>
    <input type="text" id="searchInput" placeholder="搜索标题 / ID / 项目 / MCP / Skill..." style="min-width:230px;">
    <label class="toggle"><input type="checkbox" id="flatCheck"> 拆分展示子代理</label>
    <div class="spacer"></div>
    <label class="toggle"><input type="checkbox" id="autoCheck" checked> 每 5 秒自动刷新</label>
    <button id="refreshBtn" type="button">立即刷新</button>
  </div>

  <div class="kpis">
    <div class="kpi"><div class="kpi-label">总 Token 消耗</div><div class="kpi-val" id="kpiTotal">-</div><div class="kpi-sub" id="kpiSessions">-</div></div>
    <div class="kpi"><div class="kpi-label">缓存读取 (Cache Read)</div><div class="kpi-val" style="color:var(--cache)" id="kpiCache">-</div><div class="kpi-sub" id="kpiTotalInput">-</div></div>
    <div class="kpi"><div class="kpi-label">未命中输入 (Uncached)</div><div class="kpi-val" style="color:var(--uncached)" id="kpiUncached">-</div><div class="kpi-sub">需全价计入的新增输入</div></div>
    <div class="kpi"><div class="kpi-label">输出 (Output)</div><div class="kpi-val" style="color:var(--output)" id="kpiOutput">-</div><div class="kpi-sub" id="kpiSteps">-</div></div>
    <div class="kpi">
      <div class="kpi-label">整体缓存命中率</div>
      <div class="kpi-val" id="kpiHit">-</div>
      <div class="bar"><div class="bar-fill" id="kpiHitBar" style="width:0%"></div></div>
    </div>
  </div>

  <div class="grid-2">
    <div class="card">
      <div class="card-title">
        <span>每日 Token 构成与缓存命中率趋势</span>
        <span class="legend">
          <span><span class="dot" style="background:var(--cache)"></span>缓存读取</span>
          <span><span class="dot" style="background:var(--uncached)"></span>未命中输入</span>
          <span><span class="dot" style="background:var(--output)"></span>输出</span>
          <span><span class="dot" style="background:#38bdf8"></span>命中率%</span>
        </span>
      </div>
      <div id="dailyChart"></div>
    </div>
    <div class="card">
      <div class="card-title"><span>模型用量分布</span></div>
      <div class="table-wrap">
        <table>
          <thead><tr><th>模型</th><th class="num">步数</th><th class="num">未命中</th><th class="num">缓存读</th><th class="num">命中率</th></tr></thead>
          <tbody id="modelBody"></tbody>
        </table>
      </div>
    </div>
  </div>

  <div class="card">
    <div class="card-title"><span>会话列表（点击任意行查看逐轮缓存波动与子代理明细）</span><span class="muted" id="sessionCountHint"></span></div>
    <div class="table-wrap">
      <table>
        <thead>
          <tr>
            <th>ID</th>
            <th>标题</th>
            <th>项目</th>
            <th class="num sortable" data-sort="last_activity">最后活跃</th>
            <th class="num sortable" data-sort="steps">步数</th>
            <th class="num sortable" data-sort="uncached_input">未命中输入</th>
            <th class="num sortable" data-sort="cache_read">缓存读取</th>
            <th class="num sortable" data-sort="output">输出</th>
            <th class="num sortable" data-sort="total_tokens">总计</th>
            <th class="num sortable" data-sort="cache_hit_rate">命中率</th>
          </tr>
        </thead>
        <tbody id="sessionBody"></tbody>
      </table>
    </div>
  </div>
</div>

<div class="drawer-backdrop" id="drawerBackdrop">
  <div class="drawer">
    <div class="drawer-header">
      <div>
        <h2 id="drawerTitle">会话详情</h2>
        <div class="subtitle mono" id="drawerMeta"></div>
      </div>
      <button type="button" id="closeDrawerBtn" class="close-btn" aria-label="关闭" title="关闭">×</button>
    </div>
    <div class="card" id="drawerUsageCard" style="display:none">
      <div class="card-title"><span>实际调用的 MCP 与 Skill</span></div>
      <div id="drawerUsageTags" class="tags"></div>
    </div>
    <div class="card">
      <div class="card-title"><span>逐轮缓存命中率与输入构成</span></div>
      <div id="drawerChart"></div>
    </div>
    <div class="card" id="drawerSubagentCard" style="display:none">
      <div class="card-title"><span>子代理明细</span></div>
      <div class="table-wrap">
        <table>
          <thead><tr><th>ID</th><th class="num">步数</th><th class="num">未命中</th><th class="num">缓存读</th><th class="num">输出</th><th class="num">命中率</th></tr></thead>
          <tbody id="drawerSubagentBody"></tbody>
        </table>
      </div>
    </div>
    <div class="card">
      <div class="card-title"><span>逐轮步进记录</span></div>
      <div class="table-wrap">
        <table>
          <thead><tr><th>时间</th><th>归属</th><th>步骤</th><th>模型</th><th class="num">未命中</th><th class="num">缓存读</th><th class="num">输出</th><th class="num">命中率</th><th>工具</th></tr></thead>
          <tbody id="drawerStepBody"></tbody>
        </table>
      </div>
    </div>
  </div>
</div>

<script>
(() => {
  const state = { sortBy: 'last_activity', sortDir: 'desc', data: null, activeSessionId: null, timer: null, activeProvider: '', providers: [] };
  const $ = (id) => document.getElementById(id);

  function fmtTok(n) {
    if (n >= 1e9) return (n / 1e9).toFixed(2) + 'B';
    if (n >= 1e6) return (n / 1e6).toFixed(2) + 'M';
    if (n >= 1e3) return (n / 1e3).toFixed(1) + 'K';
    return String(n || 0);
  }
  function fmtExact(n) { return (n || 0).toLocaleString('en-US'); }
  function fmtTime(iso) {
    if (!iso || iso.startsWith('0001-')) return '-';
    const d = new Date(iso);
    if (isNaN(d.getTime())) return '-';
    const p = (v) => String(v).padStart(2, '0');
    return p(d.getMonth() + 1) + '-' + p(d.getDate()) + ' ' + p(d.getHours()) + ':' + p(d.getMinutes());
  }
  function hitClass(rate) {
    if (rate >= 80) return 'hit-high';
    if (rate >= 50) return 'hit-mid';
    return 'hit-low';
  }
  function esc(s) {
    return String(s || '').replace(/[&<>"']/g, (c) => ({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[c]));
  }
  function renderUsageTags(mcps, skills, maxPerKind) {
    const buildKind = (items, cls, prefix) => {
      if (!items || !items.length) return '';
      const limit = maxPerKind > 0 ? maxPerKind : items.length;
      const visible = items.slice(0, limit);
      let html = visible.map(it => '<span class="tag ' + cls + '">' + prefix + ': ' + esc(it.name) + ' <span class="tag-cnt">×' + it.count + '</span></span>').join('');
      if (items.length > limit) {
        html += '<span class="tag ' + cls + '">+' + (items.length - limit) + '</span>';
      }
      return html;
    };
    return buildKind(mcps, 'tag-mcp', 'MCP') + buildKind(skills, 'tag-skill', 'Skill');
  }
  function renderStepTools(st) {
    const tools = st.tools || [];
    const skills = st.skills || [];
    if (!tools.length && !skills.length) {
      return st.tool_calls > 0 ? '<span class="muted">' + st.tool_calls + '</span>' : '<span class="muted">-</span>';
    }
    const toolHtml = tools.map(it => {
      const cls = it.name.includes(':') ? 'tag-mcp' : 'tag-tool';
      const cnt = it.count > 1 ? ' <span class="tag-cnt">×' + it.count + '</span>' : '';
      return '<span class="tag ' + cls + '" title="' + esc(it.name) + ' ×' + it.count + '">' + esc(it.name) + cnt + '</span>';
    }).join('');
    const skillHtml = skills.map(it => {
      const cnt = it.count > 1 ? ' <span class="tag-cnt">×' + it.count + '</span>' : '';
      return '<span class="tag tag-skill" title="Skill: ' + esc(it.name) + ' ×' + it.count + '">Skill: ' + esc(it.name) + cnt + '</span>';
    }).join('');
    return '<div class="tags" style="margin-top:0">' + toolHtml + skillHtml + '</div>';
  }

  function buildParams() {
    const p = new URLSearchParams();
    if (state.activeProvider) p.set('provider', state.activeProvider);
    p.set('days', $('daysSelect').value);
    if ($('modelSelect').value) p.set('model', $('modelSelect').value);
    if ($('projectSelect').value) p.set('project', $('projectSelect').value);
    if ($('searchInput').value.trim()) p.set('q', $('searchInput').value.trim());
    p.set('flat', $('flatCheck').checked ? '1' : '0');
    return p;
  }

  function renderProviderTabs() {
    const wrap = $('providerTabs');
    if (!state.providers.length) {
      wrap.innerHTML = '';
      return;
    }
    wrap.innerHTML = state.providers.map(p => {
      const cls = ['provider-tab'];
      if (p.name === state.activeProvider) cls.push('active');
      if (!p.available) cls.push('unavailable');
      const title = p.description + (p.available ? '' : '（本机暂无数据目录）');
      return '<button type="button" role="tab" class="' + cls.join(' ') + '" data-provider="' + esc(p.name) + '" title="' + esc(title) + '">' + esc(p.name.toUpperCase()) + '</button>';
    }).join('');
    wrap.querySelectorAll('button.provider-tab').forEach(btn => {
      btn.addEventListener('click', () => switchProvider(btn.dataset.provider));
    });
  }

  function switchProvider(name) {
    if (!name || name === state.activeProvider) return;
    state.activeProvider = name;
    renderProviderTabs();
    const u = new URL(window.location.href);
    u.searchParams.set('provider', name);
    window.history.replaceState(null, '', u.pathname + u.search);
    $('modelSelect').value = '';
    $('projectSelect').value = '';
    closeDrawer();
    loadOverview().catch(err => renderLoadError(err));
  }

  function renderLoadError(err) {
    state.data = null;
    const badge = state.activeProvider ? state.activeProvider.toUpperCase() : '-';
    $('providerBadge').textContent = badge;
    $('metaLine').textContent = '加载失败: ' + (err && err.message ? err.message : '未知错误');
    $('refreshStatus').textContent = '更新于 ' + new Date().toLocaleTimeString();
    $('kpiTotal').textContent = '-';
    $('kpiTotal').title = '';
    $('kpiSessions').textContent = '暂无可用会话';
    $('kpiCache').textContent = '-';
    $('kpiCache').title = '';
    $('kpiTotalInput').textContent = '总输入 -';
    $('kpiUncached').textContent = '-';
    $('kpiUncached').title = '';
    $('kpiOutput').textContent = '-';
    $('kpiSteps').textContent = '共 0 步请求';
    $('kpiHit').textContent = '-';
    $('kpiHitBar').style.width = '0%';
    renderDailyChart([]);
    renderModelTable([]);
    renderSessionsTable([]);
  }

  async function initProviders() {
    const res = await fetch('/api/providers');
    if (!res.ok) return;
    const data = await res.json();
    state.providers = data.providers || [];
    const urlProvider = (new URLSearchParams(window.location.search).get('provider') || '').trim().toLowerCase();
    const valid = state.providers.some(p => p.name === urlProvider);
    state.activeProvider = valid ? urlProvider : (data.default_provider || (state.providers[0] ? state.providers[0].name : ''));
    renderProviderTabs();
  }

  async function loadOverview() {
    const res = await fetch('/api/overview?' + buildParams().toString());
    const data = await res.json();
    if (!res.ok) {
      const err = new Error(data.error || '加载失败');
      renderLoadError(err);
      return;
    }
    state.data = data;
    renderOverview(data);
    if (state.activeSessionId) {
      loadSessionDetail(state.activeSessionId, true);
    }
  }

  function syncSelect(el, options, placeholder) {
    const prev = el.value;
    el.innerHTML = '<option value="">' + placeholder + '</option>' +
      (options || []).map(v => '<option value="' + esc(v) + '">' + esc(v) + '</option>').join('');
    if (options && options.includes(prev)) el.value = prev;
  }

  function renderOverview(d) {
    $('providerBadge').textContent = d.provider.toUpperCase();
    $('metaLine').textContent = '数据目录: ' + d.data_dir;
    $('refreshStatus').textContent = '更新于 ' + new Date().toLocaleTimeString();
    syncSelect($('modelSelect'), d.models, '全部模型');
    syncSelect($('projectSelect'), d.projects, '全部项目');

    const m = d.summary.metrics;
    $('kpiTotal').textContent = fmtTok(m.total_tokens);
    $('kpiTotal').title = fmtExact(m.total_tokens);
    $('kpiSessions').textContent = d.flat
      ? d.summary.session_count + ' 个会话'
      : d.summary.session_count + ' 个主会话（含 ' + d.summary.subagent_count + ' 个子代理）';
    $('kpiCache').textContent = fmtTok(m.cache_read);
    $('kpiCache').title = fmtExact(m.cache_read);
    $('kpiTotalInput').textContent = '总输入 ' + fmtTok(m.total_input);
    $('kpiUncached').textContent = fmtTok(m.uncached_input);
    $('kpiUncached').title = fmtExact(m.uncached_input);
    $('kpiOutput').textContent = fmtTok(m.output);
    $('kpiSteps').textContent = '共 ' + fmtExact(m.steps) + ' 步请求';
    $('kpiHit').textContent = m.cache_hit_rate.toFixed(1) + '%';
    $('kpiHitBar').style.width = Math.min(100, Math.max(0, m.cache_hit_rate)).toFixed(1) + '%';

    renderDailyChart(d.by_day || []);
    renderModelTable(d.by_model || []);
    renderSessionsTable(d.sessions || []);
  }

  function renderDailyChart(days) {
    const el = $('dailyChart');
    if (!days.length) {
      el.innerHTML = '<div class="muted" style="padding:30px 0;text-align:center;">暂无每日趋势数据</div>';
      return;
    }
    const items = [...days].slice(0, 21).reverse();
    const W = 720, H = 220, padL = 48, padR = 42, padT = 16, padB = 34;
    const plotW = W - padL - padR, plotH = H - padT - padB;
    const maxTok = Math.max(1, ...items.map(d => d.metrics.total_tokens));
    const stepW = plotW / items.length;
    const barW = Math.min(24, Math.max(8, stepW * 0.6));

    let bars = '', labels = '', points = [];
    items.forEach((d, idx) => {
      const cx = padL + stepW * idx + stepW / 2;
      const x = cx - barW / 2;
      const m = d.metrics;
      const hCache = (m.cache_read / maxTok) * plotH;
      const hUncached = (m.uncached_input / maxTok) * plotH;
      const hOut = (m.output / maxTok) * plotH;
      const yCache = padT + plotH - hCache;
      const yUncached = yCache - hUncached;
      const yOut = yUncached - hOut;

      bars += '<g><title>' + esc(d.key) + ': 总计 ' + fmtExact(m.total_tokens) + ' | 命中率 ' + m.cache_hit_rate.toFixed(1) + '%</title>'
        + '<rect x="' + x.toFixed(1) + '" y="' + yCache.toFixed(1) + '" width="' + barW.toFixed(1) + '" height="' + hCache.toFixed(1) + '" fill="var(--cache)" rx="1"/>'
        + '<rect x="' + x.toFixed(1) + '" y="' + yUncached.toFixed(1) + '" width="' + barW.toFixed(1) + '" height="' + hUncached.toFixed(1) + '" fill="var(--uncached)" rx="1"/>'
        + '<rect x="' + x.toFixed(1) + '" y="' + yOut.toFixed(1) + '" width="' + barW.toFixed(1) + '" height="' + hOut.toFixed(1) + '" fill="var(--output)" rx="1"/></g>';

      const py = padT + plotH - (m.cache_hit_rate / 100) * plotH;
      points.push(cx.toFixed(1) + ',' + py.toFixed(1));

      if (items.length <= 10 || idx % Math.ceil(items.length / 8) === 0 || idx === items.length - 1) {
        labels += '<text x="' + cx.toFixed(1) + '" y="' + (H - 10) + '" text-anchor="middle" fill="#8b98b8" font-size="10">' + esc(d.key.slice(5)) + '</text>';
      }
    });

    const line = points.length > 1 ? '<polyline fill="none" stroke="#38bdf8" stroke-width="2" points="' + points.join(' ') + '"/>' : '';
    const dots = points.map(p => {
      const xy = p.split(',');
      return '<circle cx="' + xy[0] + '" cy="' + xy[1] + '" r="3" fill="#38bdf8"/>';
    }).join('');

    el.innerHTML = '<svg viewBox="0 0 ' + W + ' ' + H + '">'
      + '<line x1="' + padL + '" y1="' + padT + '" x2="' + padL + '" y2="' + (padT + plotH) + '" stroke="#243152"/>'
      + '<line x1="' + padL + '" y1="' + (padT + plotH) + '" x2="' + (W - padR) + '" y2="' + (padT + plotH) + '" stroke="#243152"/>'
      + '<text x="' + (padL - 6) + '" y="' + (padT + 8) + '" text-anchor="end" fill="#8b98b8" font-size="10">' + fmtTok(maxTok) + '</text>'
      + '<text x="' + (W - padR + 6) + '" y="' + (padT + 8) + '" text-anchor="start" fill="#38bdf8" font-size="10">100%</text>'
      + '<text x="' + (W - padR + 6) + '" y="' + (padT + plotH) + '" text-anchor="start" fill="#38bdf8" font-size="10">0%</text>'
      + bars + line + dots + labels
      + '</svg>';
  }

  function renderModelTable(models) {
    const body = $('modelBody');
    if (!models.length) {
      body.innerHTML = '<tr><td colspan="5" class="muted">暂无数据</td></tr>';
      return;
    }
    body.innerHTML = models.map(g => '<tr>'
      + '<td class="mono">' + esc(g.key) + '</td>'
      + '<td class="num">' + g.metrics.steps + '</td>'
      + '<td class="num">' + fmtTok(g.metrics.uncached_input) + '</td>'
      + '<td class="num">' + fmtTok(g.metrics.cache_read) + '</td>'
      + '<td class="num"><span class="hit-pill ' + hitClass(g.metrics.cache_hit_rate) + '">' + g.metrics.cache_hit_rate.toFixed(1) + '%</span></td>'
      + '</tr>').join('');
  }

  function sortValue(s, key) {
    if (key === 'last_activity') return new Date(s.last_activity || 0).getTime();
    return s.metrics[key] || 0;
  }

  function renderSessionsTable(sessions) {
    const sorted = [...sessions].sort((a, b) => {
      const va = sortValue(a, state.sortBy), vb = sortValue(b, state.sortBy);
      return state.sortDir === 'asc' ? va - vb : vb - va;
    });
    $('sessionCountHint').textContent = '共 ' + sorted.length + ' 条';
    const body = $('sessionBody');
    if (!sorted.length) {
      body.innerHTML = '<tr><td colspan="10" class="muted">无匹配会话</td></tr>';
      return;
    }
    body.innerHTML = sorted.map(s => {
      const proj = (s.projects && s.projects.length) ? s.projects.join(', ') : '-';
      const subBadge = s.subagent_count > 0 ? ' <span class="badge">+' + s.subagent_count + '子代理</span>' : '';
      const usageTags = renderUsageTags(s.mcps, s.skills, 3);
      const usageLine = usageTags ? '<div class="tags">' + usageTags + '</div>' : '';
      return '<tr class="row-click" data-id="' + esc(s.id) + '">'
        + '<td class="mono">' + esc(s.id.slice(0, 8)) + '</td>'
        + '<td>' + esc(s.title) + subBadge + usageLine + '</td>'
        + '<td class="muted">' + esc(proj) + '</td>'
        + '<td class="num muted">' + fmtTime(s.last_activity) + '</td>'
        + '<td class="num">' + s.metrics.steps + '</td>'
        + '<td class="num" style="color:var(--uncached)">' + fmtTok(s.metrics.uncached_input) + '</td>'
        + '<td class="num" style="color:var(--cache)">' + fmtTok(s.metrics.cache_read) + '</td>'
        + '<td class="num" style="color:var(--output)">' + fmtTok(s.metrics.output) + '</td>'
        + '<td class="num"><strong>' + fmtTok(s.metrics.total_tokens) + '</strong></td>'
        + '<td class="num"><span class="hit-pill ' + hitClass(s.metrics.cache_hit_rate) + '">' + s.metrics.cache_hit_rate.toFixed(1) + '%</span></td>'
        + '</tr>';
    }).join('');
    body.querySelectorAll('tr.row-click').forEach(tr => {
      tr.addEventListener('click', () => loadSessionDetail(tr.dataset.id, false));
    });
  }

  async function loadSessionDetail(id, silent) {
    const p = new URLSearchParams();
    if (state.activeProvider) p.set('provider', state.activeProvider);
    p.set('days', $('daysSelect').value);
    if ($('modelSelect').value) p.set('model', $('modelSelect').value);
    if ($('projectSelect').value) p.set('project', $('projectSelect').value);
    p.set('flat', $('flatCheck').checked ? '1' : '0');
    const res = await fetch('/api/session/' + encodeURIComponent(id) + '?' + p.toString());
    if (!res.ok) {
      if (!silent) alert('加载会话详情失败');
      return;
    }
    const s = await res.json();
    state.activeSessionId = s.id;
    const projText = (s.projects && s.projects.length) ? s.projects.join(', ') : '-';
    $('drawerTitle').textContent = s.title;
    $('drawerMeta').textContent = s.id + ' | 项目: ' + projText + ' | 模型: ' + (s.models || []).join(', ') + ' | 总计 ' + fmtExact(s.metrics.total_tokens) + ' | 命中率 ' + s.metrics.cache_hit_rate.toFixed(1) + '%';

    const usageCard = $('drawerUsageCard');
    const drawerTags = renderUsageTags(s.mcps, s.skills, 0);
    if (drawerTags) {
      usageCard.style.display = 'block';
      $('drawerUsageTags').innerHTML = drawerTags;
    } else {
      usageCard.style.display = 'none';
      $('drawerUsageTags').innerHTML = '';
    }

    renderDrawerChart(s.steps || []);
    const subCard = $('drawerSubagentCard');
    if (s.subagents && s.subagents.length) {
      subCard.style.display = 'block';
      $('drawerSubagentBody').innerHTML = s.subagents.map(sub => '<tr>'
        + '<td class="mono">' + esc(sub.id.slice(0, 8)) + '</td>'
        + '<td class="num">' + sub.metrics.steps + '</td>'
        + '<td class="num">' + fmtExact(sub.metrics.uncached_input) + '</td>'
        + '<td class="num">' + fmtExact(sub.metrics.cache_read) + '</td>'
        + '<td class="num">' + fmtExact(sub.metrics.output) + '</td>'
        + '<td class="num"><span class="hit-pill ' + hitClass(sub.metrics.cache_hit_rate) + '">' + sub.metrics.cache_hit_rate.toFixed(1) + '%</span></td>'
        + '</tr>').join('');
    } else {
      subCard.style.display = 'none';
    }

    $('drawerStepBody').innerHTML = [...(s.steps || [])].reverse().map(st => '<tr>'
      + '<td class="muted nowrap">' + fmtTime(st.created_at) + '</td>'
      + '<td class="mono nowrap">' + (st.is_subagent ? 'sub:' + esc(st.session_id.slice(0, 8)) : '主会话') + '</td>'
      + '<td class="nowrap">' + st.step_index + '</td>'
      + '<td class="mono nowrap">' + esc(st.model) + '</td>'
      + '<td class="num" style="color:var(--uncached)">' + fmtExact(st.uncached_input) + '</td>'
      + '<td class="num" style="color:var(--cache)">' + fmtExact(st.cache_read) + '</td>'
      + '<td class="num" style="color:var(--output)">' + fmtExact(st.output) + '</td>'
      + '<td class="num"><span class="hit-pill ' + hitClass(st.cache_hit_rate) + '">' + st.cache_hit_rate.toFixed(1) + '%</span></td>'
      + '<td>' + renderStepTools(st) + '</td>'
      + '</tr>').join('');
    $('drawerBackdrop').classList.add('open');
    document.body.style.overflow = 'hidden';
  }

  function renderDrawerChart(steps) {
    const el = $('drawerChart');
    if (!steps.length) {
      el.innerHTML = '<div class="muted">无步进数据</div>';
      return;
    }
    const W = 760, H = 170, padL = 46, padR = 40, padT = 14, padB = 24;
    const plotW = W - padL - padR, plotH = H - padT - padB;
    const maxIn = Math.max(1, ...steps.map(s => s.total_input));
    const stepW = plotW / steps.length;
    const barW = Math.max(2, Math.min(18, stepW * 0.65));

    let bars = '', pts = [];
    steps.forEach((s, i) => {
      const cx = padL + stepW * i + stepW / 2;
      const x = cx - barW / 2;
      const hC = (s.cache_read / maxIn) * plotH;
      const hU = (s.uncached_input / maxIn) * plotH;
      const yC = padT + plotH - hC;
      const yU = yC - hU;
      bars += '<g><title>Step ' + s.step_index + ': 未命中 ' + fmtExact(s.uncached_input) + ' | 缓存读 ' + fmtExact(s.cache_read) + ' | 命中率 ' + s.cache_hit_rate.toFixed(1) + '%</title>'
        + '<rect x="' + x.toFixed(1) + '" y="' + yC.toFixed(1) + '" width="' + barW.toFixed(1) + '" height="' + hC.toFixed(1) + '" fill="var(--cache)"/>'
        + '<rect x="' + x.toFixed(1) + '" y="' + yU.toFixed(1) + '" width="' + barW.toFixed(1) + '" height="' + hU.toFixed(1) + '" fill="var(--uncached)"/></g>';
      const py = padT + plotH - (s.cache_hit_rate / 100) * plotH;
      pts.push(cx.toFixed(1) + ',' + py.toFixed(1));
    });
    const line = pts.length > 1 ? '<polyline fill="none" stroke="#38bdf8" stroke-width="2" points="' + pts.join(' ') + '"/>' : '';
    el.innerHTML = '<svg viewBox="0 0 ' + W + ' ' + H + '">'
      + '<line x1="' + padL + '" y1="' + (padT + plotH) + '" x2="' + (W - padR) + '" y2="' + (padT + plotH) + '" stroke="#243152"/>'
      + '<text x="' + (padL - 6) + '" y="' + (padT + 8) + '" text-anchor="end" fill="#8b98b8" font-size="10">' + fmtTok(maxIn) + '</text>'
      + '<text x="' + (W - padR + 6) + '" y="' + (padT + 8) + '" text-anchor="start" fill="#38bdf8" font-size="10">100%</text>'
      + bars + line
      + '</svg>';
  }

  document.querySelectorAll('th.sortable').forEach(th => {
    th.addEventListener('click', () => {
      const k = th.dataset.sort;
      if (state.sortBy === k) state.sortDir = state.sortDir === 'desc' ? 'asc' : 'desc';
      else { state.sortBy = k; state.sortDir = 'desc'; }
      if (state.data) renderSessionsTable(state.data.sessions || []);
    });
  });

  ['daysSelect', 'modelSelect', 'projectSelect', 'flatCheck'].forEach(id => {
    $(id).addEventListener('change', () => loadOverview().catch(console.error));
  });
  let searchTimer = null;
  $('searchInput').addEventListener('input', () => {
    clearTimeout(searchTimer);
    searchTimer = setTimeout(() => loadOverview().catch(console.error), 180);
  });
  $('refreshBtn').addEventListener('click', () => loadOverview().catch(console.error));
  function closeDrawer() {
    state.activeSessionId = null;
    $('drawerBackdrop').classList.remove('open');
    document.body.style.overflow = '';
  }
  $('closeDrawerBtn').addEventListener('click', closeDrawer);
  $('drawerBackdrop').addEventListener('click', (e) => {
    if (e.target === $('drawerBackdrop')) {
      closeDrawer();
    }
  });
  document.addEventListener('keydown', (e) => {
    if (e.key === 'Escape' && state.activeSessionId) {
      closeDrawer();
    }
  });

  function resetAutoTimer() {
    if (state.timer) clearInterval(state.timer);
    if ($('autoCheck').checked) {
      state.timer = setInterval(() => loadOverview().catch(console.error), 5000);
    }
  }
  $('autoCheck').addEventListener('change', resetAutoTimer);

  initProviders()
    .catch(() => {})
    .finally(() => {
      loadOverview().catch(err => renderLoadError(err));
      resetAutoTimer();
    });
})();
</script>
</body>
</html>`
