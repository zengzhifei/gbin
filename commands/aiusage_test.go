package commands_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/zengzhifei/gbin/commands"
)

func runAiusageCmd(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	c := commands.NewAiusage()
	c.SetIn(strings.NewReader(""))
	c.SetOut(&out)
	c.SetErr(&out)
	c.SilenceUsage = true
	c.SilenceErrors = true
	c.SetArgs(args)
	err := c.Execute()
	return out.String(), err
}

func writeTranscript(t *testing.T, dataDir, convID string, lines []string) {
	t.Helper()
	logDir := filepath.Join(dataDir, "brain", convID, ".system_generated", "logs")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	content := strings.Join(lines, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(logDir, "transcript.jsonl"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func buildAiusageFixture(t *testing.T, withDB bool) (string, time.Time) {
	t.Helper()
	dir := t.TempDir()
	now := time.Now().UTC().Truncate(time.Second)
	tRecent1 := now.Add(-2 * time.Hour).Format(time.RFC3339)
	tRecent2 := now.Add(-1 * time.Hour).Format(time.RFC3339)
	tSub := now.Add(-30 * time.Minute).Format(time.RFC3339)
	tOld := now.Add(-10 * 24 * time.Hour).Format(time.RFC3339)

	// 超长内容测试 (>1MB 单行) 确保 bufio.Reader 不会因超长行中断
	hugeContent := strings.Repeat("x", 1200*1024)

	// 创建已知 MCP 目录以验证带下划线的 Eager MCP 前缀匹配（如 agy-fast_fast）
	if err := os.MkdirAll(filepath.Join(dir, "mcp", "agy-fast_fast"), 0o755); err != nil {
		t.Fatal(err)
	}

	// 主会话 aaa-1111
	writeTranscript(t, dir, "aaa-1111", []string{
		fmt.Sprintf(`{"step_index":0,"source":"USER","type":"USER_INPUT","created_at":%q,"content":"<USER_REQUEST>实现 token 统计功能</USER_REQUEST><ADDITIONAL_METADATA>internal_time: 2026</ADDITIONAL_METADATA>"}`, tRecent1),
		`{corrupt json line should be ignored`,
		fmt.Sprintf(`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":%q,"model":"gemini-4-neon-medium","input_tokens":1000,"cache_read_tokens":3000,"output_tokens":500,"content":%q,"tool_calls":[{"name":"mcp_agy-fast_fast_batch_search","args":{}},{"name":"read_file","args":{"Path":"\"/Users/dev/.agents/skills/agy-customizations/SKILL.md\""}}]}`, tRecent1, hugeContent),
		fmt.Sprintf(`{"step_index":3,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":%q,"model":"claude-opus-5-5-medium","input_tokens":500,"cache_read_tokens":1500,"output_tokens":200,"tool_calls":[{"name":"call_mcp_tool","args":{"ServerName":"\"chrome-mine\"","ToolName":"\"list_pages\""}}]}`, tRecent2),
	})

	// 子代理 sub-2222 (父会话 aaa-1111)
	writeTranscript(t, dir, "sub-2222", []string{
		fmt.Sprintf(`{"step_index":0,"source":"USER","type":"USER_INPUT","created_at":%q,"content":"子任务调研"}`, tSub),
		fmt.Sprintf(`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":%q,"model":"gemini-4-neon-medium","input_tokens":200,"cache_read_tokens":800,"output_tokens":100,"tool_calls":[{"name":"mcp_agy-fast_fast_apply_edits","args":{}},{"name":"view_file","args":{"AbsolutePath":"/Users/dev/skills/code-review/SKILL.md"}}]}`, tSub),
	})

	// 跨天历史会话 bbb-3333 (10 天前)
	writeTranscript(t, dir, "bbb-3333", []string{
		fmt.Sprintf(`{"step_index":0,"source":"USER","type":"USER_INPUT","created_at":%q,"content":"历史会话任务"}`, tOld),
		fmt.Sprintf(`{"step_index":1,"source":"SYSTEM","type":"CHECKPOINT","status":"DONE","created_at":%q,"input_tokens":100,"cache_read_tokens":900,"output_tokens":50}`, tOld),
	})

	// 零 token 会话 ccc-4444 (应自动忽略，不污染统计)
	writeTranscript(t, dir, "ccc-4444", []string{
		fmt.Sprintf(`{"step_index":0,"source":"USER","type":"USER_INPUT","created_at":%q,"content":"空会话"}`, tRecent1),
	})

	if withDB {
		if sqlitePath, err := exec.LookPath("sqlite3"); err == nil && sqlitePath != "" {
			dbPath := filepath.Join(dir, "conversation_summaries.db")
			sqlStmt := fmt.Sprintf(`
CREATE TABLE conversation_summaries (
  conversation_id TEXT PRIMARY KEY,
  title TEXT NOT NULL DEFAULT "",
  workspace_uris TEXT NOT NULL DEFAULT "[]",
  parent_conversation_id TEXT NOT NULL DEFAULT "",
  last_modified_time TEXT NOT NULL DEFAULT ""
);
INSERT INTO conversation_summaries VALUES ('aaa-1111', 'Token 统计主会话', '["file:///Users/dev/my%%20app"]', '', %q);
INSERT INTO conversation_summaries VALUES ('sub-2222', '', '["file:///Users/dev/my%%20app"]', 'aaa-1111', %q);
INSERT INTO conversation_summaries VALUES ('bbb-3333', '历史归档会话', '["file:///Users/dev/other-proj"]', '', %q);
`, tRecent2, tSub, tOld)
			cmd := exec.Command(sqlitePath, dbPath)
			cmd.Stdin = strings.NewReader(sqlStmt)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("init sqlite fixture failed: %v\n%s", err, out)
			}
		}
	}

	return dir, now
}

type testMetrics struct {
	Steps         int     `json:"steps"`
	UncachedInput int64   `json:"uncached_input"`
	CacheRead     int64   `json:"cache_read"`
	TotalInput    int64   `json:"total_input"`
	Output        int64   `json:"output"`
	TotalTokens   int64   `json:"total_tokens"`
	CacheHitRate  float64 `json:"cache_hit_rate"`
}

type testNameCount struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}

type testReport struct {
	Provider string `json:"provider"`
	Flat     bool   `json:"flat"`
	By       string `json:"by"`
	Summary  struct {
		SessionCount  int         `json:"session_count"`
		SubagentCount int         `json:"subagent_count"`
		Metrics       testMetrics `json:"metrics"`
	} `json:"summary"`
	Sessions []struct {
		ID            string          `json:"id"`
		Title         string          `json:"title"`
		Projects      []string        `json:"projects"`
		SubagentCount int             `json:"subagent_count"`
		MCPs          []testNameCount `json:"mcps"`
		Skills        []testNameCount `json:"skills"`
		Metrics       testMetrics     `json:"metrics"`
	} `json:"sessions"`
	Groups []struct {
		Key          string      `json:"key"`
		SessionCount int         `json:"session_count"`
		Metrics      testMetrics `json:"metrics"`
	} `json:"groups"`
}

func TestAiusageValidation(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"missing provider", []string{}, "请指定 provider"},
		{"unknown provider", []string{"unknown"}, "不支持的 provider"},
		{"too many args", []string{"agy", "extra"}, "最多只能指定 1 个 provider"},
		{"invalid by", []string{"agy", "--by", "hour"}, "--by 仅支持"},
		{"negative top", []string{"agy", "--top", "-1"}, "--top 不能为负数"},
		{"negative days", []string{"agy", "--days", "-2"}, "--days 不能为负数"},
		{"invalid port", []string{"agy", "--port", "70000"}, "端口超出有效范围"},
		{"web and json", []string{"agy", "--web", "--json"}, "--web 与 --json 不能同时使用"},
		{"web and id", []string{"agy", "--web", "--id", "abc"}, "--web 与 --id 不能同时使用"},
		{"missing data dir", []string{"agy", "--data-dir", filepath.Join(t.TempDir(), "missing")}, "数据目录不存在"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := runAiusageCmd(t, tc.args...)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected error containing %q, got: %v", tc.want, err)
			}
		})
	}
}

func TestAiusageAggregationAndRollup(t *testing.T) {
	dir, _ := buildAiusageFixture(t, true)
	hasSQLite := false
	if _, err := os.Stat(filepath.Join(dir, "conversation_summaries.db")); err == nil {
		hasSQLite = true
	}

	// 默认模式（若存在 sqlite3 则归并子代理）
	out, err := runAiusageCmd(t, "agy", "--data-dir", dir, "--json")
	if err != nil {
		t.Fatalf("aiusage json failed: %v", err)
	}
	var rep testReport
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("unmarshal report: %v\n%s", err, out)
	}

	// 总 token 校验：aaa(1000+3000+500 + 500+1500+200 = 6700) + sub(200+800+100 = 1100) + bbb(100+900+50 = 1050) = 8850
	if rep.Summary.Metrics.Steps != 4 {
		t.Fatalf("expected 4 total steps, got %d", rep.Summary.Metrics.Steps)
	}
	if rep.Summary.Metrics.UncachedInput != 1800 || rep.Summary.Metrics.CacheRead != 6200 || rep.Summary.Metrics.Output != 850 {
		t.Fatalf("unexpected summary metrics: %+v", rep.Summary.Metrics)
	}
	if rep.Summary.Metrics.TotalInput != 8000 || rep.Summary.Metrics.TotalTokens != 8850 {
		t.Fatalf("unexpected totals: %+v", rep.Summary.Metrics)
	}
	// 命中率 = 6200 / 8000 * 100 = 77.5%
	if rep.Summary.Metrics.CacheHitRate < 77.49 || rep.Summary.Metrics.CacheHitRate > 77.51 {
		t.Fatalf("expected 77.5%% cache hit rate, got %.4f", rep.Summary.Metrics.CacheHitRate)
	}

	if hasSQLite {
		if rep.Summary.SessionCount != 2 || rep.Summary.SubagentCount != 1 {
			t.Fatalf("expected 2 rolled-up sessions and 1 subagent, got %d/%d", rep.Summary.SessionCount, rep.Summary.SubagentCount)
		}
		first := rep.Sessions[0]
		if first.ID != "aaa-1111" || first.Title != "Token 统计主会话" || first.SubagentCount != 1 {
			t.Fatalf("unexpected first rolled-up session: %+v", first)
		}
		if len(first.Projects) != 1 || first.Projects[0] != "my app" {
			t.Fatalf("expected decoded project name 'my app', got %v", first.Projects)
		}
		// aaa-1111 + sub-2222: uncached=1700, cache=5300, output=800
		if first.Metrics.UncachedInput != 1700 || first.Metrics.CacheRead != 5300 || first.Metrics.Output != 800 {
			t.Fatalf("unexpected rolled-up session metrics: %+v", first.Metrics)
		}
		if len(first.MCPs) != 2 || first.MCPs[0].Name != "agy-fast_fast" || first.MCPs[0].Count != 2 || first.MCPs[1].Name != "chrome-mine" || first.MCPs[1].Count != 1 {
			t.Fatalf("unexpected rolled-up MCPs: %+v", first.MCPs)
		}
		if len(first.Skills) != 2 || first.Skills[0].Name != "agy-customizations" || first.Skills[0].Count != 1 || first.Skills[1].Name != "code-review" || first.Skills[1].Count != 1 {
			t.Fatalf("unexpected rolled-up Skills: %+v", first.Skills)
		}
	}

	// --flat 平铺模式
	flatOut, err := runAiusageCmd(t, "agy", "--data-dir", dir, "--flat", "--json")
	if err != nil {
		t.Fatalf("aiusage --flat failed: %v", err)
	}
	var flatRep testReport
	if err := json.Unmarshal([]byte(flatOut), &flatRep); err != nil {
		t.Fatal(err)
	}
	if flatRep.Summary.SessionCount != 3 {
		t.Fatalf("expected 3 flat sessions, got %d", flatRep.Summary.SessionCount)
	}

	// --days 2 与 --model 过滤
	filteredOut, err := runAiusageCmd(t, "agy", "--data-dir", dir, "--days", "2", "--model", "claude", "--json")
	if err != nil {
		t.Fatalf("aiusage filtered failed: %v", err)
	}
	var filteredRep testReport
	if err := json.Unmarshal([]byte(filteredOut), &filteredRep); err != nil {
		t.Fatal(err)
	}
	if filteredRep.Summary.Metrics.Steps != 1 || filteredRep.Summary.Metrics.TotalTokens != 2200 {
		t.Fatalf("unexpected filtered metrics: %+v", filteredRep.Summary.Metrics)
	}

	// --by model 与 CHECKPOINT 标签
	modelOut, err := runAiusageCmd(t, "agy", "--data-dir", dir, "--by", "model", "--json")
	if err != nil {
		t.Fatalf("aiusage --by model failed: %v", err)
	}
	var modelRep testReport
	if err := json.Unmarshal([]byte(modelOut), &modelRep); err != nil {
		t.Fatal(err)
	}
	foundCheckpoint := false
	for _, g := range modelRep.Groups {
		if g.Key == "(checkpoint)" {
			foundCheckpoint = true
		}
	}
	if !foundCheckpoint {
		t.Fatalf("expected (checkpoint) group in --by model output: %+v", modelRep.Groups)
	}

	// --by day 人类可读输出
	dayText, err := runAiusageCmd(t, "agy", "--data-dir", dir, "--by", "day")
	if err != nil {
		t.Fatalf("aiusage --by day text failed: %v", err)
	}
	if !strings.Contains(dayText, "AI 用量统计 (agy") || !strings.Contains(dayText, "77.5%") {
		t.Fatalf("unexpected --by day text output:\n%s", dayText)
	}
}

func TestAiusageFallbackWithoutDBAndSessionDetail(t *testing.T) {
	dir, _ := buildAiusageFixture(t, false)

	// 无 DB 时从用户首条消息提取标题并去除 <USER_REQUEST> 标签
	out, err := runAiusageCmd(t, "agy", "--data-dir", dir, "--top", "2")
	if err != nil {
		t.Fatalf("aiusage without db failed: %v", err)
	}
	if !strings.Contains(out, "实现 token 统计功能") || strings.Contains(out, "<USER_REQUEST>") || strings.Contains(out, "ADDITIONAL_METADATA") || strings.Contains(out, "internal_time") {
		t.Fatalf("expected clean fallback title without XML wrapper or metadata, got:\n%s", out)
	}
	if !strings.Contains(out, "仅显示前 2 条") {
		t.Fatalf("expected top truncation hint, got:\n%s", out)
	}

	// --id 前缀下钻
	detailOut, err := runAiusageCmd(t, "agy", "--data-dir", dir, "--id", "aaa")
	if err != nil {
		t.Fatalf("aiusage --id aaa failed: %v", err)
	}
	if !strings.Contains(detailOut, "会话详情 (agy): aaa-1111") || !strings.Contains(detailOut, "逐轮步进明细:") {
		t.Fatalf("unexpected detail output:\n%s", detailOut)
	}
	if !strings.Contains(detailOut, "MCP: agy-fast_fast(1), chrome-mine(1) | Skill: agy-customizations(1)") {
		t.Fatalf("expected MCP and Skill summary in detail output, got:\n%s", detailOut)
	}
	if !strings.Contains(detailOut, "agy-fast_fast:batch_search(1)") || !strings.Contains(detailOut, "read_file(1)") || !strings.Contains(detailOut, "chrome-mine:list_pages(1)") {
		t.Fatalf("expected per-step tool labels in detail output, got:\n%s", detailOut)
	}
	stepsSection := detailOut[strings.Index(detailOut, "逐轮步进明细:"):]
	claudeIdx := strings.Index(stepsSection, "claude-opus-5-5-medium")
	geminiIdx := strings.Index(stepsSection, "gemini-4-neon-medium")
	if claudeIdx < 0 || geminiIdx < 0 || claudeIdx >= geminiIdx {
		t.Fatalf("expected reverse chronological step order (claude before gemini), got:\n%s", stepsSection)
	}

	// 不存在的 ID
	if _, err := runAiusageCmd(t, "agy", "--data-dir", dir, "--id", "nonexistent"); err == nil {
		t.Fatal("expected error for nonexistent session id")
	}

	// 前缀冲突
	writeTranscript(t, dir, "aaa-9999", []string{
		`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-12-01T10:00:00Z","model":"gemini","input_tokens":10,"cache_read_tokens":0,"output_tokens":5}`,
	})
	_, err = runAiusageCmd(t, "agy", "--data-dir", dir, "--id", "aaa")
	if err == nil || !strings.Contains(err.Error(), "匹配到多个会话") {
		t.Fatalf("expected ambiguous prefix error, got: %v", err)
	}
}

func TestAiusageWebMode(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir, _ := buildAiusageFixture(t, false)

	// 查找可用端口避免冲突
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var out bytes.Buffer
	cmd := commands.NewAiusage()
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	cmd.SetArgs([]string{"agy", "--data-dir", dir, "--web", "--port", fmt.Sprintf("%d", port), "--no-open"})

	errCh := make(chan error, 1)
	go func() {
		errCh <- cmd.ExecuteContext(ctx)
	}()

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	client := &http.Client{Timeout: 2 * time.Second}

	var resp *http.Response
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		resp, err = client.Get(baseURL + "/api/overview")
		if err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err != nil {
		cancel()
		<-errCh
		t.Fatalf("web server did not become ready: %v\nout=%s", err, out.String())
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on /api/overview, got %d: %s", resp.StatusCode, body)
	}
	var rep testReport
	if err := json.Unmarshal(body, &rep); err != nil {
		t.Fatalf("invalid overview json: %v", err)
	}
	if rep.Summary.Metrics.TotalTokens != 8850 {
		t.Fatalf("expected 8850 total tokens from web API, got %d", rep.Summary.Metrics.TotalTokens)
	}

	// 验证首页 HTML 与内嵌脚本无语法异常特征
	htmlResp, err := client.Get(baseURL + "/")
	if err != nil {
		t.Fatal(err)
	}
	htmlBody, _ := io.ReadAll(htmlResp.Body)
	_ = htmlResp.Body.Close()
	htmlStr := string(htmlBody)
	if htmlResp.StatusCode != http.StatusOK || !strings.Contains(htmlStr, "AI 用量与缓存命中率仪表盘") || !strings.Contains(htmlStr, `class="close-btn"`) || !strings.Contains(htmlStr, `.drawer > * { flex-shrink: 0; }`) || !strings.Contains(htmlStr, `[...(s.steps || [])].reverse()`) || !strings.Contains(htmlStr, `id="drawerUsageCard"`) || !strings.Contains(htmlStr, `.tag-mcp`) || !strings.Contains(htmlStr, `.tag-skill`) || !strings.Contains(htmlStr, `.tag-tool`) || !strings.Contains(htmlStr, `renderStepTools`) {
		t.Fatalf("unexpected / html response: status=%d", htmlResp.StatusCode)
	}

	// 验证按 MCP 关键词搜索
	searchResp, err := client.Get(baseURL + "/api/overview?q=chrome-mine")
	if err != nil {
		t.Fatal(err)
	}
	searchBody, _ := io.ReadAll(searchResp.Body)
	_ = searchResp.Body.Close()
	var searchRep testReport
	if err := json.Unmarshal(searchBody, &searchRep); err != nil {
		t.Fatalf("invalid search overview json: %v", err)
	}
	if len(searchRep.Sessions) != 1 || searchRep.Sessions[0].ID != "aaa-1111" {
		t.Fatalf("expected aaa-1111 when searching chrome-mine, got: %+v", searchRep.Sessions)
	}

	// 验证单会话接口
	sessResp, err := client.Get(baseURL + "/api/session/aaa")
	if err != nil {
		t.Fatal(err)
	}
	sessBody, _ := io.ReadAll(sessResp.Body)
	_ = sessResp.Body.Close()
	if sessResp.StatusCode != http.StatusOK || !strings.Contains(string(sessBody), `"id":"aaa-1111"`) || !strings.Contains(string(sessBody), `"chrome-mine"`) || !strings.Contains(string(sessBody), `"agy-customizations"`) || !strings.Contains(string(sessBody), `"tools"`) || !strings.Contains(string(sessBody), `"agy-fast_fast:batch_search"`) || !strings.Contains(string(sessBody), `"chrome-mine:list_pages"`) {
		t.Fatalf("unexpected /api/session/aaa response: status=%d body=%s", sessResp.StatusCode, sessBody)
	}

	cancel()
	select {
	case runErr := <-errCh:
		if runErr != nil {
			t.Fatalf("web server returned error on shutdown: %v", runErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("web server did not shut down in time")
	}

	if !regexp.MustCompile(`http://127\.0\.0\.1:\d+`).MatchString(out.String()) {
		t.Fatalf("expected startup URL in output, got:\n%s", out.String())
	}
}

func TestAiusageDaemonFlagValidation(t *testing.T) {
	cases := [][]string{
		{"agy", "--daemon", "--status"},
		{"agy", "--daemon", "--stop"},
		{"agy", "--status", "--stop"},
		{"agy", "--status", "--web"},
		{"agy", "--stop", "--web"},
		{"agy", "--status", "--json"},
		{"agy", "--stop", "--id", "aaa"},
		{"agy", "--daemon", "--json"},
		{"agy", "--daemon", "--id", "aaa"},
	}
	for _, args := range cases {
		var out bytes.Buffer
		cmd := commands.NewAiusage()
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SilenceUsage = true
		cmd.SilenceErrors = true
		cmd.SetArgs(args)
		if err := cmd.Execute(); err == nil {
			t.Fatalf("expected validation error for args %v, got nil", args)
		}
	}
}

func TestAiusageDaemonStatusIdempotentAndStop(t *testing.T) {
	binPath := buildTestGbin(t)
	home := t.TempDir()
	dataDir, _ := buildAiusageFixture(t, false)

	t.Cleanup(func() {
		_, _ = runGbinCmd(t, binPath, home, "aiusage", "agy", "--stop")
	})

	// 未启动时 --status / --stop 应正常提示未在运行
	statusBefore, err := runGbinCmd(t, binPath, home, "aiusage", "agy", "--status")
	if err != nil || !strings.Contains(statusBefore, "未在运行") {
		t.Fatalf("unexpected status before start: err=%v out=%s", err, statusBefore)
	}
	stopBefore, err := runGbinCmd(t, binPath, home, "aiusage", "agy", "--stop")
	if err != nil || !strings.Contains(stopBefore, "未在运行") {
		t.Fatalf("unexpected stop before start: err=%v out=%s", err, stopBefore)
	}

	// 启动后台仪表盘（--daemon 自动隐含 --web）
	startOut, err := runGbinCmd(t, binPath, home,
		"aiusage", "agy", "--daemon", "--no-open",
		"--host", "127.0.0.1", "--port", "0", "--data-dir", dataDir,
	)
	if err != nil {
		t.Fatalf("daemon start failed: %v\n%s", err, startOut)
	}
	pidMatch := pidPattern.FindStringSubmatch(startOut)
	portMatch := portPattern.FindStringSubmatch(startOut)
	if pidMatch == nil || portMatch == nil {
		t.Fatalf("unexpected daemon start output:\n%s", startOut)
	}
	pid := pidMatch[1]
	baseURL := "http://127.0.0.1:" + portMatch[1]
	if !strings.Contains(startOut, filepath.Join(home, ".gbin", "state", "daemons", "aiusage", "aiusage-agy.log")) {
		t.Fatalf("expected log path in output:\n%s", startOut)
	}

	// 验证后台 Web API 可访问
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(baseURL + "/api/overview")
	if err != nil {
		t.Fatalf("GET /api/overview failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 from daemon /api/overview, got %d", resp.StatusCode)
	}

	// 验证 --status
	statusOut, err := runGbinCmd(t, binPath, home, "aiusage", "agy", "--status")
	if err != nil {
		t.Fatalf("status failed: %v\n%s", err, statusOut)
	}
	for _, want := range []string{"运行中", "后台", "PID: " + pid, baseURL, dataDir} {
		if !strings.Contains(statusOut, want) {
			t.Fatalf("expected status output to contain %q, got:\n%s", want, statusOut)
		}
	}

	// 再次执行 --daemon：幂等复用同一实例，显式不同端口时给出提示
	reuseOut, err := runGbinCmd(t, binPath, home, "aiusage", "agy", "--daemon", "--no-open", "--port", "9999")
	if err != nil {
		t.Fatalf("idempotent daemon failed: %v\n%s", err, reuseOut)
	}
	for _, want := range []string{"已在运行", "PID: " + pid, baseURL, "--port=9999", "--stop"} {
		if !strings.Contains(reuseOut, want) {
			t.Fatalf("expected reuse output to contain %q, got:\n%s", want, reuseOut)
		}
	}

	// 优雅停止
	stopOut, err := runGbinCmd(t, binPath, home, "aiusage", "agy", "--stop")
	if err != nil {
		t.Fatalf("stop failed: %v\n%s", err, stopOut)
	}
	if !strings.Contains(stopOut, "已停止") || !strings.Contains(stopOut, pid) {
		t.Fatalf("unexpected stop output:\n%s", stopOut)
	}

	if _, err := client.Get(baseURL + "/api/overview"); err == nil {
		t.Fatalf("expected stopped daemon to refuse connections")
	}

	statusAfter, err := runGbinCmd(t, binPath, home, "aiusage", "agy", "--status")
	if err != nil || !strings.Contains(statusAfter, "未在运行") {
		t.Fatalf("expected not running after stop, err=%v out:\n%s", err, statusAfter)
	}
}

func writeCodexRollout(t *testing.T, path string, lines []string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	content := strings.Join(lines, "\n") + "\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func buildCodexFixture(t *testing.T, withMeta bool) (string, string, time.Time) {
	t.Helper()
	dir := t.TempDir()
	now := time.Now().UTC().Truncate(time.Second)
	t1 := now.Add(-2 * time.Hour).Format(time.RFC3339)
	t2 := now.Add(-1 * time.Hour).Format(time.RFC3339)
	tSub := now.Add(-30 * time.Minute).Format(time.RFC3339)

	hugeWorldBlob := strings.Repeat("w", 1200*1024)
	mainPath := filepath.Join(dir, "sessions", "2026", "12", "18", "rollout-2026-12-18T10-00-00-main-1111.jsonl")
	writeCodexRollout(t, mainPath, []string{
		fmt.Sprintf(`{"timestamp":%q,"type":"session_meta","payload":{"id":"main-1111","cwd":"/Users/dev/codex-app","source":"vscode","model":"gpt-6.1-sol"}}`, t1),
		fmt.Sprintf(`{"timestamp":%q,"type":"turn_context","payload":{"cwd":"/Users/dev/codex-app","model":"gpt-6.1-sol"}}`, t1),
		fmt.Sprintf(`{"timestamp":%q,"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"# AGENTS.md instructions\n<INSTRUCTIONS>ignore me</INSTRUCTIONS>"}]}}`, t1),
		fmt.Sprintf(`{"timestamp":%q,"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"实现 codex token 统计"}]}}`, t1),
		fmt.Sprintf(`{"timestamp":%q,"type":"world_state","payload":{"blob":%q}}`, t1, hugeWorldBlob),
		`{corrupt json line should be ignored`,
		fmt.Sprintf(`{"timestamp":%q,"type":"response_item","payload":{"type":"custom_tool_call","name":"exec","input":"read /Users/dev/.agents/skills/my-skill/SKILL.md"}}`, t1),
		fmt.Sprintf(`{"timestamp":%q,"type":"response_item","payload":{"type":"function_call","name":"mcp__context7__query-docs","arguments":"{}"}}`, t1),
		fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":1000,"cached_input_tokens":700,"output_tokens":100,"total_tokens":1100},"last_token_usage":{"input_tokens":1000,"cached_input_tokens":700,"output_tokens":100,"total_tokens":1100}}}}`, t1),
		fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":1000,"cached_input_tokens":700,"output_tokens":100,"total_tokens":1100},"last_token_usage":{"input_tokens":1000,"cached_input_tokens":700,"output_tokens":100,"total_tokens":1100}}}}`, t1),
		fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"token_count","info":null}}`, t1),
		fmt.Sprintf(`{"timestamp":%q,"type":"response_item","payload":{"type":"mcp_tool_call","server":"github","tool":"get_issue"}}`, t2),
		fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":1500,"cached_input_tokens":1100,"output_tokens":150,"total_tokens":1650},"last_token_usage":{"input_tokens":500,"cached_input_tokens":400,"output_tokens":50,"total_tokens":550}}}}`, t2),
	})

	subPath := filepath.Join(dir, "sessions", "2026", "12", "18", "rollout-2026-12-18T10-05-00-sub-2222.jsonl")
	writeCodexRollout(t, subPath, []string{
		fmt.Sprintf(`{"timestamp":%q,"type":"session_meta","payload":{"id":"sub-2222","cwd":"/Users/dev/codex-app","source":{"subagent":{"thread_spawn":{"parent_thread_id":"main-1111"}}}}}`, tSub),
		fmt.Sprintf(`{"timestamp":%q,"type":"turn_context","payload":{"cwd":"/Users/dev/codex-app","model":"gpt-6.1-mini"}}`, tSub),
		fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":300,"cached_input_tokens":200,"output_tokens":40,"total_tokens":340},"last_token_usage":{"input_tokens":300,"cached_input_tokens":200,"output_tokens":40,"total_tokens":340}}}}`, tSub),
	})

	// 压缩会话 .jsonl.zst 与归档会话 archived_sessions/ 必须被跳过
	zstPath := filepath.Join(dir, "sessions", "2026", "12", "10", "rollout-2026-12-10T01-00-00-old-3333.jsonl.zst")
	if err := os.MkdirAll(filepath.Dir(zstPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(zstPath, []byte{0x28, 0xb5, 0x2f, 0xfd, 0x00}, 0o600); err != nil {
		t.Fatal(err)
	}
	archPath := filepath.Join(dir, "archived_sessions", "rollout-2026-12-01T01-00-00-arch-4444.jsonl")
	writeCodexRollout(t, archPath, []string{
		fmt.Sprintf(`{"timestamp":%q,"type":"session_meta","payload":{"id":"arch-4444","cwd":"/Users/dev/archived"}}`, t1),
		fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":99999,"cached_input_tokens":0,"output_tokens":1,"total_tokens":100000},"last_token_usage":{"input_tokens":99999,"cached_input_tokens":0,"output_tokens":1,"total_tokens":100000}}}}`, t1),
	})

	if withMeta {
		idxLine := fmt.Sprintf(`{"id":"main-1111","thread_name":"Codex 统计主会话","updated_at":%q}`, t2) + "\n"
		if err := os.WriteFile(filepath.Join(dir, "session_index.jsonl"), []byte(idxLine), 0o600); err != nil {
			t.Fatal(err)
		}
		if sqlitePath, err := exec.LookPath("sqlite3"); err == nil && sqlitePath != "" {
			dbPath := filepath.Join(dir, "state_5.sqlite")
			sqlStmt := fmt.Sprintf(`
CREATE TABLE threads (
  id TEXT PRIMARY KEY,
  title TEXT NOT NULL DEFAULT "",
  cwd TEXT NOT NULL DEFAULT "",
  updated_at INTEGER NOT NULL DEFAULT 0,
  first_user_message TEXT NOT NULL DEFAULT "",
  model TEXT NOT NULL DEFAULT ""
);
CREATE TABLE thread_spawn_edges (
  parent_thread_id TEXT NOT NULL,
  child_thread_id TEXT NOT NULL PRIMARY KEY
);
INSERT INTO threads VALUES ('main-1111', 'Codex 统计主会话', '/Users/dev/codex-app', %d, '实现 codex token 统计', 'gpt-6.1-sol');
INSERT INTO thread_spawn_edges VALUES ('main-1111', 'sub-2222');
`, now.Unix())
			cmd := exec.Command(sqlitePath, dbPath)
			cmd.Stdin = strings.NewReader(sqlStmt)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("init codex sqlite fixture failed: %v\n%s", err, out)
			}
		}
	}

	return dir, mainPath, now
}

func TestAiusageCodexAggregationAndFiltering(t *testing.T) {
	dir, mainPath, now := buildCodexFixture(t, true)

	// 默认归并子代理模式
	out, err := runAiusageCmd(t, "codex", "--data-dir", dir, "--json")
	if err != nil {
		t.Fatalf("aiusage codex json failed: %v", err)
	}
	var rep testReport
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("unmarshal codex report: %v\n%s", err, out)
	}
	if rep.Provider != "codex" {
		t.Fatalf("expected provider codex, got %q", rep.Provider)
	}
	if rep.Summary.SessionCount != 1 || rep.Summary.SubagentCount != 1 {
		t.Fatalf("expected 1 rolled-up session and 1 subagent, got %d/%d", rep.Summary.SessionCount, rep.Summary.SubagentCount)
	}
	if rep.Summary.Metrics.Steps != 3 {
		t.Fatalf("expected 3 deduplicated steps, got %d", rep.Summary.Metrics.Steps)
	}
	if rep.Summary.Metrics.UncachedInput != 500 || rep.Summary.Metrics.CacheRead != 1300 || rep.Summary.Metrics.TotalInput != 1800 || rep.Summary.Metrics.Output != 190 || rep.Summary.Metrics.TotalTokens != 1990 {
		t.Fatalf("unexpected codex summary metrics: %+v", rep.Summary.Metrics)
	}
	first := rep.Sessions[0]
	if first.ID != "main-1111" || first.Title != "Codex 统计主会话" || len(first.Projects) != 1 || first.Projects[0] != "codex-app" {
		t.Fatalf("unexpected codex session metadata: %+v", first)
	}
	if len(first.MCPs) != 2 || len(first.Skills) != 1 || first.Skills[0].Name != "my-skill" {
		t.Fatalf("unexpected codex MCPs/Skills: mcps=%+v skills=%+v", first.MCPs, first.Skills)
	}

	// --flat 平铺模式
	flatOut, err := runAiusageCmd(t, "codex", "--data-dir", dir, "--flat", "--json")
	if err != nil {
		t.Fatalf("aiusage codex --flat failed: %v", err)
	}
	var flatRep testReport
	if err := json.Unmarshal([]byte(flatOut), &flatRep); err != nil {
		t.Fatal(err)
	}
	if flatRep.Summary.SessionCount != 2 || flatRep.Summary.SubagentCount != 0 {
		t.Fatalf("expected 2 flat sessions, got %d/%d", flatRep.Summary.SessionCount, flatRep.Summary.SubagentCount)
	}

	// --id 下钻
	detailOut, err := runAiusageCmd(t, "codex", "--data-dir", dir, "--id", "main")
	if err != nil {
		t.Fatalf("aiusage codex --id main failed: %v", err)
	}
	for _, want := range []string{"会话详情 (codex): main-1111", "context7:query-docs(1)", "github:get_issue(1)", "exec(1)", "Skill: my-skill(1)"} {
		if !strings.Contains(detailOut, want) {
			t.Fatalf("expected %q in codex detail output:\n%s", want, detailOut)
		}
	}

	// 验证文件变化时内存缓存自动失效并刷新
	f, err := os.OpenFile(mainPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	extraTS := now.Add(-10 * time.Minute).Format(time.RFC3339)
	extraLine := fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":1700,"cached_input_tokens":1200,"output_tokens":160,"total_tokens":1860},"last_token_usage":{"input_tokens":200,"cached_input_tokens":100,"output_tokens":10,"total_tokens":210}}}}`+"\n", extraTS)
	if _, err := f.WriteString(extraLine); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()

	updatedOut, err := runAiusageCmd(t, "codex", "--data-dir", dir, "--json")
	if err != nil {
		t.Fatalf("aiusage codex after append failed: %v", err)
	}
	var updatedRep testReport
	if err := json.Unmarshal([]byte(updatedOut), &updatedRep); err != nil {
		t.Fatal(err)
	}
	if updatedRep.Summary.Metrics.Steps != 4 || updatedRep.Summary.Metrics.TotalTokens != 2200 {
		t.Fatalf("expected updated cache metrics (4 steps, 2200 tokens), got: %+v", updatedRep.Summary.Metrics)
	}

	// 无 DB 与 session_index 时：自动跳过 # AGENTS.md 取真实用户首条消息作为标题
	noMetaDir, _, _ := buildCodexFixture(t, false)
	noMetaOut, err := runAiusageCmd(t, "codex", "--data-dir", noMetaDir)
	if err != nil {
		t.Fatalf("aiusage codex without meta failed: %v", err)
	}
	if !strings.Contains(noMetaOut, "实现 codex token 统计") || strings.Contains(noMetaOut, "AGENTS.md") {
		t.Fatalf("expected clean fallback title without AGENTS.md, got:\n%s", noMetaOut)
	}
}

func TestAiusageWebMultiProviderTabs(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	codexDir, _, _ := buildCodexFixture(t, true)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var out bytes.Buffer
	cmd := commands.NewAiusage()
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	cmd.SetArgs([]string{"codex", "--data-dir", codexDir, "--web", "--port", fmt.Sprintf("%d", port), "--no-open"})

	errCh := make(chan error, 1)
	go func() {
		errCh <- cmd.ExecuteContext(ctx)
	}()

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	client := &http.Client{Timeout: 2 * time.Second}

	var resp *http.Response
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		resp, err = client.Get(baseURL + "/api/providers")
		if err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err != nil {
		cancel()
		<-errCh
		t.Fatalf("web server did not become ready: %v\nout=%s", err, out.String())
	}
	provBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on /api/providers, got %d: %s", resp.StatusCode, provBody)
	}
	var provResp struct {
		DefaultProvider string `json:"default_provider"`
		Providers       []struct {
			Name      string `json:"name"`
			Available bool   `json:"available"`
		} `json:"providers"`
	}
	if err := json.Unmarshal(provBody, &provResp); err != nil {
		t.Fatalf("invalid /api/providers json: %v", err)
	}
	if provResp.DefaultProvider != "codex" || len(provResp.Providers) < 2 {
		t.Fatalf("unexpected /api/providers response: %+v", provResp)
	}

	// 验证 HTML 包含顶部 Tab 结构
	htmlResp, err := client.Get(baseURL + "/")
	if err != nil {
		t.Fatal(err)
	}
	htmlBody, _ := io.ReadAll(htmlResp.Body)
	_ = htmlResp.Body.Close()
	htmlStr := string(htmlBody)
	for _, want := range []string{`id="providerTabs"`, `.provider-tab`, `switchProvider`, `initProviders`} {
		if !strings.Contains(htmlStr, want) {
			t.Fatalf("expected %q in html response", want)
		}
	}

	// 验证默认 /api/overview 与显式 ?provider=codex
	for _, path := range []string{"/api/overview", "/api/overview?provider=codex"} {
		r, err := client.Get(baseURL + path)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(r.Body)
		_ = r.Body.Close()
		var rep testReport
		if err := json.Unmarshal(b, &rep); err != nil {
			t.Fatalf("unmarshal %s: %v", path, err)
		}
		if rep.Provider != "codex" || rep.Summary.Metrics.TotalTokens != 1990 {
			t.Fatalf("unexpected overview from %s: %+v", path, rep)
		}
	}

	// 未知 provider 返回 400
	badResp, err := client.Get(baseURL + "/api/overview?provider=unknown")
	if err != nil {
		t.Fatal(err)
	}
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for unknown provider, got %d", badResp.StatusCode)
	}

	// 单会话下钻支持 provider 参数
	sessResp, err := client.Get(baseURL + "/api/session/main?provider=codex")
	if err != nil {
		t.Fatal(err)
	}
	sessBody, _ := io.ReadAll(sessResp.Body)
	_ = sessResp.Body.Close()
	if sessResp.StatusCode != http.StatusOK || !strings.Contains(string(sessBody), `"id":"main-1111"`) {
		t.Fatalf("unexpected /api/session/main?provider=codex: status=%d body=%s", sessResp.StatusCode, sessBody)
	}

	cancel()
	select {
	case runErr := <-errCh:
		if runErr != nil {
			t.Fatalf("web server returned error on shutdown: %v", runErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("web server did not shut down in time")
	}
}
