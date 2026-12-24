package commands

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/smtp"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"text/template"
	"time"

	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"

	"github.com/zengzhifei/gbin/internal/config"
	"github.com/zengzhifei/gbin/internal/registry"
)

func init() {
	registry.Register(registry.Spec{
		New:       NewPigeon,
		ConfigDoc: pigeonConfigDoc,
	})
}

const pigeonConfigDoc = `# pigeon：多渠道消息通知配置（支持企业微信、邮件 SMTP、钉钉、飞书与通用 Webhook）
# - 敏感字段支持通过 ${ENV_VAR} 引用环境变量（不会展开裸 $VAR，避免误伤密码中的 $）。
pigeon:
  # 默认发送目标：可写单个渠道名、逗号分隔字符串，或字符串列表
  default: work_wx
  # 默认单次发送超时时间
  timeout: 10s

  channels:
    # 1. 企业微信群机器人
    work_wx:
      type: wecom
      webhook: https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=${WECOM_KEY}
      # 可选：text 模式下默认 @ 的成员（如 ["@all"]）或手机号列表
      mentioned_list: []
      mentioned_mobile_list: []

    # 2. 邮件（SMTP，支持 465 隐式 TLS 与 587 STARTTLS）
    me_mail:
      type: email
      host: smtp.qq.com
      port: 465
      user: you@qq.com
      pass: ${SMTP_PASS}
      from: you@qq.com       # 可选，默认与 user 一致
      to: [you@qq.com]       # 收件人，支持单个字符串或列表
      tls: auto              # 可选：auto（默认）/ ssl / starttls / none

    # 3. 钉钉群机器人
    ops_dd:
      type: dingtalk
      webhook: https://oapi.dingtalk.com/robot/send?access_token=${DINGTALK_TOKEN}
      secret: ${DINGTALK_SECRET} # 可选，开启加签时填写

    # 4. 飞书群机器人
    ops_fs:
      type: feishu
      webhook: https://open.feishu.cn/open-apis/bot/v2/hook/${FEISHU_KEY}
      secret: ${FEISHU_SECRET}   # 可选，开启签名校验时填写

    # 5. 通用 Webhook（可适配 Bark、ntfy、Slack、Server酱 等）
    custom_hook:
      type: webhook
      url: https://api.day.app/${BARK_KEY}/
      method: POST
      headers:
        Content-Type: application/json
      # 支持 Go 模板变量 {{.Title}}、{{.Body}}、{{.Format}} 及 {{json ...}} 转义函数
      body: '{"title": {{json .Title}}, "body": {{json .Body}}}'`

const (
	pigeonDefaultTimeout = 10 * time.Second
	pigeonMaxBodyBytes   = 1 << 20 // 1 MiB
)

var pigeonEnvPattern = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

type pigeonStringList []string

func (l *pigeonStringList) UnmarshalYAML(value *yaml.Node) error {
	for value.Kind == yaml.AliasNode && value.Alias != nil {
		value = value.Alias
	}
	switch value.Kind {
	case yaml.ScalarNode:
		if value.Tag == "!!null" || strings.TrimSpace(value.Value) == "" {
			*l = nil
			return nil
		}
		var items []string
		for _, part := range strings.Split(value.Value, ",") {
			if trimmed := strings.TrimSpace(part); trimmed != "" {
				items = append(items, trimmed)
			}
		}
		*l = items
		return nil
	case yaml.SequenceNode:
		items := make([]string, 0, len(value.Content))
		for _, item := range value.Content {
			for item.Kind == yaml.AliasNode && item.Alias != nil {
				item = item.Alias
			}
			if item.Kind != yaml.ScalarNode {
				return fmt.Errorf("期望字符串列表元素")
			}
			if trimmed := strings.TrimSpace(item.Value); trimmed != "" {
				items = append(items, trimmed)
			}
		}
		*l = items
		return nil
	default:
		return fmt.Errorf("期望字符串或字符串列表")
	}
}

type pigeonConfig struct {
	Default  pigeonStringList               `yaml:"default"`
	Timeout  string                         `yaml:"timeout"`
	Channels map[string]pigeonChannelConfig `yaml:"channels"`
}

type pigeonChannelConfig struct {
	Type string `yaml:"type"`

	// wecom / dingtalk / feishu
	Webhook             string           `yaml:"webhook"`
	Secret              string           `yaml:"secret"`
	MentionedList       pigeonStringList `yaml:"mentioned_list"`
	MentionedMobileList pigeonStringList `yaml:"mentioned_mobile_list"`

	// email
	Host string           `yaml:"host"`
	Port int              `yaml:"port"`
	User string           `yaml:"user"`
	Pass string           `yaml:"pass"`
	From string           `yaml:"from"`
	To   pigeonStringList `yaml:"to"`
	TLS  string           `yaml:"tls"`

	// webhook
	URL     string            `yaml:"url"`
	Method  string            `yaml:"method"`
	Headers map[string]string `yaml:"headers"`
	Body    string            `yaml:"body"`
}

type pigeonMessage struct {
	Title       string
	Body        string
	Format      string // text / markdown / html
	ToOverride  []string
	Timeout     time.Duration
	DryRun      bool
	HTTPClient  *http.Client
	NowFunc     func() time.Time
	DialTimeout time.Duration
}

// NewPigeon 创建多渠道消息通知命令。
func NewPigeon() *cobra.Command {
	var (
		channels   []string
		title      string
		markdown   bool
		format     string
		filePath   string
		toOverride []string
		timeoutStr string
		dryRun     bool
	)

	c := &cobra.Command{
		Use:   "pigeon [消息正文...]",
		Short: "通过命令行向企业微信、邮件、钉钉、飞书或 Webhook 发送通知",
		Long: "从 ~/.gbin_config.yml 的 pigeon 配置节读取渠道信息并发送消息通知。\n" +
			"支持命令行参数、--file 文件与标准输入管道三种消息来源，支持一次向多个渠道发送。",
		Example: "  gbin pigeon \"构建完成\"\n" +
			"  gbin pigeon -c work_wx,me_mail -t \"告警\" \"磁盘使用率超过 90%\"\n" +
			"  tail -n 20 app.log | gbin pigeon -t \"错误日志\"\n" +
			"  gbin pigeon --md -t \"构建报告\" -f ./report.md\n" +
			"  gbin pigeon --dry-run -c me_mail \"测试消息\"\n" +
			"  gbin pigeon list",
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := loadPigeonConfig()
			if err != nil {
				return err
			}

			msgFormat, err := resolvePigeonFormat(format, markdown)
			if err != nil {
				return err
			}

			body, err := readPigeonBody(cmd, args, filePath)
			if err != nil {
				return err
			}
			if strings.TrimSpace(title) == "" && strings.TrimSpace(body) == "" {
				return errors.New("消息内容不能为空，请通过参数、--file 或标准输入提供内容")
			}

			targetNames, err := resolvePigeonTargets(cfg, channels)
			if err != nil {
				return err
			}

			timeout, err := resolvePigeonTimeout(cfg.Timeout, timeoutStr)
			if err != nil {
				return err
			}

			msg := pigeonMessage{
				Title:      title,
				Body:       body,
				Format:     msgFormat,
				ToOverride: splitCommaValues(toOverride),
				Timeout:    timeout,
				DryRun:     dryRun,
				NowFunc:    time.Now,
			}

			return runPigeonSend(cmd.Context(), cmd.OutOrStdout(), cmd.ErrOrStderr(), cfg, targetNames, msg)
		},
	}

	c.Flags().StringSliceVarP(&channels, "channel", "c", nil, "指定发送渠道（可重复或逗号分隔，默认使用配置中的 default）")
	c.Flags().StringVarP(&title, "title", "t", "", "消息标题（邮件对应主题 Subject）")
	c.Flags().BoolVarP(&markdown, "md", "m", false, "以 Markdown 格式发送（等价于 --format markdown）")
	c.Flags().StringVar(&format, "format", "", "消息格式：text（默认）、markdown、html")
	c.Flags().StringVarP(&filePath, "file", "f", "", "从文件读取消息正文（传 - 表示从标准输入读取）")
	c.Flags().StringSliceVar(&toOverride, "to", nil, "临时覆盖邮件收件人（仅对 email 渠道生效）")
	c.Flags().StringVar(&timeoutStr, "timeout", "", "单次发送超时时间（如 10s，覆盖配置默认值）")
	c.Flags().BoolVar(&dryRun, "dry-run", false, "仅预览发送目标与内容，不实际发出请求")

	_ = c.RegisterFlagCompletionFunc("channel", func(_ *cobra.Command, _ []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		cfg, err := loadPigeonConfig()
		if err != nil || len(cfg.Channels) == 0 {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		var names []string
		for name := range cfg.Channels {
			if strings.HasPrefix(name, toComplete) {
				names = append(names, name)
			}
		}
		sort.Strings(names)
		return names, cobra.ShellCompDirectiveNoFileComp
	})

	c.AddCommand(newPigeonListCmd())
	return c
}

func newPigeonListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "列出所有已配置的通知渠道（敏感信息默认脱敏）",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := loadPigeonConfig()
			if err != nil {
				return err
			}
			if len(cfg.Channels) == 0 {
				_, err := fmt.Fprintln(cmd.OutOrStdout(), "未配置任何 pigeon 通知渠道，可使用 `gbin config example pigeon` 查看配置示例")
				return err
			}

			defaultSet := make(map[string]bool, len(cfg.Default))
			for _, name := range cfg.Default {
				defaultSet[name] = true
			}

			names := make([]string, 0, len(cfg.Channels))
			for name := range cfg.Channels {
				names = append(names, name)
			}
			sort.Strings(names)

			for _, name := range names {
				ch := cfg.Channels[name]
				marker := ""
				if defaultSet[name] {
					marker = " (默认)"
				}
				kind := strings.ToLower(strings.TrimSpace(ch.Type))
				if kind == "" {
					kind = "unknown"
				}
				summary := summarizePigeonChannel(ch)
				if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%s%s\t%s\t%s\n", name, marker, kind, summary); err != nil {
					return err
				}
			}
			return nil
		},
	}
}

func loadPigeonConfig() (pigeonConfig, error) {
	var cfg pigeonConfig
	if err := config.LoadSection("pigeon", &cfg); err != nil {
		return pigeonConfig{}, err
	}
	return cfg, nil
}

func resolvePigeonFormat(format string, markdown bool) (string, error) {
	f := strings.ToLower(strings.TrimSpace(format))
	if markdown {
		if f != "" && f != "markdown" && f != "md" {
			return "", fmt.Errorf("--md 与 --format %s 不能同时使用", f)
		}
		return "markdown", nil
	}
	switch f {
	case "", "text":
		return "text", nil
	case "markdown", "md":
		return "markdown", nil
	case "html":
		return "html", nil
	default:
		return "", fmt.Errorf("不支持的消息格式 %q（可选：text、markdown、html）", format)
	}
}

func resolvePigeonTimeout(cfgTimeout, flagTimeout string) (time.Duration, error) {
	raw := strings.TrimSpace(flagTimeout)
	if raw == "" {
		raw = strings.TrimSpace(cfgTimeout)
	}
	if raw == "" {
		return pigeonDefaultTimeout, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("无效的超时时间 %q（示例：10s、500ms）", raw)
	}
	return d, nil
}

func splitCommaValues(items []string) []string {
	var out []string
	for _, item := range items {
		for _, part := range strings.Split(item, ",") {
			if trimmed := strings.TrimSpace(part); trimmed != "" {
				out = append(out, trimmed)
			}
		}
	}
	return out
}

func resolvePigeonTargets(cfg pigeonConfig, flagChannels []string) ([]string, error) {
	if len(cfg.Channels) == 0 {
		return nil, errors.New("未配置任何 pigeon 渠道，请先通过 `gbin config edit pigeon` 添加配置")
	}
	raw := splitCommaValues(flagChannels)
	if len(raw) == 0 {
		raw = append(raw, cfg.Default...)
	}
	if len(raw) == 0 {
		return nil, errors.New("未指定发送渠道且未配置 default，请使用 -c <渠道名> 或在配置中设置 default")
	}
	seen := make(map[string]bool, len(raw))
	targets := make([]string, 0, len(raw))
	for _, name := range raw {
		if seen[name] {
			continue
		}
		if _, ok := cfg.Channels[name]; !ok {
			return nil, fmt.Errorf("渠道 %q 未配置", name)
		}
		seen[name] = true
		targets = append(targets, name)
	}
	return targets, nil
}

func readPigeonBody(cmd *cobra.Command, args []string, filePath string) (string, error) {
	if filePath != "" {
		if len(args) > 0 {
			return "", errors.New("不能同时通过命令行参数和 --file 提供消息正文")
		}
		var data []byte
		var err error
		if filePath == "-" {
			data, err = readLimited(cmd.InOrStdin(), pigeonMaxBodyBytes)
		} else {
			f, openErr := os.Open(filePath)
			if openErr != nil {
				return "", fmt.Errorf("读取消息文件失败: %w", openErr)
			}
			defer f.Close()
			data, err = readLimited(f, pigeonMaxBodyBytes)
		}
		if err != nil {
			return "", err
		}
		return strings.TrimRight(string(data), "\r\n"), nil
	}

	if len(args) > 0 {
		return strings.Join(args, " "), nil
	}

	in := cmd.InOrStdin()
	if f, ok := in.(*os.File); ok {
		info, err := f.Stat()
		if err == nil && (info.Mode()&os.ModeCharDevice) != 0 {
			return "", nil
		}
	}
	data, err := readLimited(in, pigeonMaxBodyBytes)
	if err != nil {
		return "", err
	}
	return strings.TrimRight(string(data), "\r\n"), nil
}

func readLimited(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("消息内容超过最大限制（%d 字节）", limit)
	}
	return data, nil
}

func expandPigeonEnv(s string) (string, error) {
	if !strings.Contains(s, "${") {
		return s, nil
	}
	var missing []string
	out := pigeonEnvPattern.ReplaceAllStringFunc(s, func(match string) string {
		name := match[2 : len(match)-1]
		val, ok := os.LookupEnv(name)
		if !ok {
			missing = append(missing, name)
			return match
		}
		return val
	})
	if len(missing) > 0 {
		return "", fmt.Errorf("环境变量未设置: %s", strings.Join(missing, ", "))
	}
	return out, nil
}

func runPigeonSend(ctx context.Context, out, errOut io.Writer, cfg pigeonConfig, targetNames []string, msg pigeonMessage) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if msg.NowFunc == nil {
		msg.NowFunc = time.Now
	}
	if msg.HTTPClient == nil {
		msg.HTTPClient = &http.Client{Timeout: msg.Timeout}
	}

	var failed []string
	for _, name := range targetNames {
		ch := cfg.Channels[name]
		kind := strings.ToLower(strings.TrimSpace(ch.Type))

		if msg.DryRun {
			preview, err := previewPigeonChannel(name, ch, msg)
			if err != nil {
				failed = append(failed, fmt.Sprintf("%s: %v", name, err))
				_, _ = fmt.Fprintf(errOut, "✗ %s (%s): %v\n", name, kind, err)
				continue
			}
			if _, err := fmt.Fprintln(out, preview); err != nil {
				return err
			}
			continue
		}

		sendCtx, cancel := context.WithTimeout(ctx, msg.Timeout)
		err := sendPigeonChannel(sendCtx, ch, msg)
		cancel()
		if err != nil {
			failed = append(failed, fmt.Sprintf("%s: %v", name, err))
			_, _ = fmt.Fprintf(errOut, "✗ %s (%s) 发送失败: %v\n", name, kind, err)
			continue
		}
		if _, err := fmt.Fprintf(out, "✓ 已发送到 %s (%s)\n", name, kind); err != nil {
			return err
		}
	}

	if len(failed) > 0 {
		return fmt.Errorf("部分或全部渠道发送失败（%d/%d）", len(failed), len(targetNames))
	}
	return nil
}

func sendPigeonChannel(ctx context.Context, ch pigeonChannelConfig, msg pigeonMessage) error {
	switch strings.ToLower(strings.TrimSpace(ch.Type)) {
	case "wecom":
		return sendWeCom(ctx, ch, msg)
	case "email":
		return sendEmail(ctx, ch, msg)
	case "dingtalk":
		return sendDingTalk(ctx, ch, msg)
	case "feishu":
		return sendFeishu(ctx, ch, msg)
	case "webhook":
		return sendWebhook(ctx, ch, msg)
	default:
		return fmt.Errorf("不支持的渠道类型 %q（支持：wecom、email、dingtalk、feishu、webhook）", ch.Type)
	}
}

func previewPigeonChannel(name string, ch pigeonChannelConfig, msg pigeonMessage) (string, error) {
	kind := strings.ToLower(strings.TrimSpace(ch.Type))
	switch kind {
	case "wecom":
		if _, err := resolveRequiredURL(ch.Webhook, "webhook"); err != nil {
			return "", err
		}
	case "dingtalk", "feishu":
		if _, err := resolveRequiredURL(ch.Webhook, "webhook"); err != nil {
			return "", err
		}
		if ch.Secret != "" {
			if _, err := expandPigeonEnv(ch.Secret); err != nil {
				return "", fmt.Errorf("secret %w", err)
			}
		}
	case "email":
		if _, err := resolveEmailConfig(ch, msg.ToOverride); err != nil {
			return "", err
		}
	case "webhook":
		if _, err := resolveRequiredURL(ch.URL, "url"); err != nil {
			return "", err
		}
		if _, _, err := renderWebhookPayload(ch, msg); err != nil {
			return "", err
		}
	default:
		return "", fmt.Errorf("不支持的渠道类型 %q", ch.Type)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "[dry-run] 渠道: %s (%s)\n", name, kind)
	fmt.Fprintf(&b, "  目标: %s\n", summarizePigeonChannelWithOverride(ch, msg.ToOverride))
	fmt.Fprintf(&b, "  格式: %s\n", msg.Format)
	if msg.Title != "" {
		fmt.Fprintf(&b, "  标题: %s\n", msg.Title)
	}
	fmt.Fprintf(&b, "  正文: %s", msg.Body)
	return b.String(), nil
}

func resolveRequiredURL(raw, field string) (string, error) {
	expanded, err := expandPigeonEnv(strings.TrimSpace(raw))
	if err != nil {
		return "", fmt.Errorf("%s %w", field, err)
	}
	if expanded == "" {
		return "", fmt.Errorf("缺少必填配置 %s", field)
	}
	u, err := url.Parse(expanded)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("%s 不是有效的 HTTP(S) URL", field)
	}
	return expanded, nil
}

func formatTitledContent(title, body, format string) string {
	if strings.TrimSpace(title) == "" {
		return body
	}
	if strings.TrimSpace(body) == "" {
		return title
	}
	if format == "markdown" {
		return fmt.Sprintf("### %s\n%s", title, body)
	}
	return fmt.Sprintf("【%s】\n%s", title, body)
}

func sendWeCom(ctx context.Context, ch pigeonChannelConfig, msg pigeonMessage) error {
	endpoint, err := resolveRequiredURL(ch.Webhook, "webhook")
	if err != nil {
		return err
	}

	var payload map[string]any
	if msg.Format == "markdown" {
		payload = map[string]any{
			"msgtype": "markdown",
			"markdown": map[string]any{
				"content": formatTitledContent(msg.Title, msg.Body, "markdown"),
			},
		}
	} else {
		textObj := map[string]any{
			"content": formatTitledContent(msg.Title, msg.Body, "text"),
		}
		if len(ch.MentionedList) > 0 {
			textObj["mentioned_list"] = []string(ch.MentionedList)
		}
		if len(ch.MentionedMobileList) > 0 {
			textObj["mentioned_mobile_list"] = []string(ch.MentionedMobileList)
		}
		payload = map[string]any{
			"msgtype": "text",
			"text":    textObj,
		}
	}

	respBody, err := postJSON(ctx, msg.HTTPClient, endpoint, payload, nil)
	if err != nil {
		return err
	}
	var res struct {
		ErrCode int    `json:"errcode"`
		ErrMsg  string `json:"errmsg"`
	}
	if err := json.Unmarshal(respBody, &res); err == nil && res.ErrCode != 0 {
		return fmt.Errorf("企业微信接口返回错误 (errcode=%d): %s", res.ErrCode, res.ErrMsg)
	}
	return nil
}

func sendDingTalk(ctx context.Context, ch pigeonChannelConfig, msg pigeonMessage) error {
	endpoint, err := resolveRequiredURL(ch.Webhook, "webhook")
	if err != nil {
		return err
	}
	if strings.TrimSpace(ch.Secret) != "" {
		secret, err := expandPigeonEnv(strings.TrimSpace(ch.Secret))
		if err != nil {
			return fmt.Errorf("secret %w", err)
		}
		endpoint, err = signDingTalkURL(endpoint, secret, msg.NowFunc())
		if err != nil {
			return err
		}
	}

	var payload map[string]any
	if msg.Format == "markdown" {
		mdTitle := strings.TrimSpace(msg.Title)
		if mdTitle == "" {
			mdTitle = firstLinePreview(msg.Body, 40)
		}
		payload = map[string]any{
			"msgtype": "markdown",
			"markdown": map[string]any{
				"title": mdTitle,
				"text":  formatTitledContent(msg.Title, msg.Body, "markdown"),
			},
		}
	} else {
		payload = map[string]any{
			"msgtype": "text",
			"text": map[string]any{
				"content": formatTitledContent(msg.Title, msg.Body, "text"),
			},
		}
	}

	respBody, err := postJSON(ctx, msg.HTTPClient, endpoint, payload, nil)
	if err != nil {
		return err
	}
	var res struct {
		ErrCode int    `json:"errcode"`
		ErrMsg  string `json:"errmsg"`
	}
	if err := json.Unmarshal(respBody, &res); err == nil && res.ErrCode != 0 {
		return fmt.Errorf("钉钉接口返回错误 (errcode=%d): %s", res.ErrCode, res.ErrMsg)
	}
	return nil
}

func signDingTalkURL(rawURL, secret string, now time.Time) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}
	ts := strconv.FormatInt(now.UnixMilli(), 10)
	stringToSign := ts + "\n" + secret
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(stringToSign))
	sign := base64.StdEncoding.EncodeToString(mac.Sum(nil))

	q := u.Query()
	q.Set("timestamp", ts)
	q.Set("sign", sign)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func sendFeishu(ctx context.Context, ch pigeonChannelConfig, msg pigeonMessage) error {
	endpoint, err := resolveRequiredURL(ch.Webhook, "webhook")
	if err != nil {
		return err
	}

	var payload map[string]any
	if msg.Format == "markdown" {
		card := map[string]any{
			"elements": []map[string]any{
				{
					"tag":     "markdown",
					"content": msg.Body,
				},
			},
		}
		if strings.TrimSpace(msg.Title) != "" {
			card["header"] = map[string]any{
				"title": map[string]any{
					"tag":     "plain_text",
					"content": msg.Title,
				},
			}
		}
		payload = map[string]any{
			"msg_type": "interactive",
			"card":     card,
		}
	} else {
		payload = map[string]any{
			"msg_type": "text",
			"content": map[string]any{
				"text": formatTitledContent(msg.Title, msg.Body, "text"),
			},
		}
	}

	if strings.TrimSpace(ch.Secret) != "" {
		secret, err := expandPigeonEnv(strings.TrimSpace(ch.Secret))
		if err != nil {
			return fmt.Errorf("secret %w", err)
		}
		ts := strconv.FormatInt(msg.NowFunc().Unix(), 10)
		mac := hmac.New(sha256.New, []byte(ts+"\n"+secret))
		payload["timestamp"] = ts
		payload["sign"] = base64.StdEncoding.EncodeToString(mac.Sum(nil))
	}

	respBody, err := postJSON(ctx, msg.HTTPClient, endpoint, payload, nil)
	if err != nil {
		return err
	}
	var res struct {
		Code          int    `json:"code"`
		Msg           string `json:"msg"`
		StatusCode    int    `json:"StatusCode"`
		StatusMessage string `json:"StatusMessage"`
	}
	if err := json.Unmarshal(respBody, &res); err == nil {
		if res.Code != 0 {
			return fmt.Errorf("飞书接口返回错误 (code=%d): %s", res.Code, res.Msg)
		}
		if res.StatusCode != 0 {
			return fmt.Errorf("飞书接口返回错误 (StatusCode=%d): %s", res.StatusCode, res.StatusMessage)
		}
	}
	return nil
}

func renderWebhookPayload(ch pigeonChannelConfig, msg pigeonMessage) ([]byte, string, error) {
	if strings.TrimSpace(ch.Body) == "" {
		data, err := json.Marshal(map[string]string{
			"title":  msg.Title,
			"body":   msg.Body,
			"format": msg.Format,
		})
		if err != nil {
			return nil, "", err
		}
		return data, "application/json", nil
	}

	tmpl, err := template.New("webhook").Funcs(template.FuncMap{
		"json": func(v any) (string, error) {
			b, err := json.Marshal(v)
			if err != nil {
				return "", err
			}
			return string(b), nil
		},
	}).Parse(ch.Body)
	if err != nil {
		return nil, "", fmt.Errorf("body 模板解析失败: %w", err)
	}
	var buf bytes.Buffer
	err = tmpl.Execute(&buf, struct {
		Title  string
		Body   string
		Format string
	}{
		Title:  msg.Title,
		Body:   msg.Body,
		Format: msg.Format,
	})
	if err != nil {
		return nil, "", fmt.Errorf("body 模板渲染失败: %w", err)
	}
	return buf.Bytes(), "", nil
}

func sendWebhook(ctx context.Context, ch pigeonChannelConfig, msg pigeonMessage) error {
	endpoint, err := resolveRequiredURL(ch.URL, "url")
	if err != nil {
		return err
	}
	method := strings.ToUpper(strings.TrimSpace(ch.Method))
	if method == "" {
		method = http.MethodPost
	}

	bodyBytes, defaultCT, err := renderWebhookPayload(ch, msg)
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return err
	}

	hasContentType := false
	for k, v := range ch.Headers {
		expanded, err := expandPigeonEnv(v)
		if err != nil {
			return fmt.Errorf("header %s %w", k, err)
		}
		req.Header.Set(k, expanded)
		if strings.EqualFold(k, "Content-Type") {
			hasContentType = true
		}
	}
	if !hasContentType && defaultCT != "" {
		req.Header.Set("Content-Type", defaultCT)
	}

	resp, err := msg.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	return nil
}

func postJSON(ctx context.Context, client *http.Client, endpoint string, payload any, headers map[string]string) ([]byte, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 8192))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	return respBody, nil
}

type resolvedEmailConfig struct {
	Host string
	Port int
	User string
	Pass string
	From string
	To   []string
	TLS  string
}

func resolveEmailConfig(ch pigeonChannelConfig, toOverride []string) (resolvedEmailConfig, error) {
	host, err := expandPigeonEnv(strings.TrimSpace(ch.Host))
	if err != nil {
		return resolvedEmailConfig{}, fmt.Errorf("host %w", err)
	}
	if host == "" {
		return resolvedEmailConfig{}, errors.New("缺少必填配置 host")
	}

	user, err := expandPigeonEnv(strings.TrimSpace(ch.User))
	if err != nil {
		return resolvedEmailConfig{}, fmt.Errorf("user %w", err)
	}
	pass, err := expandPigeonEnv(ch.Pass)
	if err != nil {
		return resolvedEmailConfig{}, fmt.Errorf("pass %w", err)
	}
	from, err := expandPigeonEnv(strings.TrimSpace(ch.From))
	if err != nil {
		return resolvedEmailConfig{}, fmt.Errorf("from %w", err)
	}
	if from == "" {
		from = user
	}
	if from == "" {
		return resolvedEmailConfig{}, errors.New("缺少发件人配置 from（或 user）")
	}
	if hasHeaderBreak(from) {
		return resolvedEmailConfig{}, errors.New("from 地址包含非法换行符")
	}

	rawTo := []string(ch.To)
	if len(toOverride) > 0 {
		rawTo = toOverride
	}
	var toList []string
	for _, addr := range rawTo {
		expanded, err := expandPigeonEnv(strings.TrimSpace(addr))
		if err != nil {
			return resolvedEmailConfig{}, fmt.Errorf("to %w", err)
		}
		if expanded == "" {
			continue
		}
		if hasHeaderBreak(expanded) {
			return resolvedEmailConfig{}, fmt.Errorf("收件人地址 %q 包含非法换行符", expanded)
		}
		toList = append(toList, expanded)
	}
	if len(toList) == 0 {
		return resolvedEmailConfig{}, errors.New("缺少收件人配置 to（或通过 --to 指定）")
	}

	tlsMode := strings.ToLower(strings.TrimSpace(ch.TLS))
	if tlsMode == "" {
		tlsMode = "auto"
	}
	switch tlsMode {
	case "auto", "ssl", "starttls", "none":
	default:
		return resolvedEmailConfig{}, fmt.Errorf("不支持的 tls 模式 %q（可选：auto、ssl、starttls、none）", ch.TLS)
	}

	port := ch.Port
	if port <= 0 {
		switch tlsMode {
		case "ssl":
			port = 465
		case "none":
			port = 25
		default:
			port = 587
		}
	}

	return resolvedEmailConfig{
		Host: host,
		Port: port,
		User: user,
		Pass: pass,
		From: from,
		To:   toList,
		TLS:  tlsMode,
	}, nil
}

func sendEmail(ctx context.Context, ch pigeonChannelConfig, msg pigeonMessage) error {
	ec, err := resolveEmailConfig(ch, msg.ToOverride)
	if err != nil {
		return err
	}

	subject := strings.TrimSpace(msg.Title)
	if subject == "" {
		subject = firstLinePreview(msg.Body, 50)
	}
	if hasHeaderBreak(subject) {
		return errors.New("邮件主题不能包含换行符")
	}

	addr := net.JoinHostPort(ec.Host, strconv.Itoa(ec.Port))
	dialer := &net.Dialer{Timeout: msg.Timeout}
	tlsCfg := &tls.Config{ServerName: ec.Host, MinVersion: tls.VersionTLS12}

	useImplicitTLS := ec.TLS == "ssl" || (ec.TLS == "auto" && ec.Port == 465)

	var conn net.Conn
	if useImplicitTLS {
		tlsDialer := &tls.Dialer{NetDialer: dialer, Config: tlsCfg}
		conn, err = tlsDialer.DialContext(ctx, "tcp", addr)
	} else {
		conn, err = dialer.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return fmt.Errorf("连接 SMTP 服务器 %s 失败: %w", addr, err)
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}

	client, err := smtp.NewClient(conn, ec.Host)
	if err != nil {
		_ = conn.Close()
		return fmt.Errorf("初始化 SMTP 客户端失败: %w", err)
	}
	defer func() {
		_ = client.Quit()
	}()

	if !useImplicitTLS && (ec.TLS == "starttls" || ec.TLS == "auto") {
		if ok, _ := client.Extension("STARTTLS"); ok {
			if err := client.StartTLS(tlsCfg); err != nil {
				return fmt.Errorf("STARTTLS 握手失败: %w", err)
			}
		} else if ec.TLS == "starttls" {
			return errors.New("SMTP 服务器不支持 STARTTLS")
		}
	}

	if ec.User != "" || ec.Pass != "" {
		if err := client.Auth(pigeonPlainAuth{username: ec.User, password: ec.Pass}); err != nil {
			return fmt.Errorf("SMTP 认证失败: %w", err)
		}
	}

	if err := client.Mail(ec.From); err != nil {
		return fmt.Errorf("设置发件人失败: %w", err)
	}
	for _, rcpt := range ec.To {
		if err := client.Rcpt(rcpt); err != nil {
			return fmt.Errorf("设置收件人 %s 失败: %w", rcpt, err)
		}
	}

	w, err := client.Data()
	if err != nil {
		return fmt.Errorf("发送邮件数据失败: %w", err)
	}
	rawEmail := buildEmailMessage(ec.From, ec.To, subject, msg.Body, msg.Format, msg.NowFunc())
	if _, err := w.Write(rawEmail); err != nil {
		_ = w.Close()
		return err
	}
	return w.Close()
}

type pigeonPlainAuth struct {
	username string
	password string
}

func (a pigeonPlainAuth) Start(_ *smtp.ServerInfo) (string, []byte, error) {
	resp := []byte("\x00" + a.username + "\x00" + a.password)
	return "PLAIN", resp, nil
}

func (a pigeonPlainAuth) Next(_ []byte, more bool) ([]byte, error) {
	if more {
		return nil, errors.New("unexpected server challenge")
	}
	return nil, nil
}

func buildEmailMessage(from string, to []string, subject, body, format string, now time.Time) []byte {
	contentType := "text/plain; charset=UTF-8"
	if format == "html" {
		contentType = "text/html; charset=UTF-8"
	}
	encodedSubject := mime.BEncoding.Encode("utf-8", subject)
	normalizedBody := strings.ReplaceAll(strings.ReplaceAll(body, "\r\n", "\n"), "\n", "\r\n")

	var b strings.Builder
	fmt.Fprintf(&b, "From: %s\r\n", from)
	fmt.Fprintf(&b, "To: %s\r\n", strings.Join(to, ", "))
	fmt.Fprintf(&b, "Subject: %s\r\n", encodedSubject)
	fmt.Fprintf(&b, "Date: %s\r\n", now.Format(time.RFC1123Z))
	b.WriteString("MIME-Version: 1.0\r\n")
	fmt.Fprintf(&b, "Content-Type: %s\r\n", contentType)
	b.WriteString("\r\n")
	b.WriteString(normalizedBody)
	if !strings.HasSuffix(normalizedBody, "\r\n") {
		b.WriteString("\r\n")
	}
	return []byte(b.String())
}

func hasHeaderBreak(s string) bool {
	return strings.ContainsAny(s, "\r\n")
}

func firstLinePreview(s string, maxRunes int) string {
	line := strings.TrimSpace(strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")[0])
	if line == "" {
		return "通知"
	}
	runes := []rune(line)
	if len(runes) <= maxRunes {
		return line
	}
	return string(runes[:maxRunes]) + "..."
}

func summarizePigeonChannel(ch pigeonChannelConfig) string {
	return summarizePigeonChannelWithOverride(ch, nil)
}

func summarizePigeonChannelWithOverride(ch pigeonChannelConfig, toOverride []string) string {
	switch strings.ToLower(strings.TrimSpace(ch.Type)) {
	case "wecom", "dingtalk", "feishu":
		s := maskPigeonURL(ch.Webhook)
		if strings.TrimSpace(ch.Secret) != "" {
			s += " [已加签]"
		}
		return s
	case "email":
		host := strings.TrimSpace(ch.Host)
		if host == "" {
			host = "(未配置host)"
		}
		port := ch.Port
		if port <= 0 {
			port = 587
		}
		to := []string(ch.To)
		if len(toOverride) > 0 {
			to = toOverride
		}
		return fmt.Sprintf("%s:%d -> %s", host, port, strings.Join(to, ","))
	case "webhook":
		method := strings.ToUpper(strings.TrimSpace(ch.Method))
		if method == "" {
			method = http.MethodPost
		}
		return fmt.Sprintf("%s %s", method, maskPigeonURL(ch.URL))
	default:
		return "(配置无效)"
	}
}

func maskPigeonURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "(未配置URL)"
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "***"
	}
	if u.User != nil {
		u.User = url.User("***")
	}
	// 脱敏路径中的飞书 hook 等末段密钥，但保留 ${ENV_VAR} 占位符原样可见
	parts := strings.Split(u.Path, "/")
	for i, p := range parts {
		if i > 0 && (strings.EqualFold(parts[i-1], "hook") || strings.EqualFold(parts[i-1], "webhooks")) && p != "" && !strings.Contains(p, "${") {
			parts[i] = maskSecretToken(p)
		}
	}
	u.Path = strings.Join(parts, "/")

	if u.RawQuery != "" {
		q := u.Query()
		for k, vals := range q {
			lk := strings.ToLower(k)
			if strings.Contains(lk, "key") || strings.Contains(lk, "token") || strings.Contains(lk, "secret") || strings.Contains(lk, "sign") {
				for i, v := range vals {
					if !strings.Contains(v, "${") {
						vals[i] = maskSecretToken(v)
					}
				}
				q[k] = vals
			}
		}
		u.RawQuery = q.Encode()
	}
	return u.String()
}

func maskSecretToken(s string) string {
	if len(s) <= 8 {
		return "***"
	}
	return s[:3] + "***" + s[len(s)-3:]
}
