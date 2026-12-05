package commands_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zengzhifei/gbin/commands"
)

func runIpinfoCmd(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	c := commands.NewIpinfo()
	c.SetIn(strings.NewReader(""))
	c.SetOut(&out)
	c.SetErr(&out)
	c.SilenceUsage = true
	c.SilenceErrors = true
	c.SetArgs(args)
	err := c.Execute()
	return out.String(), err
}

func TestIpinfoLocalInterfaces(t *testing.T) {
	// 默认模式：不报错且不会触发外网请求
	if _, err := runIpinfoCmd(t); err != nil {
		t.Fatalf("default ipinfo failed: %v", err)
	}

	type ifaceItem struct {
		Name      string   `json:"name"`
		Status    string   `json:"status"`
		MAC       string   `json:"mac"`
		Addresses []string `json:"addresses"`
	}
	type localReport struct {
		Interfaces []ifaceItem `json:"interfaces"`
		PublicIP   string      `json:"public_ip"`
	}

	// -a 模式应至少包含回环网卡
	out, err := runIpinfoCmd(t, "-a", "--json")
	if err != nil {
		t.Fatalf("ipinfo -a --json failed: %v", err)
	}
	var report localReport
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("unmarshal local report failed: %v\nout=%s", err, out)
	}
	if report.PublicIP != "" {
		t.Fatalf("expected empty public_ip without -p, got %q", report.PublicIP)
	}
	foundLoopback := false
	for _, iface := range report.Interfaces {
		if strings.Contains(iface.Status, "LOOPBACK") {
			foundLoopback = true
			break
		}
	}
	if !foundLoopback {
		t.Fatalf("expected at least one loopback interface in -a output: %+v", report.Interfaces)
	}

	// -a -4 仅返回 IPv4 地址
	out4, err := runIpinfoCmd(t, "-a", "-4", "--json")
	if err != nil {
		t.Fatalf("ipinfo -a -4 --json failed: %v", err)
	}
	var r4 localReport
	if err := json.Unmarshal([]byte(out4), &r4); err != nil {
		t.Fatal(err)
	}
	for _, iface := range r4.Interfaces {
		for _, addr := range iface.Addresses {
			if strings.Contains(addr, ":") || !strings.Contains(addr, ".") {
				t.Fatalf("expected only IPv4 in -4 mode, got %q", addr)
			}
		}
	}

	// -a -6 仅返回 IPv6 地址
	out6, err := runIpinfoCmd(t, "-a", "-6", "--json")
	if err != nil {
		t.Fatalf("ipinfo -a -6 --json failed: %v", err)
	}
	var r6 localReport
	if err := json.Unmarshal([]byte(out6), &r6); err != nil {
		t.Fatal(err)
	}
	for _, iface := range r6.Interfaces {
		for _, addr := range iface.Addresses {
			if !strings.Contains(addr, ":") {
				t.Fatalf("expected only IPv6 in -6 mode, got %q", addr)
			}
		}
	}
}

func TestIpinfoCIDRv4(t *testing.T) {
	type targetItem struct {
		Input       string `json:"input"`
		Kind        string `json:"kind"`
		Version     string `json:"version"`
		CIDR        string `json:"cidr"`
		Netmask     string `json:"netmask"`
		Wildcard    string `json:"wildcard"`
		Network     string `json:"network"`
		Broadcast   string `json:"broadcast"`
		UsableRange string `json:"usable_range"`
		TotalIPs    string `json:"total_ips"`
		UsableIPs   string `json:"usable_ips"`
		Type        string `json:"type"`
	}

	out, err := runIpinfoCmd(t, "--json",
		"192.168.1.10/24",
		"10.0.0.0/31",
		"8.8.8.8/32",
		"0.0.0.0/0",
		"100.64.1.1/24",
	)
	if err != nil {
		t.Fatalf("CIDR v4 failed: %v, out=%s", err, out)
	}

	var got []targetItem
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("unmarshal CIDR v4 failed: %v", err)
	}
	if len(got) != 5 {
		t.Fatalf("got %d targets, want 5", len(got))
	}

	// 192.168.1.10/24
	if got[0].CIDR != "192.168.1.0/24" ||
		got[0].Netmask != "255.255.255.0" ||
		got[0].Wildcard != "0.0.0.255" ||
		got[0].Network != "192.168.1.0" ||
		got[0].Broadcast != "192.168.1.255" ||
		got[0].UsableRange != "192.168.1.1 - 192.168.1.254" ||
		got[0].TotalIPs != "256" ||
		got[0].UsableIPs != "254" ||
		got[0].Type != "私有网络" {
		t.Fatalf("unexpected 192.168.1.10/24 result: %+v", got[0])
	}

	// 10.0.0.0/31 (RFC 3021)
	if got[1].UsableIPs != "2" || got[1].UsableRange != "10.0.0.0 - 10.0.0.1" {
		t.Fatalf("unexpected /31 result: %+v", got[1])
	}

	// 8.8.8.8/32
	if got[2].UsableIPs != "1" || got[2].UsableRange != "8.8.8.8 - 8.8.8.8" || got[2].Type != "公网地址" {
		t.Fatalf("unexpected /32 result: %+v", got[2])
	}

	// 0.0.0.0/0 溢出校验
	if got[3].TotalIPs != "4294967296" || got[3].Netmask != "0.0.0.0" || got[3].Broadcast != "255.255.255.255" {
		t.Fatalf("unexpected /0 result: %+v", got[3])
	}

	// 100.64.1.1/24 CGNAT
	if !strings.Contains(got[4].Type, "CGNAT") {
		t.Fatalf("expected CGNAT classification, got %+v", got[4])
	}

	// 文本模式抽检
	textOut, err := runIpinfoCmd(t, "192.168.1.10/24")
	if err != nil {
		t.Fatalf("text CIDR failed: %v", err)
	}
	for _, substr := range []string{"192.168.1.0/24", "255.255.255.0", "192.168.1.1 - 192.168.1.254", "254"} {
		if !strings.Contains(textOut, substr) {
			t.Fatalf("text output missing %q:\n%s", substr, textOut)
		}
	}
}

func TestIpinfoCIDRv6AndSingleIP(t *testing.T) {
	type targetItem struct {
		Input    string `json:"input"`
		Kind     string `json:"kind"`
		Version  string `json:"version"`
		Address  string `json:"address"`
		CIDR     string `json:"cidr"`
		StartIP  string `json:"start_ip"`
		EndIP    string `json:"end_ip"`
		TotalIPs string `json:"total_ips"`
		Type     string `json:"type"`
	}

	out, err := runIpinfoCmd(t, "--json", "2001:db8::1/64", "::1", "10.0.0.5", "8.8.8.8")
	if err != nil {
		t.Fatalf("IPv6 & IP failed: %v, out=%s", err, out)
	}

	var got []targetItem
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("unmarshal failed: %v", err)
	}
	if len(got) != 4 {
		t.Fatalf("got %d items, want 4", len(got))
	}

	if got[0].CIDR != "2001:db8::/64" ||
		got[0].StartIP != "2001:db8::" ||
		got[0].EndIP != "2001:db8::ffff:ffff:ffff:ffff" ||
		got[0].TotalIPs != "18446744073709551616" {
		t.Fatalf("unexpected 2001:db8::1/64 result: %+v", got[0])
	}
	if got[1].Kind != "ip" || got[1].Version != "IPv6" || got[1].Type != "回环地址" {
		t.Fatalf("unexpected ::1 result: %+v", got[1])
	}
	if got[2].Kind != "ip" || got[2].Version != "IPv4" || got[2].Type != "私有网络" {
		t.Fatalf("unexpected 10.0.0.5 result: %+v", got[2])
	}
	if got[3].Kind != "ip" || got[3].Version != "IPv4" || got[3].Type != "公网地址" {
		t.Fatalf("unexpected 8.8.8.8 result: %+v", got[3])
	}
}

func TestIpinfoPublicWithFallback(t *testing.T) {
	slowServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
			return
		case <-time.After(2 * time.Second):
			_, _ = w.Write([]byte("198.51.100.99"))
		}
	}))
	defer slowServer.Close()

	badServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("error"))
	}))
	defer badServer.Close()

	nonIPServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("<html>not an ip</html>"))
	}))
	defer nonIPServer.Close()

	goodServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("  203.0.113.42 \n"))
	}))
	defer goodServer.Close()

	t.Setenv("GBIN_IPINFO_ENDPOINTS", strings.Join([]string{slowServer.URL, badServer.URL, nonIPServer.URL, goodServer.URL}, ","))

	start := time.Now()
	textOut, err := runIpinfoCmd(t, "-p")
	if err != nil {
		t.Fatalf("ipinfo -p fallback failed: %v, out=%s", err, textOut)
	}
	if elapsed := time.Since(start); elapsed >= time.Second {
		t.Fatalf("concurrent racing took too long (%s), expected < 1s despite slowServer", elapsed)
	}
	if !strings.Contains(textOut, "公网出口 IP: 203.0.113.42") {
		t.Fatalf("missing public IP in text output:\n%s", textOut)
	}

	jsonOut, err := runIpinfoCmd(t, "-p", "--json")
	if err != nil {
		t.Fatalf("ipinfo -p --json failed: %v", err)
	}
	var report struct {
		PublicIP string `json:"public_ip"`
	}
	if err := json.Unmarshal([]byte(jsonOut), &report); err != nil {
		t.Fatal(err)
	}
	if report.PublicIP != "203.0.113.42" {
		t.Fatalf("got public_ip %q, want 203.0.113.42", report.PublicIP)
	}

	// 全部端点失败应返回错误
	t.Setenv("GBIN_IPINFO_ENDPOINTS", badServer.URL+","+nonIPServer.URL)
	if _, err := runIpinfoCmd(t, "-p"); err == nil {
		t.Fatal("expected error when all public IP endpoints fail")
	}
}

func TestIpinfoGeoLookup(t *testing.T) {
	// 1. 测试 ip-api 失败回退到 ipwho.is，并验证字段归一化（指定公网 IP）
	failGeo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"status":"fail","message":"reserved range"}`))
	}))
	defer failGeo.Close()

	ipwhoisServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/8.8.8.8") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{
			"success": true,
			"country": "United States",
			"region": "California",
			"city": "Mountain View",
			"connection": {"asn": 15169, "org": "Google LLC", "isp": "Google LLC"},
			"timezone": {"id": "America/Los_Angeles"}
		}`))
	}))
	defer ipwhoisServer.Close()

	t.Setenv("GBIN_IPINFO_GEO_ENDPOINTS", failGeo.URL+"/{ip},"+ipwhoisServer.URL+"/{ip}")

	out, err := runIpinfoCmd(t, "-g", "8.8.8.8", "--json")
	if err != nil {
		t.Fatalf("ipinfo -g 8.8.8.8 --json failed: %v, out=%s", err, out)
	}
	var targets []struct {
		Address string `json:"address"`
		Geo     *struct {
			Country  string `json:"country"`
			Region   string `json:"region"`
			City     string `json:"city"`
			ISP      string `json:"isp"`
			Org      string `json:"org"`
			ASN      string `json:"asn"`
			Timezone string `json:"timezone"`
		} `json:"geo"`
	}
	if err := json.Unmarshal([]byte(out), &targets); err != nil {
		t.Fatalf("unmarshal geo target failed: %v\nout=%s", err, out)
	}
	if len(targets) != 1 || targets[0].Geo == nil {
		t.Fatalf("expected 1 target with geo, got %+v", targets)
	}
	g := targets[0].Geo
	if g.Country != "United States" || g.Region != "California" || g.City != "Mountain View" ||
		g.ISP != "Google LLC" || g.ASN != "AS15169" || g.Timezone != "America/Los_Angeles" {
		t.Fatalf("unexpected normalized ipwho.is geo: %+v", g)
	}

	// 文本输出校验
	textOut, err := runIpinfoCmd(t, "-g", "8.8.8.8")
	if err != nil {
		t.Fatalf("ipinfo -g 8.8.8.8 text failed: %v", err)
	}
	for _, want := range []string{"United States California Mountain View", "Google LLC", "AS15169", "America/Los_Angeles"} {
		if !strings.Contains(textOut, want) {
			t.Fatalf("text output missing %q:\n%s", want, textOut)
		}
	}

	// 2. 测试自身公网 IP + Geo（-p -g 与单独 -g 两种调用方式），使用 ip-api 中文响应
	pubServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("1.2.4.8"))
	}))
	defer pubServer.Close()

	ipapiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{
			"status": "success",
			"country": "中国",
			"regionName": "北京",
			"city": "北京",
			"isp": "中国电信",
			"org": "ChinaNet",
			"as": "AS4134 Chinanet",
			"timezone": "Asia/Shanghai"
		}`))
	}))
	defer ipapiServer.Close()

	t.Setenv("GBIN_IPINFO_ENDPOINTS", pubServer.URL)
	t.Setenv("GBIN_IPINFO_GEO_ENDPOINTS", ipapiServer.URL+"/{ip}")

	for _, args := range [][]string{{"-p", "-g"}, {"-g"}} {
		selfOut, err := runIpinfoCmd(t, args...)
		if err != nil {
			t.Fatalf("ipinfo %v failed: %v\nout=%s", args, err, selfOut)
		}
		// 重复省市 "北京 北京" 应合并为 "中国 北京"
		for _, want := range []string{"公网出口 IP: 1.2.4.8", "中国 北京", "中国电信", "ChinaNet", "AS4134 Chinanet", "Asia/Shanghai"} {
			if !strings.Contains(selfOut, want) {
				t.Fatalf("self output (%v) missing %q:\n%s", args, want, selfOut)
			}
		}
	}

	selfJSON, err := runIpinfoCmd(t, "-g", "--json")
	if err != nil {
		t.Fatalf("ipinfo -g --json failed: %v", err)
	}
	var localReport struct {
		PublicIP  string `json:"public_ip"`
		PublicGeo *struct {
			Country string `json:"country"`
			ASN     string `json:"asn"`
		} `json:"public_geo"`
	}
	if err := json.Unmarshal([]byte(selfJSON), &localReport); err != nil {
		t.Fatal(err)
	}
	if localReport.PublicIP != "1.2.4.8" || localReport.PublicGeo == nil || localReport.PublicGeo.Country != "中国" {
		t.Fatalf("unexpected local geo report: %+v", localReport)
	}

	// 3. 测试 api.ip.sb 响应格式（asn 数字 + asn_organization + timezone 字符串）
	ipsbServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{
			"country": "Japan",
			"region": "Tokyo",
			"city": "Tokyo",
			"isp": "Cloudflare",
			"asn": 13335,
			"asn_organization": "Cloudflare, Inc.",
			"timezone": "Asia/Tokyo"
		}`))
	}))
	defer ipsbServer.Close()

	t.Setenv("GBIN_IPINFO_GEO_ENDPOINTS", ipsbServer.URL+"/%s")
	sbOut, err := runIpinfoCmd(t, "-g", "1.1.1.1", "--json")
	if err != nil {
		t.Fatalf("api.ip.sb geo failed: %v", err)
	}
	if !strings.Contains(sbOut, `"asn": "AS13335"`) || !strings.Contains(sbOut, `"org": "Cloudflare, Inc."`) {
		t.Fatalf("unexpected api.ip.sb normalized output:\n%s", sbOut)
	}

	// 4. 私有 IP 与 CIDR 加 -g 不应触发外部 GeoIP 请求
	var hits atomic.Int32
	counterServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer counterServer.Close()

	t.Setenv("GBIN_IPINFO_GEO_ENDPOINTS", counterServer.URL+"/{ip}")
	if _, err := runIpinfoCmd(t, "-g", "192.168.1.1", "8.8.8.0/24"); err != nil {
		t.Fatalf("private IP / CIDR with -g failed: %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 remote GeoIP requests for private IP & CIDR, got %d", hits.Load())
	}

	// 5. 公网 IP 查询所有 GeoIP 端点失败应报错
	if _, err := runIpinfoCmd(t, "-g", "8.8.8.8"); err == nil {
		t.Fatal("expected error when all GeoIP endpoints fail for public IP")
	}
}

func TestIpinfoDualPublicIP(t *testing.T) {
	directServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("198.51.100.10"))
	}))
	defer directServer.Close()

	proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("203.0.113.20"))
	}))
	defer proxyServer.Close()

	sameProxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("198.51.100.10"))
	}))
	defer sameProxyServer.Close()

	failServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer failServer.Close()

	geoServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/198.51.100.10"):
			_, _ = w.Write([]byte(`{"status":"success","country":"中国","regionName":"浙江","city":"杭州","isp":"中国电信","as":"AS4134 Chinanet","timezone":"Asia/Shanghai"}`))
		case strings.HasSuffix(r.URL.Path, "/203.0.113.20"):
			_, _ = w.Write([]byte(`{"status":"success","country":"日本","regionName":"东京都","city":"东京","isp":"Example Cloud","as":"AS64512 Example","timezone":"Asia/Tokyo"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer geoServer.Close()

	t.Setenv("GBIN_IPINFO_ENDPOINTS", "")
	t.Setenv("GBIN_IPINFO_DIRECT_ENDPOINTS", directServer.URL)
	t.Setenv("GBIN_IPINFO_PROXY_ENDPOINTS", proxyServer.URL)
	t.Setenv("GBIN_IPINFO_GEO_ENDPOINTS", geoServer.URL+"/{ip}")

	// 1. 直连与代理出口不同时同时展示两个结果 (-p)
	textOut, err := runIpinfoCmd(t, "-p")
	if err != nil {
		t.Fatalf("dual ipinfo -p failed: %v\nout=%s", err, textOut)
	}
	for _, want := range []string{"公网出口 IP (直连): 198.51.100.10", "公网出口 IP (代理/境外): 203.0.113.20"} {
		if !strings.Contains(textOut, want) {
			t.Fatalf("missing %q in dual text output:\n%s", want, textOut)
		}
	}

	jsonOut, err := runIpinfoCmd(t, "-p", "--json")
	if err != nil {
		t.Fatalf("dual ipinfo -p --json failed: %v", err)
	}
	var dualReport struct {
		PublicIP  string `json:"public_ip"`
		PublicIPs []struct {
			Label string `json:"label"`
			IP    string `json:"ip"`
			Geo   *struct {
				Country string `json:"country"`
				ISP     string `json:"isp"`
			} `json:"geo"`
		} `json:"public_ips"`
	}
	if err := json.Unmarshal([]byte(jsonOut), &dualReport); err != nil {
		t.Fatal(err)
	}
	if dualReport.PublicIP != "198.51.100.10" || len(dualReport.PublicIPs) != 2 ||
		dualReport.PublicIPs[0].Label != "direct" || dualReport.PublicIPs[0].IP != "198.51.100.10" ||
		dualReport.PublicIPs[1].Label != "proxy" || dualReport.PublicIPs[1].IP != "203.0.113.20" {
		t.Fatalf("unexpected dual JSON report: %+v", dualReport)
	}

	// 2. -g 同时附带直连与代理的归属地信息
	geoOut, err := runIpinfoCmd(t, "-g")
	if err != nil {
		t.Fatalf("dual ipinfo -g failed: %v\nout=%s", err, geoOut)
	}
	for _, want := range []string{"中国 浙江 杭州", "中国电信", "日本 东京都 东京", "Example Cloud"} {
		if !strings.Contains(geoOut, want) {
			t.Fatalf("missing %q in dual geo output:\n%s", want, geoOut)
		}
	}

	geoJSON, err := runIpinfoCmd(t, "-g", "--json")
	if err != nil {
		t.Fatalf("dual ipinfo -g --json failed: %v", err)
	}
	if err := json.Unmarshal([]byte(geoJSON), &dualReport); err != nil {
		t.Fatal(err)
	}
	if len(dualReport.PublicIPs) != 2 || dualReport.PublicIPs[0].Geo == nil || dualReport.PublicIPs[1].Geo == nil ||
		dualReport.PublicIPs[0].Geo.Country != "中国" || dualReport.PublicIPs[1].Geo.Country != "日本" {
		t.Fatalf("unexpected dual geo JSON report: %+v", dualReport)
	}

	// 3. 直连与代理 IP 相同时自动去重为单一结果
	t.Setenv("GBIN_IPINFO_PROXY_ENDPOINTS", sameProxyServer.URL)
	dedupOut, err := runIpinfoCmd(t, "-p")
	if err != nil {
		t.Fatalf("dedup ipinfo -p failed: %v", err)
	}
	if !strings.Contains(dedupOut, "公网出口 IP: 198.51.100.10") || strings.Contains(dedupOut, "(直连)") {
		t.Fatalf("expected deduplicated single public IP output:\n%s", dedupOut)
	}
	dedupJSON, err := runIpinfoCmd(t, "-p", "--json")
	if err != nil {
		t.Fatal(err)
	}
	dualReport.PublicIPs = nil
	if err := json.Unmarshal([]byte(dedupJSON), &dualReport); err != nil {
		t.Fatal(err)
	}
	if dualReport.PublicIP != "198.51.100.10" || len(dualReport.PublicIPs) != 0 {
		t.Fatalf("expected empty public_ips after dedup: %+v", dualReport)
	}

	// 4. 一侧失败而另一侧成功时返回单条结果
	t.Setenv("GBIN_IPINFO_PROXY_ENDPOINTS", failServer.URL)
	partialOut, err := runIpinfoCmd(t, "-p")
	if err != nil {
		t.Fatalf("partial failure ipinfo -p failed: %v", err)
	}
	if !strings.Contains(partialOut, "公网出口 IP: 198.51.100.10") {
		t.Fatalf("expected fallback single IP on partial failure:\n%s", partialOut)
	}

	// 5. 两侧均失败时返回错误
	t.Setenv("GBIN_IPINFO_DIRECT_ENDPOINTS", failServer.URL)
	if _, err := runIpinfoCmd(t, "-p"); err == nil {
		t.Fatal("expected error when both direct and proxy groups fail")
	}
}

func TestIpinfoValidationErrors(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{name: "ipv4 and ipv6 mutex", args: []string{"-4", "-6"}},
		{name: "non-positive timeout", args: []string{"-t", "0s"}},
		{name: "all with target arg", args: []string{"-a", "192.168.1.1"}},
		{name: "public with target arg", args: []string{"-p", "192.168.1.1"}},
		{name: "invalid ip", args: []string{"999.999.999.999"}},
		{name: "invalid cidr", args: []string{"192.168.1.1/33"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := runIpinfoCmd(t, tc.args...); err == nil {
				t.Fatalf("case %q expected error, got nil", tc.name)
			}
		})
	}
}
