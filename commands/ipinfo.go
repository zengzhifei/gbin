package commands

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/zengzhifei/gbin/internal/registry"
)

func init() {
	registry.Register(registry.Spec{
		New: NewIpinfo,
	})
}

const (
	ipinfoMaxBodyBytes    = 256
	ipinfoMaxGeoBodyBytes = 16 * 1024
)

var defaultGeoIPEndpoints = []string{
	"http://ip-api.com/json/{ip}?lang=zh-CN&fields=status,message,country,regionName,city,isp,org,as,timezone",
	"https://ipwho.is/{ip}",
	"https://api.ip.sb/geoip/{ip}",
}

var cgnatPrefix = netip.MustParsePrefix("100.64.0.0/10")

type ipinfoOptions struct {
	all     bool
	ipv4    bool
	ipv6    bool
	public  bool
	geo     bool
	timeout time.Duration
	jsonOut bool
}

type ipinfoInterface struct {
	Name      string   `json:"name"`
	Status    string   `json:"status"`
	MAC       string   `json:"mac,omitempty"`
	Addresses []string `json:"addresses"`
}

type ipinfoGeo struct {
	Country  string `json:"country,omitempty"`
	Region   string `json:"region,omitempty"`
	City     string `json:"city,omitempty"`
	ISP      string `json:"isp,omitempty"`
	Org      string `json:"org,omitempty"`
	ASN      string `json:"asn,omitempty"`
	Timezone string `json:"timezone,omitempty"`
}

type ipinfoPublicEntry struct {
	Label string     `json:"label"`
	IP    string     `json:"ip"`
	Geo   *ipinfoGeo `json:"geo,omitempty"`
}

type ipinfoLocalReport struct {
	Interfaces []ipinfoInterface   `json:"interfaces"`
	PublicIP   string              `json:"public_ip,omitempty"`
	PublicGeo  *ipinfoGeo          `json:"public_geo,omitempty"`
	PublicIPs  []ipinfoPublicEntry `json:"public_ips,omitempty"`
}

type ipinfoTarget struct {
	Input       string     `json:"input"`
	Kind        string     `json:"kind"`
	Version     string     `json:"version"`
	Address     string     `json:"address,omitempty"`
	CIDR        string     `json:"cidr,omitempty"`
	Netmask     string     `json:"netmask,omitempty"`
	Wildcard    string     `json:"wildcard,omitempty"`
	Network     string     `json:"network,omitempty"`
	Broadcast   string     `json:"broadcast,omitempty"`
	StartIP     string     `json:"start_ip,omitempty"`
	EndIP       string     `json:"end_ip,omitempty"`
	UsableRange string     `json:"usable_range,omitempty"`
	TotalIPs    string     `json:"total_ips,omitempty"`
	UsableIPs   string     `json:"usable_ips,omitempty"`
	Type        string     `json:"type"`
	Geo         *ipinfoGeo `json:"geo,omitempty"`
}

// NewIpinfo 创建网卡 IP、公网出口 IP 与 CIDR 子网查询命令。
func NewIpinfo() *cobra.Command {
	opts := ipinfoOptions{
		timeout: 3 * time.Second,
	}

	c := &cobra.Command{
		Use:   "ipinfo [IP或CIDR...]",
		Short: "查看本机网卡 IP、公网出口 IP、归属地与 CIDR 子网信息",
		Long: "无参数时查看本机活跃网卡地址（默认不发起外网请求；可用 -p 同时探测直连与代理公网出口 IP，-g 同时查询公网归属地/运营商/ASN）。\n" +
			"传入 IP 或 CIDR 时默认离线解析地址类型或网段范围，传入公网 IP 并加 -g 可查询其归属地、运营商与 ASN。",
		Example: "  gbin ipinfo\n" +
			"  gbin ipinfo -a -6\n" +
			"  gbin ipinfo -p -4\n" +
			"  gbin ipinfo -p -g\n" +
			"  gbin ipinfo -g 8.8.8.8\n" +
			"  gbin ipinfo 192.168.1.10/24\n" +
			"  gbin ipinfo 2001:db8::1/64 8.8.8.8 --json",
		Args: cobra.ArbitraryArgs,
		RunE: func(c *cobra.Command, args []string) error {
			return runIpinfo(c, opts, args)
		},
	}

	c.Flags().BoolVarP(&opts.all, "all", "a", false, "显示全部网卡（含回环、未启用及 IPv6 链路本地地址）")
	c.Flags().BoolVarP(&opts.ipv4, "ipv4", "4", false, "仅显示或查询 IPv4")
	c.Flags().BoolVarP(&opts.ipv6, "ipv6", "6", false, "仅显示或查询 IPv6")
	c.Flags().BoolVarP(&opts.public, "public", "p", false, "查询公网出口 IP（同时探测直连与代理/境外出口）")
	c.Flags().BoolVarP(&opts.geo, "geo", "g", false, "查询公网 IP 归属地、运营商与 ASN 信息")
	c.Flags().DurationVarP(&opts.timeout, "timeout", "t", 3*time.Second, "公网 IP 查询超时时间")
	c.Flags().BoolVar(&opts.jsonOut, "json", false, "以 JSON 格式输出结果")

	return c
}

func runIpinfo(c *cobra.Command, opts ipinfoOptions, args []string) error {
	if err := validateIpinfoOptions(opts, args); err != nil {
		return err
	}

	if len(args) > 0 {
		return runIpinfoTargets(c, opts, args)
	}
	return runIpinfoLocal(c, opts)
}

func validateIpinfoOptions(opts ipinfoOptions, args []string) error {
	if opts.ipv4 && opts.ipv6 {
		return fmt.Errorf("-4/--ipv4 与 -6/--ipv6 不能同时使用")
	}
	if opts.timeout <= 0 {
		return fmt.Errorf("超时时间必须大于 0，当前为 %s", opts.timeout)
	}
	if len(args) > 0 && (opts.all || opts.public) {
		return fmt.Errorf("解析指定 IP 或 CIDR 时不能同时使用 -a 或 -p")
	}
	return nil
}

func runIpinfoLocal(c *cobra.Command, opts ipinfoOptions) error {
	ifaces, err := collectLocalInterfaces(opts)
	if err != nil {
		return err
	}

	var entries []ipinfoPublicEntry
	if opts.public || opts.geo {
		baseCtx := c.Context()
		if baseCtx == nil {
			baseCtx = context.Background()
		}
		entries, err = fetchPublicIPs(baseCtx, opts)
		if err != nil {
			return err
		}
		if opts.geo && len(entries) > 0 {
			if err := attachGeoToPublicEntries(baseCtx, entries, opts.timeout); err != nil {
				return err
			}
		}
	}

	if opts.jsonOut {
		report := ipinfoLocalReport{
			Interfaces: ifaces,
		}
		if len(entries) > 0 {
			report.PublicIP = entries[0].IP
			report.PublicGeo = entries[0].Geo
			if len(entries) > 1 {
				report.PublicIPs = entries
			}
		}
		enc := json.NewEncoder(c.OutOrStdout())
		enc.SetIndent("", "  ")
		return enc.Encode(report)
	}

	out := c.OutOrStdout()
	if len(ifaces) == 0 {
		_, _ = fmt.Fprintln(out, "未找到符合条件的网卡")
	} else {
		tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "网卡\t状态\tMAC\t地址")
		for _, item := range ifaces {
			mac := item.MAC
			if mac == "" {
				mac = "-"
			}
			if len(item.Addresses) == 0 {
				_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t-\n", item.Name, item.Status, mac)
				continue
			}
			for i, addr := range item.Addresses {
				if i == 0 {
					_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", item.Name, item.Status, mac, addr)
				} else {
					_, _ = fmt.Fprintf(tw, "\t\t\t%s\n", addr)
				}
			}
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}

	if len(entries) == 1 {
		_, _ = fmt.Fprintf(out, "\n公网出口 IP: %s\n", entries[0].IP)
		if entries[0].Geo != nil {
			tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			writeGeoFields(tw, entries[0].Geo)
			if err := tw.Flush(); err != nil {
				return err
			}
		}
	} else if len(entries) > 1 {
		for _, entry := range entries {
			_, _ = fmt.Fprintf(out, "\n%s: %s\n", publicEntryHeading(entry.Label), entry.IP)
			if entry.Geo != nil {
				tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
				writeGeoFields(tw, entry.Geo)
				if err := tw.Flush(); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func collectLocalInterfaces(opts ipinfoOptions) ([]ipinfoInterface, error) {
	rawIfaces, err := net.Interfaces()
	if err != nil {
		return nil, fmt.Errorf("读取本机网卡失败: %w", err)
	}

	sort.Slice(rawIfaces, func(i, j int) bool {
		return rawIfaces[i].Index < rawIfaces[j].Index
	})

	result := make([]ipinfoInterface, 0, len(rawIfaces))
	for _, iface := range rawIfaces {
		isUp := iface.Flags&net.FlagUp != 0
		isLoopback := iface.Flags&net.FlagLoopback != 0
		if !opts.all && (!isUp || isLoopback) {
			continue
		}

		rawAddrs, err := iface.Addrs()
		if err != nil {
			continue
		}

		var prefixes []netip.Prefix
		for _, a := range rawAddrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			prefix, ok := netIPNetToPrefix(ipNet)
			if !ok {
				continue
			}
			addr := prefix.Addr()
			if opts.ipv4 && !addr.Is4() {
				continue
			}
			if opts.ipv6 && !addr.Is6() {
				continue
			}
			if !opts.all && !opts.ipv6 && addr.Is6() && addr.IsLinkLocalUnicast() {
				continue
			}
			prefixes = append(prefixes, prefix)
		}

		if !opts.all && len(prefixes) == 0 {
			continue
		}

		sort.Slice(prefixes, func(i, j int) bool {
			ai, aj := prefixes[i].Addr(), prefixes[j].Addr()
			if ai.Is4() != aj.Is4() {
				return ai.Is4()
			}
			return ai.Less(aj)
		})

		addrs := make([]string, len(prefixes))
		for i, p := range prefixes {
			addrs[i] = p.String()
		}

		status := "DOWN"
		if isUp {
			status = "UP"
		}
		if isLoopback {
			status += ",LOOPBACK"
		}

		result = append(result, ipinfoInterface{
			Name:      iface.Name,
			Status:    status,
			MAC:       iface.HardwareAddr.String(),
			Addresses: addrs,
		})
	}
	return result, nil
}

func netIPNetToPrefix(ipNet *net.IPNet) (netip.Prefix, bool) {
	if ipNet == nil {
		return netip.Prefix{}, false
	}
	addr, ok := netip.AddrFromSlice(ipNet.IP)
	if !ok {
		return netip.Prefix{}, false
	}
	ones, totalBits := ipNet.Mask.Size()
	if totalBits == 0 {
		return netip.Prefix{}, false
	}
	if addr.Is4In6() {
		addr = addr.Unmap()
		if totalBits == 128 && ones >= 96 {
			ones -= 96
		}
	}
	return netip.PrefixFrom(addr, ones), true
}

func publicEntryHeading(label string) string {
	switch label {
	case "direct":
		return "公网出口 IP (直连)"
	case "proxy":
		return "公网出口 IP (代理/境外)"
	default:
		return "公网出口 IP"
	}
}

func attachGeoToPublicEntries(ctx context.Context, entries []ipinfoPublicEntry, timeout time.Duration) error {
	if len(entries) == 1 {
		geo, err := fetchGeoIP(ctx, entries[0].IP, timeout)
		if err != nil {
			return err
		}
		entries[0].Geo = geo
		return nil
	}

	errs := make([]error, len(entries))
	geos := make([]*ipinfoGeo, len(entries))
	var wg sync.WaitGroup
	for i := range entries {
		wg.Add(1)
		go func(idx int, ip string) {
			defer wg.Done()
			geos[idx], errs[idx] = fetchGeoIP(ctx, ip, timeout)
		}(i, entries[i].IP)
	}
	wg.Wait()

	var firstErr error
	succeeded := false
	for i := range entries {
		if errs[i] == nil {
			entries[i].Geo = geos[i]
			succeeded = true
		} else if firstErr == nil {
			firstErr = errs[i]
		}
	}
	if !succeeded && firstErr != nil {
		return firstErr
	}
	return nil
}

func fetchPublicIPs(ctx context.Context, opts ipinfoOptions) ([]ipinfoPublicEntry, error) {
	hasGenericOverride := strings.TrimSpace(os.Getenv("GBIN_IPINFO_ENDPOINTS")) != ""
	hasDirectOverride := strings.TrimSpace(os.Getenv("GBIN_IPINFO_DIRECT_ENDPOINTS")) != ""
	hasProxyOverride := strings.TrimSpace(os.Getenv("GBIN_IPINFO_PROXY_ENDPOINTS")) != ""

	if hasGenericOverride && !hasDirectOverride && !hasProxyOverride {
		endpoints := splitEnvEndpoints("GBIN_IPINFO_ENDPOINTS", nil)
		ip, err := racePublicIPEndpoints(ctx, endpoints, opts, true)
		if err != nil {
			return nil, err
		}
		return []ipinfoPublicEntry{{Label: "public", IP: ip}}, nil
	}

	directEndpoints := splitEnvEndpoints("GBIN_IPINFO_DIRECT_ENDPOINTS", defaultDirectPublicIPEndpoints(opts))
	proxyEndpoints := splitEnvEndpoints("GBIN_IPINFO_PROXY_ENDPOINTS", defaultProxyPublicIPEndpoints(opts))

	var (
		directIP  string
		directErr error
		proxyIP   string
		proxyErr  error
		wg        sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		directIP, directErr = racePublicIPEndpoints(ctx, directEndpoints, opts, false)
	}()
	go func() {
		defer wg.Done()
		proxyIP, proxyErr = racePublicIPEndpoints(ctx, proxyEndpoints, opts, true)
	}()
	wg.Wait()

	switch {
	case directErr == nil && proxyErr == nil:
		if directIP == proxyIP {
			return []ipinfoPublicEntry{{Label: "public", IP: directIP}}, nil
		}
		return []ipinfoPublicEntry{
			{Label: "direct", IP: directIP},
			{Label: "proxy", IP: proxyIP},
		}, nil
	case directErr == nil:
		return []ipinfoPublicEntry{{Label: "public", IP: directIP}}, nil
	case proxyErr == nil:
		return []ipinfoPublicEntry{{Label: "public", IP: proxyIP}}, nil
	default:
		if directErr != nil {
			return nil, directErr
		}
		return nil, proxyErr
	}
}

func racePublicIPEndpoints(ctx context.Context, endpoints []string, opts ipinfoOptions, useProxy bool) (string, error) {
	if len(endpoints) == 0 {
		return "", fmt.Errorf("查询公网出口 IP 失败：没有可用查询端点")
	}

	network := "tcp"
	if opts.ipv4 {
		network = "tcp4"
	} else if opts.ipv6 {
		network = "tcp6"
	}

	dialer := &net.Dialer{Timeout: opts.timeout}
	transport := &http.Transport{
		DialContext: func(dialCtx context.Context, _, addr string) (net.Conn, error) {
			return dialer.DialContext(dialCtx, network, addr)
		},
		DisableKeepAlives: true,
	}
	if useProxy {
		transport.Proxy = http.ProxyFromEnvironment
	}
	defer transport.CloseIdleConnections()

	client := &http.Client{
		Transport: transport,
	}

	raceCtx, cancel := context.WithTimeout(ctx, opts.timeout)
	defer cancel()

	type publicIPResult struct {
		ip  string
		err error
	}
	results := make(chan publicIPResult, len(endpoints))

	for _, endpoint := range endpoints {
		go func(url string) {
			ip, err := fetchPublicIPFromEndpoint(raceCtx, client, url, opts)
			results <- publicIPResult{ip: ip, err: err}
		}(endpoint)
	}

	var lastErr error
	for range endpoints {
		res := <-results
		if res.err == nil {
			cancel()
			return res.ip, nil
		}
		lastErr = res.err
	}

	if lastErr != nil {
		return "", fmt.Errorf("查询公网出口 IP 失败: %w", lastErr)
	}
	return "", fmt.Errorf("查询公网出口 IP 失败：没有可用查询端点")
}

func fetchPublicIPFromEndpoint(ctx context.Context, client *http.Client, endpoint string, opts ipinfoOptions) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "gbin-ipinfo/1.0")
	req.Header.Set("Accept", "text/plain")

	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, ipinfoMaxBodyBytes))
	_ = resp.Body.Close()
	if readErr != nil {
		return "", readErr
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%s 返回状态码 %d", endpoint, resp.StatusCode)
	}

	raw := strings.TrimSpace(string(body))
	addr, parseErr := netip.ParseAddr(raw)
	if parseErr != nil {
		return "", fmt.Errorf("%s 返回了非 IP 内容 %q", endpoint, raw)
	}
	if addr.Is4In6() {
		addr = addr.Unmap()
	}
	if opts.ipv4 && !addr.Is4() {
		return "", fmt.Errorf("%s 返回的 %s 不是 IPv4 地址", endpoint, addr)
	}
	if opts.ipv6 && !addr.Is6() {
		return "", fmt.Errorf("%s 返回的 %s 不是 IPv6 地址", endpoint, addr)
	}
	return addr.String(), nil
}

func defaultDirectPublicIPEndpoints(opts ipinfoOptions) []string {
	if opts.ipv6 {
		return []string{
			"https://6.ipw.cn",
		}
	}
	return []string{
		"https://myip.ipip.net/s",
		"https://4.ipw.cn",
	}
}

func defaultProxyPublicIPEndpoints(opts ipinfoOptions) []string {
	if opts.ipv6 {
		return []string{
			"https://ifconfig.me/ip",
			"https://icanhazip.com",
			"https://api64.ipify.org",
		}
	}
	return []string{
		"https://ifconfig.me/ip",
		"https://icanhazip.com",
		"https://api.ipify.org",
	}
}

func resolveGeoIPEndpoints() []string {
	return splitEnvEndpoints("GBIN_IPINFO_GEO_ENDPOINTS", defaultGeoIPEndpoints)
}

func splitEnvEndpoints(envKey string, defaults []string) []string {
	raw := strings.TrimSpace(os.Getenv(envKey))
	if raw == "" {
		return defaults
	}
	var endpoints []string
	for _, part := range strings.Split(raw, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			endpoints = append(endpoints, trimmed)
		}
	}
	if len(endpoints) == 0 {
		return defaults
	}
	return endpoints
}

func formatGeoEndpointURL(tmpl, ip string) string {
	switch {
	case strings.Contains(tmpl, "{ip}"):
		return strings.ReplaceAll(tmpl, "{ip}", ip)
	case strings.Contains(tmpl, "%s"):
		return strings.ReplaceAll(tmpl, "%s", ip)
	default:
		return strings.TrimRight(tmpl, "/") + "/" + ip
	}
}

func fetchGeoIP(ctx context.Context, ip string, timeout time.Duration) (*ipinfoGeo, error) {
	endpoints := resolveGeoIPEndpoints()
	if len(endpoints) == 0 {
		return nil, fmt.Errorf("查询 IP %s 归属地信息失败：没有可用查询端点", ip)
	}

	transport := &http.Transport{
		Proxy:             http.ProxyFromEnvironment,
		DisableKeepAlives: true,
	}
	defer transport.CloseIdleConnections()

	client := &http.Client{
		Transport: transport,
	}

	var lastErr error
	for _, tmpl := range endpoints {
		reqURL := formatGeoEndpointURL(tmpl, ip)
		reqCtx, cancel := context.WithTimeout(ctx, timeout)
		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, reqURL, nil)
		if err != nil {
			cancel()
			lastErr = err
			continue
		}
		req.Header.Set("User-Agent", "gbin-ipinfo/1.0")
		req.Header.Set("Accept", "application/json")

		resp, err := client.Do(req)
		if err != nil {
			cancel()
			lastErr = err
			continue
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, ipinfoMaxGeoBodyBytes))
		_ = resp.Body.Close()
		cancel()
		if readErr != nil {
			lastErr = readErr
			continue
		}
		if resp.StatusCode != http.StatusOK {
			lastErr = fmt.Errorf("%s 返回状态码 %d", reqURL, resp.StatusCode)
			continue
		}

		geo, parseErr := parseGeoIPResponse(body)
		if parseErr != nil {
			lastErr = fmt.Errorf("%s: %w", reqURL, parseErr)
			continue
		}
		return geo, nil
	}

	if lastErr != nil {
		return nil, fmt.Errorf("查询 IP %s 归属地信息失败: %w", ip, lastErr)
	}
	return nil, fmt.Errorf("查询 IP %s 归属地信息失败：没有可用查询端点", ip)
}

func parseGeoIPResponse(body []byte) (*ipinfoGeo, error) {
	var raw struct {
		Status          string          `json:"status"`
		Message         string          `json:"message"`
		Success         *bool           `json:"success"`
		Country         string          `json:"country"`
		Region          string          `json:"region"`
		RegionName      string          `json:"regionName"`
		City            string          `json:"city"`
		ISP             string          `json:"isp"`
		Org             string          `json:"org"`
		Organization    string          `json:"organization"`
		ASNOrganization string          `json:"asn_organization"`
		AS              string          `json:"as"`
		ASN             json.RawMessage `json:"asn"`
		Timezone        json.RawMessage `json:"timezone"`
		Connection      *struct {
			ASN json.RawMessage `json:"asn"`
			Org string          `json:"org"`
			ISP string          `json:"isp"`
		} `json:"connection"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("解析归属地响应失败: %w", err)
	}
	if strings.EqualFold(raw.Status, "fail") {
		msg := strings.TrimSpace(raw.Message)
		if msg == "" {
			msg = "status=fail"
		}
		return nil, fmt.Errorf("%s", msg)
	}
	if raw.Success != nil && !*raw.Success {
		msg := strings.TrimSpace(raw.Message)
		if msg == "" {
			msg = "success=false"
		}
		return nil, fmt.Errorf("%s", msg)
	}

	region := firstNonEmpty(raw.RegionName, raw.Region)
	var connISP, connOrg string
	var connASN json.RawMessage
	if raw.Connection != nil {
		connISP = raw.Connection.ISP
		connOrg = raw.Connection.Org
		connASN = raw.Connection.ASN
	}

	isp := firstNonEmpty(raw.ISP, connISP)
	org := firstNonEmpty(raw.Org, raw.Organization, raw.ASNOrganization, connOrg)
	asn := formatASNValue(raw.AS, raw.ASN, connASN)
	tz := parseTimezoneValue(raw.Timezone)

	geo := &ipinfoGeo{
		Country:  strings.TrimSpace(raw.Country),
		Region:   strings.TrimSpace(region),
		City:     strings.TrimSpace(raw.City),
		ISP:      strings.TrimSpace(isp),
		Org:      strings.TrimSpace(org),
		ASN:      strings.TrimSpace(asn),
		Timezone: strings.TrimSpace(tz),
	}

	if geo.Country == "" && geo.Region == "" && geo.City == "" &&
		geo.ISP == "" && geo.Org == "" && geo.ASN == "" {
		return nil, fmt.Errorf("归属地响应缺少有效字段")
	}
	return geo, nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func formatASNValue(asStr string, rawASNs ...json.RawMessage) string {
	if trimmed := strings.TrimSpace(asStr); trimmed != "" {
		return trimmed
	}
	for _, raw := range rawASNs {
		if len(raw) == 0 || string(raw) == "null" {
			continue
		}
		var num int64
		if err := json.Unmarshal(raw, &num); err == nil && num > 0 {
			return fmt.Sprintf("AS%d", num)
		}
		var s string
		if err := json.Unmarshal(raw, &s); err == nil {
			s = strings.TrimSpace(s)
			if s == "" {
				continue
			}
			if _, convErr := strconv.ParseInt(s, 10, 64); convErr == nil {
				return "AS" + s
			}
			return s
		}
	}
	return ""
}

func parseTimezoneValue(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return strings.TrimSpace(s)
	}
	var obj struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &obj); err == nil {
		return strings.TrimSpace(obj.ID)
	}
	return ""
}

func formatGeoLocation(g *ipinfoGeo) string {
	if g == nil {
		return ""
	}
	parts := make([]string, 0, 3)
	for _, part := range []string{g.Country, g.Region, g.City} {
		if part == "" {
			continue
		}
		if len(parts) > 0 && parts[len(parts)-1] == part {
			continue
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, " ")
}

func writeGeoFields(w io.Writer, g *ipinfoGeo) {
	if g == nil {
		return
	}
	if loc := formatGeoLocation(g); loc != "" {
		_, _ = fmt.Fprintf(w, "归属地:\t%s\n", loc)
	}
	if g.ISP != "" {
		_, _ = fmt.Fprintf(w, "运营商:\t%s\n", g.ISP)
	}
	if g.Org != "" && g.Org != g.ISP {
		_, _ = fmt.Fprintf(w, "组织:\t%s\n", g.Org)
	}
	if g.ASN != "" {
		_, _ = fmt.Fprintf(w, "ASN:\t%s\n", g.ASN)
	}
	if g.Timezone != "" {
		_, _ = fmt.Fprintf(w, "时区:\t%s\n", g.Timezone)
	}
}

func runIpinfoTargets(c *cobra.Command, opts ipinfoOptions, args []string) error {
	targets := make([]ipinfoTarget, 0, len(args))
	for _, arg := range args {
		target, err := parseIpinfoTarget(arg)
		if err != nil {
			return err
		}
		targets = append(targets, target)
	}

	if opts.geo {
		baseCtx := c.Context()
		if baseCtx == nil {
			baseCtx = context.Background()
		}
		for i := range targets {
			if targets[i].Kind == "ip" && targets[i].Type == "公网地址" {
				geo, err := fetchGeoIP(baseCtx, targets[i].Address, opts.timeout)
				if err != nil {
					return err
				}
				targets[i].Geo = geo
			}
		}
	}

	if opts.jsonOut {
		enc := json.NewEncoder(c.OutOrStdout())
		enc.SetIndent("", "  ")
		return enc.Encode(targets)
	}

	out := c.OutOrStdout()
	for i, target := range targets {
		if i > 0 {
			_, _ = fmt.Fprintln(out)
		}
		if err := printIpinfoTarget(out, target); err != nil {
			return err
		}
	}
	return nil
}

func parseIpinfoTarget(arg string) (ipinfoTarget, error) {
	if strings.Contains(arg, "/") {
		prefix, err := netip.ParsePrefix(arg)
		if err != nil {
			return ipinfoTarget{}, fmt.Errorf("无效的 IP 或 CIDR: %s", arg)
		}
		if prefix.Addr().Is4In6() {
			addr := prefix.Addr().Unmap()
			bits := prefix.Bits()
			if bits >= 96 {
				bits -= 96
			}
			prefix = netip.PrefixFrom(addr, bits)
		}
		if prefix.Addr().Is4() {
			return buildIPv4CIDRTarget(arg, prefix), nil
		}
		return buildIPv6CIDRTarget(arg, prefix), nil
	}

	addr, err := netip.ParseAddr(arg)
	if err != nil {
		return ipinfoTarget{}, fmt.Errorf("无效的 IP 或 CIDR: %s", arg)
	}
	if addr.Is4In6() {
		addr = addr.Unmap()
	}
	version := "IPv6"
	if addr.Is4() {
		version = "IPv4"
	}
	return ipinfoTarget{
		Input:   arg,
		Kind:    "ip",
		Version: version,
		Address: addr.String(),
		Type:    classifyIPAddr(addr),
	}, nil
}

func buildIPv4CIDRTarget(input string, prefix netip.Prefix) ipinfoTarget {
	masked := prefix.Masked()
	bits := masked.Bits()
	hostBits := 32 - bits

	netInt := binary.BigEndian.Uint32(masked.Addr().AsSlice())
	var maskInt uint32
	if bits > 0 {
		maskInt = ^uint32(0) << uint(hostBits)
	}
	wildcardInt := ^maskInt
	bcastInt := netInt | wildcardInt

	total := uint64(1) << uint(hostBits)
	var usableCount uint64
	var firstUsable, lastUsable uint32

	switch bits {
	case 32:
		usableCount = 1
		firstUsable = netInt
		lastUsable = netInt
	case 31:
		usableCount = 2
		firstUsable = netInt
		lastUsable = bcastInt
	default:
		usableCount = total - 2
		firstUsable = netInt + 1
		lastUsable = bcastInt - 1
	}

	return ipinfoTarget{
		Input:       input,
		Kind:        "cidr",
		Version:     "IPv4",
		CIDR:        masked.String(),
		Netmask:     uint32ToIPv4(maskInt).String(),
		Wildcard:    uint32ToIPv4(wildcardInt).String(),
		Network:     uint32ToIPv4(netInt).String(),
		Broadcast:   uint32ToIPv4(bcastInt).String(),
		UsableRange: fmt.Sprintf("%s - %s", uint32ToIPv4(firstUsable), uint32ToIPv4(lastUsable)),
		TotalIPs:    strconv.FormatUint(total, 10),
		UsableIPs:   strconv.FormatUint(usableCount, 10),
		Type:        classifyIPAddr(masked.Addr()),
	}
}

func buildIPv6CIDRTarget(input string, prefix netip.Prefix) ipinfoTarget {
	masked := prefix.Masked()
	bits := masked.Bits()
	startAddr := masked.Addr()

	endBytes := startAddr.As16()
	for bit := bits; bit < 128; bit++ {
		endBytes[bit/8] |= 1 << (7 - (bit % 8))
	}
	endAddr := netip.AddrFrom16(endBytes)

	total := new(big.Int).Lsh(big.NewInt(1), uint(128-bits))

	return ipinfoTarget{
		Input:    input,
		Kind:     "cidr",
		Version:  "IPv6",
		CIDR:     masked.String(),
		StartIP:  startAddr.String(),
		EndIP:    endAddr.String(),
		TotalIPs: total.String(),
		Type:     classifyIPAddr(startAddr),
	}
}

func uint32ToIPv4(v uint32) netip.Addr {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], v)
	return netip.AddrFrom4(b)
}

func classifyIPAddr(addr netip.Addr) string {
	switch {
	case addr.IsUnspecified():
		return "未指定地址"
	case addr.IsLoopback():
		return "回环地址"
	case addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast():
		return "链路本地地址"
	case addr.IsMulticast():
		return "多播地址"
	case addr.Is4() && cgnatPrefix.Contains(addr):
		return "运营商级 NAT (CGNAT)"
	case addr.IsPrivate():
		return "私有网络"
	default:
		return "公网地址"
	}
}

func printIpinfoTarget(w io.Writer, t ipinfoTarget) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintf(tw, "输入:\t%s\n", t.Input)
	_, _ = fmt.Fprintf(tw, "版本:\t%s\n", t.Version)
	if t.Kind == "ip" {
		_, _ = fmt.Fprintf(tw, "地址:\t%s\n", t.Address)
		_, _ = fmt.Fprintf(tw, "类型:\t%s\n", t.Type)
		writeGeoFields(tw, t.Geo)
		return tw.Flush()
	}

	_, _ = fmt.Fprintf(tw, "规范网段:\t%s\n", t.CIDR)
	if t.Version == "IPv4" {
		_, _ = fmt.Fprintf(tw, "子网掩码:\t%s\n", t.Netmask)
		_, _ = fmt.Fprintf(tw, "反掩码:\t%s\n", t.Wildcard)
		_, _ = fmt.Fprintf(tw, "网络地址:\t%s\n", t.Network)
		_, _ = fmt.Fprintf(tw, "广播地址:\t%s\n", t.Broadcast)
		_, _ = fmt.Fprintf(tw, "可用范围:\t%s\n", t.UsableRange)
		_, _ = fmt.Fprintf(tw, "地址总数:\t%s\n", t.TotalIPs)
		_, _ = fmt.Fprintf(tw, "可用主机:\t%s\n", t.UsableIPs)
	} else {
		_, _ = fmt.Fprintf(tw, "起始地址:\t%s\n", t.StartIP)
		_, _ = fmt.Fprintf(tw, "结束地址:\t%s\n", t.EndIP)
		_, _ = fmt.Fprintf(tw, "地址总数:\t%s\n", t.TotalIPs)
	}
	_, _ = fmt.Fprintf(tw, "类型:\t%s\n", t.Type)
	return tw.Flush()
}
