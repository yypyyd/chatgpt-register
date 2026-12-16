package musereg

import (
	"strconv"
	"strings"
	"testing"
)

func TestGenEmailFormat(t *testing.T) {
	got := GenEmail("example.com")
	local, domain, ok := strings.Cut(got, "@")
	if !ok || domain != "example.com" {
		t.Fatalf("GenEmail 域名不对: %q", got)
	}
	if len(local) != 10 {
		t.Fatalf("前缀长度应为 10: %q", local)
	}
	if local[0] < 'a' || local[0] > 'z' {
		t.Fatalf("首字符应为小写字母: %q", local)
	}
	for _, c := range local[1:] {
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')) {
			t.Fatalf("后缀字符不合法: %q", local)
		}
	}
	if strings.Contains(GenEmail(""), "@") {
		t.Fatal("空域名不应带 @")
	}
	if !strings.HasSuffix(GenEmail("@example.com"), "@example.com") {
		t.Fatal("@ 前缀未去掉")
	}
}

func TestClassifyLanding(t *testing.T) {
	cases := []struct {
		url, body, want string
	}{
		{"https://muse.ai/xxx", "Join the waitlist and get notified", "waitlist"},
		{"https://muse.ai/xxx", "Muse isn't available in your country", "waitlist"},
		{"https://muse.ai/access/disclosure", "", "ready"},
		{"https://muse.ai/welcome", "Get started with Muse", "ready"},
		{"https://muse.ai/login", "Log in or create an account", "login"},
		{"https://muse.ai/login", "Enter your mobile number or email", "login"},
		{"https://muse.ai/other", "some random content", "unknown"},
		{"", "", "unknown"},
	}
	for _, c := range cases {
		state, _ := classifyLanding(c.url, c.body)
		if state != c.want {
			t.Errorf("classifyLanding(%q, %q) = %q, 期望 %q", c.url, c.body, state, c.want)
		}
	}
}

func TestBuildURL(t *testing.T) {
	got := buildURL("https://muse.ai/", "hk")
	if !strings.HasPrefix(got, "https://shifter.io/cn/web-proxy/browse?url=") {
		t.Fatalf("前缀不对: %s", got)
	}
	if !strings.Contains(got, "country=hk") {
		t.Fatalf("缺 country 参数: %s", got)
	}
	if strings.Contains(got, "https://muse.ai/") {
		t.Fatal("url 参数未编码:", got)
	}
	if !strings.Contains(got, "https%3A%2F%2Fmuse.ai%2F") {
		t.Fatalf("编码不符: %s", got)
	}
}

func TestIdentityRanges(t *testing.T) {
	for i := 0; i < 200; i++ {
		id := randIdentity()
		if _, ok := Months[id.Month]; !ok {
			t.Fatalf("月份非法: %q", id.Month)
		}
		if day, err := strconv.Atoi(id.Day); err != nil || day < 3 || day > 27 {
			t.Fatalf("日期越界: %q", id.Day)
		}
		if year, err := strconv.Atoi(id.Year); err != nil || year < 1988 || year > 2003 {
			t.Fatalf("年份越界: %q", id.Year)
		}
		if b := id.Birthday(); len(b) != 10 || b[4] != '-' || b[7] != '-' {
			t.Fatalf("生日格式: %q", b)
		}
	}
}

func TestMonthsCoverDecember(t *testing.T) {
	if len(Months) != 12 {
		t.Fatalf("Months 应有 12 个月: %d", len(Months))
	}
	if len(monthNames) != 12 {
		t.Fatalf("monthNames 应有 12 个月（原先漏了 December）: %d", len(monthNames))
	}
	if Months["December"] != "12" {
		t.Fatalf("December 编号错误: %q", Months["December"])
	}
	seenDec := false
	for i := 0; i < 5000; i++ {
		if randIdentity().Month == "December" {
			seenDec = true
			break
		}
	}
	if !seenDec {
		t.Fatal("随机身份 5000 次都没抽到 December")
	}
}

func TestClassifyRefusalText(t *testing.T) {
	cases := []struct {
		dialogs []string
		bodies  []string
		want    string
	}{
		{[]string{"出错了\n你目前无法创建新账户。"}, nil, "signup_refused"},
		{[]string{"出错了 你目前无法创建新账户。"}, nil, "signup_refused"},
		{nil, []string{"Sorry, you can't create a new account right now."}, "signup_refused"},
		{[]string{"Too many attempts. Try again later."}, nil, "signup_limited"},
		{[]string{"出错了\n操作过于频繁，请稍后重试。"}, nil, "signup_limited"},
		{[]string{"This email can't be used."}, nil, "email_rejected"},
		{[]string{"出错了 · 验证码不正确"}, nil, "code_wrong"},
		{[]string{"The code you entered is incorrect"}, nil, "code_wrong"},
		{[]string{"The connection could not be established. Select Reload."}, nil, "proxy_down"},
		{[]string{"出错了\n你目前无法新建账户。"}, nil, ""}, // 未收录说法不瞎判
		// 线上真实文案（2026-12-16 实测，弹窗标题 Something went wrong）
		{[]string{"Something went wrong\nYou aren't able to create an account based on the information you provided."}, nil, "signup_refused"},
		{nil, []string{"You aren't able to create an account based on the information you provided."}, "signup_refused"},
		{nil, []string{"You are not able to create an account at this time."}, "signup_refused"},
		{nil, []string{"Get started with Muse"}, ""},
		{nil, []string{"Log in or create an account"}, ""},
		{nil, []string{"Enter your code We sent a 6-digit code"}, ""},
		{nil, []string{"Contact support if you have questions"}, ""},
		{nil, []string{"Join the waitlist"}, ""},
	}
	for _, c := range cases {
		code, _, rule := classifyRefusalText(c.dialogs, c.bodies)
		got := ""
		if rule != nil {
			got = code
		}
		if got != c.want {
			t.Errorf("classifyRefusalText(dialogs=%q, bodies=%q) = %q, 期望 %q",
				c.dialogs, c.bodies, got, c.want)
		}
	}
}

func TestClassifyLandingRefused(t *testing.T) {
	state, _ := classifyLanding("https://muse.ai/", "出错了\n你目前无法创建新账户。")
	if state != "refused" {
		t.Fatalf("拒绝文案应判定为 refused，实际 %q", state)
	}
	// 普通登录页仍应是 login
	if s, _ := classifyLanding("https://muse.ai/", "Log in or create an account"); s != "login" {
		t.Fatalf("普通登录页被误判: %q", s)
	}
}

// TestClassifyLandingChinese 直连时若页面是中文（浏览器语言为 zh），落地判定不能失配。
func TestClassifyLandingChinese(t *testing.T) {
	cases := []struct{ url, body, want string }{
		{"https://muse.ai/", "登录或创建账户 手机号或邮箱", "login"},
		{"https://muse.ai/", "加入等候名单", "waitlist"},
		{"https://muse.ai/", "开始使用 Muse", "ready"},
	}
	for _, c := range cases {
		if got, _ := classifyLanding(c.url, c.body); got != c.want {
			t.Errorf("classifyLanding(%q, %q) = %q, 期望 %q", c.url, c.body, got, c.want)
		}
	}
}

// TestClassifyLandingWaitlist 等候名单页（中/英）必须判成 waitlist——不加入、换出口重试。
func TestClassifyLandingWaitlist(t *testing.T) {
	bodies := []string{
		"Join the waitlist for Muse Muse isn't available in your country or region yet. We'll let you know when it's available to you.",
		"你已加入等候名单 Muse 尚未在你的国家或地区开放。我们会在向你开放时通知你。已加入！",
		"Muse 尚未在你的国家或地区开放",
	}
	for _, b := range bodies {
		if st, _ := classifyLanding("https://muse.ai/access", b); st != "waitlist" {
			t.Errorf("classifyLanding(%q) = %q, 期望 waitlist", b[:24], st)
		}
	}
}

// TestWaitlistCountryPlan 等候名单换出口顺序：先同国换 2 次，再换别的国家。
func TestWaitlistCountryPlan(t *testing.T) {
	plan := waitlistCountryPlan("tw")
	if len(plan) < 5 || plan[0] != "tw" || plan[1] != "tw" {
		t.Fatalf("计划前两次应同国: %v", plan)
	}
	if plan[2] == "tw" {
		t.Fatalf("第三次应换别的国家: %v", plan)
	}
	if plan := waitlistCountryPlan(""); len(plan) == 0 || plan[0] == "" {
		t.Fatalf("空国家也应有计划: %v", plan)
	}
}

// TestClassifyLandingChallenge 账号已建但 Meta 要求"确认是真人"要单独识别成 challenge。
func TestClassifyLandingChallenge(t *testing.T) {
	cases := []string{
		"Confirm that you're human to use your profile",
		"Action needed on your Meta account",
		"Confirm that it's you — 30 days remaining",
	}
	for _, body := range cases {
		if st, _ := classifyLanding("https://muse.ai/access", body); st != "challenge" {
			t.Errorf("classifyLanding(%q) = %q, 期望 challenge", body, st)
		}
	}
	if st, _ := classifyLanding("https://muse.ai/", "Get started with Muse"); st != "ready" {
		t.Errorf("正常落地页被误判: %q", st)
	}
}

// TestNormalizeMonthDay 回读归一：中文页 "10月"、英文页 "October" 都要变成 "10"。
func TestNormalizeMonthDay(t *testing.T) {
	cases := map[string]string{
		"December": "12", "October": "10", "January": "1",
		"12月": "12", "10 月": "10", "3日": "3",
		"15": "15", "2001": "2001", "": "",
	}
	for in, want := range cases {
		if got := normalizeMonthDay(in); got != want {
			t.Errorf("normalizeMonthDay(%q) = %q, 期望 %q", in, got, want)
		}
	}
}

// TestChromeNetErrorCode 真实失败页（直连时住宅代理掉线）要能被识别出来换代理重试。
func TestChromeNetErrorCode(t *testing.T) {
	cases := []struct {
		body string
		want string
	}{
		{"This site can’t be reached\nThe webpage at https://auth.meta.com/aymh/redirect-cycle/ might be temporarily down\nERR_SOCKS_CONNECTION_FAILED", "ERR_SOCKS_CONNECTION_FAILED"},
		{"This site can't be reached ERR_PROXY_CONNECTION_FAILED", "ERR_PROXY_CONNECTION_FAILED"},
		{"err_connection_timed_out", "ERR_CONNECTION_TIMED_OUT"},
		{"Finish creating your account", ""},
		{"", ""},
	}
	for _, c := range cases {
		if got := chromeNetErrorCode(c.body); got != c.want {
			t.Errorf("chromeNetErrorCode(%q) = %q, 期望 %q", c.body, got, c.want)
		}
	}
}

// TestRiskyEgress 出口质量判断：移动运营商/机房要跳过，固网住宅运营商放行。
func TestRiskyEgress(t *testing.T) {
	risky := []string{
		"AS21928 T-Mobile USA, Inc.",
		"AS701 Verizon Wireless",
		"AS7018 AT&T Mobility LLC",
		"AS14618 Amazon.com, Inc.",
		"AS16509 Google LLC",
	}
	fine := []string{
		"AS701 Verizon Business",
		"AS11427 Charter Communications LLC",
		"AS7018 AT&T Enterprises, LLC",
		"AS4760 HKT Limited",
		"AS9381 HKBN Enterprise Solutions HK Limited",
		"",
	}
	for _, org := range risky {
		if !RiskyEgress(org) {
			t.Errorf("RiskyEgress(%q) 应为 true", org)
		}
	}
	for _, org := range fine {
		if RiskyEgress(org) {
			t.Errorf("RiskyEgress(%q) 应为 false", org)
		}
	}
}

func TestEffectiveDirect(t *testing.T) {
	if effectiveDirect(Input{Direct: true, Proxy: ""}) {
		t.Fatal("没有代理时不应视为直连（会暴露本机 IP）")
	}
	if effectiveDirect(Input{Direct: true, Proxy: "  "}) {
		t.Fatal("空白代理不应视为直连")
	}
	if !effectiveDirect(Input{Direct: true, Proxy: "socks5://1.2.3.4:1080"}) {
		t.Fatal("直连 + 代理应生效")
	}
	if effectiveDirect(Input{Direct: false, Proxy: "socks5://1.2.3.4:1080"}) {
		t.Fatal("未开直连时不应视为直连")
	}
}

func TestExitIPStore(t *testing.T) {
	store := NewMemoryExitIPStore()
	if store.Used("1.1.1.1") {
		t.Fatal("空存储不应判定已使用")
	}
	if err := store.Record(ExitIP{IP: "1.1.1.1", Mode: "direct"}); err != nil {
		t.Fatalf("记录失败: %v", err)
	}
	if !store.Used("1.1.1.1") {
		t.Fatal("记录后应判定已使用")
	}
	if store.Used("2.2.2.2") {
		t.Fatal("未记录的 IP 不应判定已使用")
	}
	if store.Count() != 1 {
		t.Fatalf("计数不对: %d", store.Count())
	}
}

// TestFrameHostProductionURLs 锁住线上真实 URL 形状（2026-12-16 实测）：
// Shifter 把 muse 内容放在 https://web.p.shifter.io/service/https://muse.ai/ 里，
// host 是 web.p.shifter.io，但路径里带着 muse.ai；顶层 Shifter 页的查询参数里也有
// muse.ai，绝不能被误判成 muse frame。
func TestFrameHostProductionURLs(t *testing.T) {
	cases := []struct {
		url      string
		wantHost string
		wantMuse bool
	}{
		{"https://web.p.shifter.io/service/https://muse.ai/", "muse.ai", true},
		{"https://web.p.shifter.io/service/https%3A%2F%2Fmuse.ai%2F", "muse.ai", true},
		{"https://muse.ai/", "muse.ai", true},
		{"https://muse.ai/access/disclosure", "muse.ai", true},
		{"https://shifter.io/cn/web-proxy/browse?url=https://muse.ai/&country=hk", "shifter.io", false},
		{"https://x-marketing.fbthirdpartypixel.com/tr/muse-ai/", "x-marketing.fbthirdpartypixel.com", false},
		{"https://web.p.shifter.io/index.html?parentOrigin=https://shifter.io", "web.p.shifter.io", false},
		{"", "", false},
	}
	for _, c := range cases {
		if got := frameHost(c.url); got != c.wantHost {
			t.Errorf("frameHost(%q) = %q, 期望 %q", c.url, got, c.wantHost)
		}
		if got := isMuseFrameURL(c.url); got != c.wantMuse {
			t.Errorf("isMuseFrameURL(%q) = %v, 期望 %v", c.url, got, c.wantMuse)
		}
	}
}
