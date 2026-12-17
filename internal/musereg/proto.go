package musereg

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"chatgpt-register/internal/proxyutil"

	utls "github.com/refraction-networking/utls"
	"golang.org/x/net/http2"
	"golang.org/x/net/proxy"
)

// 目录：Muse 全协议注册（不经浏览器）。
//
// 流程来自 2026-12-16/17 抓包（MUSE_NETLOG，成功轨迹 #55）：
//
//	GET  /                                    → datr 等 cookie
//	POST /api/auth/native/restart {}          → 201，下发 hatch_native_auth_csrf/temp/device/state
//	POST /api/auth/native/send-otp            → 201 {registration_state:"otp_sent",...}
//	POST /api/auth/native/confirm-otp         → 200 {registration_state:"completion_required",tos:{content_version}}
//	POST /api/auth/native/register-completion → 200 + Set-Cookie hatch_sess / __Host-hatch_one_tap；403 registrationBlocked=拒
//	GET  / (跟随跳转)                          → /access/disclosure|waitlist|verification 判落地
//	POST /api/hatch/accept-tos                → 200 {success:true}（disclosure 点 Continue）
//	POST /api/auth/check {} + GET /api/session → 验收激活（session=assigned 时响应会 Set-Cookie hatch_vml）
//	POST/GET /api/hatch/invite (+ redeem)      → 邀请码与兑码
//
// CSRF：X-Hatch-CSRF-Token = hatch_native_auth_csrf cookie 值第一个 "." 之前的部分。
// X-Hatch-Waterfall-Id 是整条流程共用的 uuid；X-Hatch-Caa-Reg-Entry-Point=login_home。
// 注意：native 接口带头，/api/auth/check、/api/hatch/accept-tos、invite 等不带 X-Hatch-* 头。

const (
	protoBaseName          = "https://muse.ai"
	protoUA                = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/159.0.0.0 Safari/537.36"
	protoTOSVersionDefault = "ntm_create_account:default_v1_meta_account_v3+docs_v2"
	protoDisclosureVersion = "HATCH_ROW_v0"
	protoDisclosureText    = "By continuing, you agree to the Muse Terms and Meta's AI Terms, which include important information about your rights and responsibilities. Learn more about Muse's approach to privacy in the Muse Privacy Policy."
	protoRefererHome       = "https://muse.ai/"
	protoRefererActivation = "https://muse.ai/?activation_view=setup"
)

// RegisterProto 是 Muse 注册的「全协议」版本：net/http + 自建 cookie jar + 住宅代理，走完
// 发码 → 验码 → 建号 → 落地 → accept-tos → 工作区激活验收 → 邀请 全链路，不启动浏览器。
// 只支持直连模式（必须带 Input.Proxy）；失败/拒绝语义与浏览器版一致（ErrProxyUnreachable /
// ErrIPReused / RefusalError / Landing=waitlist|challenge|unactivated）。
func RegisterProto(ctx context.Context, in Input) (*Result, error) {
	if strings.TrimSpace(in.Email) == "" {
		return nil, fmt.Errorf("缺少注册邮箱")
	}
	if !effectiveDirect(in) {
		return nil, fmt.Errorf("%w: 全协议模式需要渠道代理（直连 + Input.Proxy）", ErrProxyUnreachable)
	}
	if strings.TrimSpace(in.Country) == "" {
		in.Country = "jp"
	}
	ident := randIdentity()
	res := &Result{
		Country: in.Country, First: ident.First, Last: ident.Last,
		Birthday: ident.Birthday(), Mode: "proto",
	}
	f := &protoFlow{in: in, jar: newProtoJar(), waterfall: newUUID(), res: res, identity: ident, referer: protoRefererHome}
	logf(in, "本次账号: %s / %s %s / %s（出口 %s / 模式 proto）", in.Email, ident.First, ident.Last, ident.Birthday(), in.Country)

	rt, closeRT, terr := protoTransport(in.Proxy)
	if terr != nil {
		return nil, fmt.Errorf("%w: %v", ErrProxyUnreachable, terr)
	}
	defer closeRT()
	f.client = &http.Client{
		Transport: rt,
		Timeout:   60 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse // 手动跟跳转：要记录每跳的 Set-Cookie 与最终 URL
		},
	}

	// 0) 出口 IP 查重（直连代理）。拿不到就跳过（与浏览器版一致）。
	if in.ExitIPs != nil {
		if info, perr := ProbeProxy(in.Proxy, 15*time.Second); perr == nil && info != nil {
			if in.ExitIPs.Used(info.IP) {
				logf(in, "出口 IP %s 已被使用过（proto 模式）", info.IP)
				return nil, ErrIPReused
			}
			res.ExitIP, res.ExitCity, res.ExitOrg = info.IP, info.City, info.Org
			_ = in.ExitIPs.Record(ExitIP{IP: info.IP, Country: info.Country, City: info.City, Org: info.Org, Mode: "proto"})
			logf(in, "出口 IP: %s / %s / %s（proto，未使用过）", info.IP, info.City, info.Org)
		} else {
			logf(in, "拿不到出口 IP（%v），跳过查重", perr)
		}
	}

	// 1) 打开首页：拿 datr 等 cookie，同时确认代理可用。
	finalURL, status, _, err := f.getPage(ctx, "/")
	if err != nil {
		return nil, err
	}
	logf(in, "首页就绪（HTTP %d，落地 %s）", status, trimFields(finalURL))
	// 落地页 JS 会写入 wd/dpr/theme 三个非鉴权 cookie（抓包：send-otp 起就带着它们）；
	// 协议版不会跑 JS，这里按抓包值补上，尽量贴近真实浏览器。
	themeVal := url.QueryEscape(fmt.Sprintf(`{"macPromo":{"shown":1,"lastShownDay":"%s","downloaded":false}}`, time.Now().Format("2006-01-02")))
	f.jar.ensure("wd", "929x917", ".muse.ai", "/")
	f.jar.ensure("dpr", "1", ".muse.ai", "/")
	f.jar.ensure("theme", themeVal, ".muse.ai", "/")
	humanPause(ctx, 800, 2200)
	_, _, _, _ = f.getJSON(ctx, "/api/consent/status")

	// 2) restart：拿 CSRF（cookie hatch_native_auth_csrf = <token>.<sig>，header 只发 token 段）。
	st, jr, raw, err := f.postJSON(ctx, "/api/auth/native/restart", map[string]any{}, f.nativeHeaders())
	if err != nil {
		return nil, err
	}
	if st >= 400 {
		return nil, fmt.Errorf("restart 失败 HTTP %d: %s", st, clipStr(trimFields(string(raw)), 160))
	}
	f.csrf = f.jar.csrfToken()
	if f.csrf == "" {
		if s, _ := jr["csrf_token"].(string); s != "" {
			f.csrf = s
		}
	}
	if f.csrf == "" {
		return nil, fmt.Errorf("restart 没拿到 CSRF（HTTP %d）: %s", st, clipStr(trimFields(string(raw)), 160))
	}
	logf(in, "restart HTTP %d，CSRF 已就绪", st)
	humanPause(ctx, 1300, 2600)
	// 登录页加载时还会调一次 login-options（passkey 探测，无副作用）；照做以贴近浏览器行为。
	if lst, _, _, lerr := f.postJSON(ctx, "/api/auth/native/login-options", map[string]any{}, f.nativeHeaders()); lerr != nil {
		logf(in, "login-options 请求失败（忽略）: %v", lerr)
	} else {
		logf(in, "login-options HTTP %d", lst)
	}
	// 首页加载后浏览器上报「页面展示 / 输入框聚焦」漏斗事件，然后用户敲邮箱 → 点 Continue。
	// 抓包（成功轨迹）：restart 后 ~1.7s 发 page_shown+focus；~5s 后发 continue_clicked，与 send-otp 同时。
	f.caa(ctx,
		caaLoginEvent("contactpoint_page_shown", "contactpoint_page_interaction", "login_manual", "contactpoint", map[string]any{"is_native": "1"}),
		caaLoginEvent("contactpoint_focus", "contactpoint_page_interaction", "login_manual", "contactpoint", map[string]any{"is_native": "1"}),
	)
	humanPause(ctx, 3200, 6500)
	contClicked := caaLoginEvent("contactpoint_continue_clicked", "contactpoint_page_interaction", "login_manual", "contactpoint", map[string]any{"is_native": "1"})
	contClicked["contact_point_type"] = "EMAIL_ADDRESS"
	f.caa(ctx, contClicked)
	humanPause(ctx, 300, 900)

	// 3) send-otp：发验证码邮件。
	st, jr, raw, err = f.postJSON(ctx, "/api/auth/native/send-otp", map[string]any{
		"contact_point": in.Email, "region": "US",
	}, f.nativeHeaders())
	if err != nil {
		return nil, err
	}
	if st >= 400 {
		return nil, protoRefusal(st, jr, string(raw), "send-otp")
	}
	logf(in, "send-otp HTTP %d：%s", st, clipStr(trimFields(string(raw)), 160))
	humanPause(ctx, 1500, 3000)
	f.caa(ctx,
		caaLoginEvent("password_saving_start", "impression", "ntm", "otp", map[string]any{"is_native": "1", "is_checked": "1"}),
		caaRegState("registration_start", "contactpoint", true, map[string]any{"is_native": "1", "flow_source": "server"}),
		caaConfirmState("confirmation_start"),
	)

	// 4) 收码（沿用 producer 注入的邮箱收码回调）。
	if in.WaitCode == nil {
		return nil, fmt.Errorf("缺少收码回调")
	}
	code, cerr := in.WaitCode(ctx)
	if cerr != nil || strings.TrimSpace(code) == "" {
		return nil, fmt.Errorf("没收到验证码: %v", cerr)
	}
	res.Code = strings.TrimSpace(code)
	logf(in, "已收到验证码 %s", res.Code)
	// FB 像素脚本（页面 JS）会给浏览器写 _fbp=fb.1.<毫秒>.<10位随机>；浏览器从 confirm-otp 起就带着它。
	// 协议版不跑 JS，这里补一个同格式的随机值（= 全新浏览器的新 fbp）。
	{
		var fb [4]byte
		_, _ = rand.Read(fb[:])
		v := uint32(fb[0])<<24 | uint32(fb[1])<<16 | uint32(fb[2])<<8 | uint32(fb[3])
		f.jar.ensure("_fbp", fmt.Sprintf("fb.1.%d.%d", time.Now().UnixMilli(), 1000000000+int(uint64(v)%9000000000)), ".muse.ai", "/")
	}

	// 5) confirm-otp：验码。返回 registration_state=completion_required 与 tos.content_version。
	f.caa(ctx, caaConfirmState("confirmation_next"))
	st, jr, raw, err = f.postJSON(ctx, "/api/auth/native/confirm-otp", map[string]any{
		"otp_code":                        res.Code,
		"remember_device":                 true,
		"supports_muse_link_transparency": true,
		"security_key_related_origins":    true,
	}, f.nativeHeaders())
	if err != nil {
		return nil, err
	}
	if st >= 400 {
		return nil, protoRefusal(st, jr, string(raw), "confirm-otp")
	}
	tosVersion := protoTOSVersionDefault
	if tos, ok := jr["tos"].(map[string]any); ok {
		if v, _ := tos["content_version"].(string); v != "" {
			tosVersion = v
		}
	}
	regState, _ := jr["registration_state"].(string)
	logf(in, "confirm-otp HTTP %d（%s，tos=%s）", st, regState, tosVersion)
	if regState != "completion_required" {
		// 老号/选择账号等非建号状态：打印响应体（截断）便于适配。
		logf(in, "confirm-otp 响应: %s", clipStr(trimFields(string(raw)), 700))
	}
	var html string
	token := ""
	if ams, ok := jr["auth_meta_session"].(map[string]any); ok {
		token, _ = ams["frl_access_token"].(string)
	}
	switch {
	case regState == "account_selection_required":
		// 该邮箱已有 Meta 账号（老号重登 / 补激活）：Meta 返回 accounts 列表，对应浏览器里的
		// 「Continue with your Meta Account」选择页。选第一个账号 → POST select-account
		// → 跟返回的跳转 URL（OIDC）→ 落地。之后与老号重登一致（disclosure / verification / …）。
		accID := protoFirstAccountID(jr)
		if accID == "" {
			return nil, fmt.Errorf("老邮箱需要选择已有 Meta 账号，但响应里没有 accounts: %s", clipStr(trimFields(string(raw)), 200))
		}
		logf(in, "该邮箱已有 Meta 账号（account_selection_required）→ 选账号 %s 走重登/补激活", accID)
		sst, sjr, sraw, serr := f.postJSON(ctx, "/api/auth/native/select-account", map[string]any{"account_id": accID}, f.nativeHeaders())
		if serr != nil {
			return nil, serr
		}
		if sst >= 400 {
			return nil, protoRefusal(sst, sjr, string(sraw), "select-account")
		}
		redirURL, _ := sjr["url"].(string)
		logf(in, "select-account 响应: %s", clipStr(trimFields(string(sraw)), 260))
		if redirURL == "" {
			// 另一种响应形态（与 register-completion 成功同形）：{"redirect_to":"/","auth_meta_session":{…}}
			// → 用返回的 frl_access_token 走 OIDC bootstrap → 落地。
			if ams, ok := sjr["auth_meta_session"].(map[string]any); ok {
				token, _ = ams["frl_access_token"].(string)
			}
			if token == "" {
				return nil, fmt.Errorf("select-account 既没跳转也没返回会话（HTTP %d）: %s", sst, clipStr(trimFields(string(sraw)), 200))
			}
			fu, st2, h2, lerr := f.landViaToken(ctx, token)
			if lerr != nil {
				return nil, lerr
			}
			finalURL, status, html = fu, st2, h2
			logf(in, "老号重登完成（落地 %s）", trimFields(fu))
			break
		}
		logf(in, "select-account HTTP %d，跟跳转 %s…", sst, clipStr(redirURL, 80))
		fu, st2, h2, ferr := f.getPageAbs(ctx, redirURL)
		if ferr != nil {
			return nil, ferr
		}
		finalURL, status, html = fu, st2, h2
		logf(in, "老号重登跳转完成（HTTP %d，落地 %s）", st2, trimFields(fu))
	case regState == "" || regState == "completion_required":
		if token != "" && regState == "" {
			// 老号（has_muse_account=true）：验证码后直接返回登录完成（redirect_to + auth_meta_session），
			// 与建号成功同形 → 走 OIDC bootstrap → 落地（不再走 register-completion）。
			logf(in, "该邮箱已有 Meta 账号，验证码直接登录完成 → 走 OIDC bootstrap")
			fu, st2, h2, lerr := f.landViaToken(ctx, token)
			if lerr != nil {
				return nil, lerr
			}
			finalURL, status, html = fu, st2, h2
			break
		}
		fu, st2, h2, cerr := f.completeAndLand(ctx, jr, tosVersion)
		if cerr != nil {
			return nil, cerr
		}
		finalURL, status, html = fu, st2, h2
	default:
		return nil, fmt.Errorf("未识别的 confirm-otp 状态: %s（%s）", regState, clipStr(trimFields(string(raw)), 200))
	}
	_ = status
	landing, ltxt := protoLanding(finalURL, html)
	res.Landing = landing
	res.PageText = clipStr(ltxt, 80)
	switch landing {
	case "ready":
		f.referer = protoBaseName + "/access/disclosure"
		// 落地页加载时浏览器还会调这两个（登记设备/检查准入），失败不致命。
		_, _, _, _ = f.postJSON(ctx, "/api/auth/save-account", nil, nil)
		_, _, _, _ = f.postJSON(ctx, "/api/auth/check", nil, nil)
		logf(in, "已落地: ready（%s）", clipStr(ltxt, 60))
	case "waitlist":
		logf(in, "已落地: waitlist（%s）", clipStr(ltxt, 60))
	case "challenge":
		logf(in, "已落地: challenge（%s）", clipStr(ltxt, 60))
	default:
		logf(in, "已落地: %s（%s）", landing, clipStr(ltxt, 60))
	}
	if landing != "ready" {
		f.fillSession()
		return res, nil
	}
	humanPause(ctx, 1500, 3500)

	// 8) 点 disclosure 的 Continue：POST /api/hatch/accept-tos。
	st, _, raw, err = f.postJSON(ctx, "/api/hatch/accept-tos", map[string]any{
		"saw_meta_ai_tos":          false,
		"client_request_timestamp": strconv.FormatInt(time.Now().Unix(), 10),
		"entry_point":              "web_onboarding_flow",
		"nux_type":                 "ROW",
		"disclosure_version":       protoDisclosureVersion,
		"disclosure_text":          protoDisclosureText,
	}, nil)
	if err != nil {
		return nil, err
	}
	if st >= 400 {
		rtxt := trimFields(string(raw))
		logf(in, "accept-tos HTTP %d: %s", st, clipStr(rtxt, 260))
		// checkpointRequired：账号被 Meta 要求做安全验证（"This account must complete a security
		// checkpoint on the web."，需人工在网页完成）→ 继续轮询激活永远过不了，立刻按 challenge 类结束
		// （不导出；producer 对这类 note 不再自动重试）。
		if strings.Contains(strings.ToLower(rtxt), "checkpointrequired") {
			res.Landing = "checkpoint"
			res.PageText = "checkpointRequired: " + clipStr(rtxt, 160)
			res.ActivationDetail = "checkpointRequired"
			logf(in, "账号被 Meta 要求安全验证（checkpointRequired），不等激活，按 challenge 类失败记录")
			f.fillSession()
			return res, nil
		}
	} else {
		logf(in, "accept-tos HTTP %d（已接受条款，等待工作区激活）", st)
	}
	f.referer = protoRefererActivation
	// 浏览器 accept-tos 后会打开 /?activation_view=setup（工作区设置页），随后 VM 分配、/api/session 变 assigned。
	humanPause(ctx, 1500, 3500)
	if _, _, _, aerr := f.getPage(ctx, "/?activation_view=setup"); aerr != nil {
		logf(in, "打开 activation_view=setup 失败（忽略）: %v", aerr)
	}
	humanPause(ctx, 6000, 11000)

	// 9) 工作区激活：轮询 auth/check（200 且 ok:true）与 session（status:"assigned" + vm_id）。
	activated, detail := f.waitActivation(ctx)
	res.Activated = activated
	res.ActivationDetail = detail
	if !activated {
		res.Landing = "unactivated"
		res.PageText = clipStr(detail, 80)
		f.fillSession()
		return res, nil
	}

	// 10) 邀请：揭示自己的邀请码；有推荐码且未兑过就兑换（双方各 +1B token）。
	f.setupInviteHTTP(ctx)

	// 11) 会话快照 + AuthJSON。
	f.fillSession()
	res.AuthJSON = f.authJSON()
	return res, nil
}

// protoFlow 是一次全协议注册的现场。
type protoFlow struct {
	in        Input
	jar       *protoJar
	client    *http.Client
	csrf      string
	waterfall string
	referer   string
	res       *Result
	identity  identity
}

func (f *protoFlow) log(format string, args ...any) { logf(f.in, format, args...) }

// nativeHeaders 是 /api/auth/native/* 所需的 CSRF / 瀑布 / 入口头。
func (f *protoFlow) nativeHeaders() map[string]string {
	return map[string]string{
		"X-Hatch-CSRF-Token":          f.csrf,
		"X-Hatch-Waterfall-Id":        f.waterfall,
		"X-Hatch-Caa-Reg-Entry-Point": "login_home",
	}
}

// do 发一次请求：带浏览器公共头 + cookie jar，不自动跟跳转。
func (f *protoFlow) do(ctx context.Context, method, path string, body any, extra map[string]string) (int, []byte, error) {
	u := protoBaseName + path
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rdr = strings.NewReader(string(b))
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rdr)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("User-Agent", protoUA)
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	// 浏览器 fetch 实际发送的头（实测抓包）：服务端对 restart 等接口做 Origin/same-origin 校验，
	// 缺了会 403 {"error":"Forbidden"}。
	req.Header.Set("sec-ch-prefers-color-scheme", "light")
	req.Header.Set("sec-ch-ua", `"Google Chrome";v="159", "Not/A)Brand";v="8", "Chromium";v="159"`)
	req.Header.Set("sec-ch-ua-mobile", "?0")
	req.Header.Set("sec-ch-ua-platform", `"Windows"`)
	req.Header.Set("sec-fetch-dest", "empty")
	req.Header.Set("sec-fetch-mode", "cors")
	req.Header.Set("sec-fetch-site", "same-origin")
	req.Header.Set("priority", "u=1, i")
	req.Header.Set("cache-control", "no-cache")
	req.Header.Set("pragma", "no-cache")
	if method != http.MethodGet {
		req.Header.Set("Origin", protoBaseName)
	}
	req.Header.Set("Referer", f.referer)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range extra {
		if v != "" {
			req.Header.Set(k, v)
		}
	}
	if ck := f.jar.header(req.URL); ck != "" {
		req.Header.Set("Cookie", ck)
	}
	resp, err := f.client.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("%w: %s %s: %v", ErrProxyUnreachable, method, path, err)
	}
	defer resp.Body.Close()
	f.jar.store(resp, req.URL)
	data, rerr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if rerr != nil {
		return resp.StatusCode, nil, fmt.Errorf("%w: 读取响应失败: %v", ErrProxyUnreachable, rerr)
	}
	return resp.StatusCode, data, nil
}

var protoRedirects = map[int]bool{301: true, 302: true, 303: true, 307: true, 308: true}

// getPage 发 GET 并手动跟随跳转（记录每跳的 Set-Cookie），返回最终 URL / 状态 / 正文。
func (f *protoFlow) getPage(ctx context.Context, path string) (string, int, string, error) {
	return f.getPageAbs(ctx, protoBaseName+path)
}

// getPageAbs 请求绝对地址并手动跟跳转（最多 8 跳）。
func (f *protoFlow) getPageAbs(ctx context.Context, abs string) (string, int, string, error) {
	cur := abs
	for hop := 0; hop < 8; hop++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, cur, nil)
		if err != nil {
			return "", 0, "", err
		}
		f.applyCommonHeaders(req)
		if ck := f.jar.header(req.URL); ck != "" {
			req.Header.Set("Cookie", ck)
		}
		resp, derr := f.client.Do(req)
		if derr != nil {
			return "", 0, "", fmt.Errorf("%w: GET %s: %v", ErrProxyUnreachable, cur, derr)
		}
		f.jar.store(resp, req.URL)
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		resp.Body.Close()
		if protoRedirects[resp.StatusCode] {
			loc := strings.TrimSpace(resp.Header.Get("Location"))
			if loc == "" {
				return cur, resp.StatusCode, string(data), nil
			}
			next, nerr := req.URL.Parse(loc)
			if nerr != nil {
				return "", 0, "", fmt.Errorf("跳转地址无法解析: %q", loc)
			}
			cur = next.String()
			continue
		}
		return cur, resp.StatusCode, string(data), nil
	}
	return "", 0, "", fmt.Errorf("跳转次数过多")
}

// completeAndLand 是新号在 confirm-otp（completion_required）之后的收尾：
// 报 birthday/create_attempt 漏斗事件 → register-completion 建号 → 报 login_success/create_success →
// OIDC bootstrap 建立 Meta 会话 → 跟随跳转拿到落地页（/access/disclosure 等）。
func (f *protoFlow) completeAndLand(ctx context.Context, jr map[string]any, tosVersion string) (string, int, string, error) {
	in := f.in
	res := f.res
	// 确认验证码后：浏览器先报 confirmation_success + birthday_start，再填完生日（birthday_next）
	// 并点确认（create_attempt），才发 register-completion；总间隔约 10~14 秒（抓包实测）。
	humanPause(ctx, 4000, 6500)
	f.caa(ctx,
		caaConfirmState("confirmation_success"),
		caaRegState("birthday_start", "birthday", false, map[string]any{"is_native": "1"}),
	)
	humanPause(ctx, 4500, 7500)
	f.caa(ctx,
		caaRegState("birthday_next", "birthday", false, map[string]any{"is_native": "1"}),
		caaRegState("create_attempt", "account_creation", true, map[string]any{"is_native": "1"}),
	)

	// 6) register-completion：建号。200 会 Set-Cookie hatch_sess / __Host-hatch_one_tap；
	//    403 返回 {"type":"registrationBlocked",...} 就是风控拒绝。
	st, jr2, raw, err := f.postJSON(ctx, "/api/auth/native/register-completion", map[string]any{
		"date_of_birth":       res.Birthday,
		"first_name":          res.First,
		"last_name":           res.Last,
		"tos_content_version": tosVersion,
		"remember_device":     true,
	}, f.nativeHeaders())
	if err != nil {
		return "", 0, "", err
	}
	if st >= 400 {
		return "", 0, "", protoRefusal(st, jr2, string(raw), "register-completion")
	}
	logf(in, "register-completion HTTP %d：建号成功（hatch_sess 已下发）", st)
	// 建号成功后浏览器上报 login_success / password_saving_opt_in / create_success（带用户 id）。
	loginID := ""
	if ams, ok := jr2["auth_meta_session"].(map[string]any); ok {
		loginID, _ = ams["frl_account_id"].(string)
	}
	humanPause(ctx, 3000, 5000)
	loginSuccess := caaLoginEvent("login_success", "login_success", "ntm", "tos", map[string]any{
		"is_native": "1", "login_source": "Registration", "login_credential_type": "new_account", "is_2fa": "false",
	})
	if loginID != "" {
		loginSuccess["logged_in_identifier"] = loginID
	}
	createSuccess := caaRegState("create_success", "account_creation", true, map[string]any{"is_native": "1"})
	if loginID != "" {
		createSuccess["created_user_id"] = loginID
	}
	f.caa(ctx,
		loginSuccess,
		caaLoginEvent("password_saving_opt_in", "interaction", "ntm", "otp", map[string]any{"is_native": "1"}),
		createSuccess,
	)
	humanPause(ctx, 1200, 2600)

	// 7) OIDC bootstrap：浏览器建号后 POST auth.meta.com/hatch/session/bootstrap/（frl_access_token）
	//    → 302 /oidc/callback?code= → 302 muse.ai/ → 307 /access/disclosure。这一步建立 Meta 会话；
	//    后续工作区 VM 分配依赖它（实测跳过时 auth/check 已 200 但 /api/session 一直 status=none）。
	//    跳转链终点就是落地页（/access/disclosure|waitlist|verification）。
	token := ""
	if ams, ok := jr2["auth_meta_session"].(map[string]any); ok {
		token, _ = ams["frl_access_token"].(string)
	}
	return f.landViaToken(ctx, token)
}

// landViaToken 用 frl_access_token 走 OIDC bootstrap 建立 Meta 会话并拿到落地页；
// 失败/无 token 时回退直接打开首页跟随跳转（/access/disclosure|waitlist|verification）。
func (f *protoFlow) landViaToken(ctx context.Context, token string) (string, int, string, error) {
	if token != "" {
		fu, st2, h2, berr := f.oauthBootstrap(ctx, token)
		if berr == nil && st2 < 400 {
			f.log("OIDC bootstrap HTTP %d（Meta 会话已建立，落地 %s）", st2, trimFields(fu))
			return fu, st2, h2, nil
		}
		if berr != nil {
			f.log("OIDC bootstrap 失败（回退直接打开首页）: %v", berr)
		} else {
			f.log("OIDC bootstrap HTTP %d（%s），回退直接打开首页", st2, clipStr(trimFields(htmlText(h2)), 120))
		}
	}
	fu, st2, h2, gerr := f.getPage(ctx, "/")
	if gerr != nil {
		return "", 0, "", gerr
	}
	return fu, st2, h2, nil
}

// protoFirstAccountID 从 confirm-otp 的 account_selection_required 响应里取第一个 account_id。
func protoFirstAccountID(jr map[string]any) string {
	accs, _ := jr["accounts"].([]any)
	for _, a := range accs {
		if m, ok := a.(map[string]any); ok {
			if id, _ := m["account_id"].(string); id != "" {
				return id
			}
		}
	}
	return ""
}

// oauthBootstrap 复刻浏览器建号后的 OIDC 链：
//
//	POST https://auth.meta.com/hatch/session/bootstrap/  (form: frl_access_token=…, Origin: https://muse.ai)
//	→ 302 auth.meta.com/oidc/callback/?code=… → 302 muse.ai/ → 307 /access/disclosure → 200。
//
// 返回最终 URL / 状态 / 正文（落地页）。Meta 会话建立与否影响后续工作区 VM 分配。
func (f *protoFlow) oauthBootstrap(ctx context.Context, token string) (string, int, string, error) {
	curURL := "https://auth.meta.com/hatch/session/bootstrap/"
	method := http.MethodPost
	var body io.Reader = strings.NewReader("frl_access_token=" + url.QueryEscape(token))
	contentType := "application/x-www-form-urlencoded"
	for hop := 0; hop < 12; hop++ {
		req, err := http.NewRequestWithContext(ctx, method, curURL, body)
		if err != nil {
			return "", 0, "", err
		}
		req.Header.Set("User-Agent", protoUA)
		req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,image/apng,*/*;q=0.8")
		req.Header.Set("Accept-Language", "en-US,en;q=0.9")
		req.Header.Set("sec-ch-ua", `"Google Chrome";v="159", "Not/A)Brand";v="8", "Chromium";v="159"`)
		req.Header.Set("sec-ch-ua-mobile", "?0")
		req.Header.Set("sec-ch-ua-platform", `"Windows"`)
		req.Header.Set("Upgrade-Insecure-Requests", "1")
		// 浏览器表单导航（Document）实际带的头；auth.meta.com 可能校验 sec-fetch-*。
		req.Header.Set("sec-fetch-dest", "document")
		req.Header.Set("sec-fetch-mode", "navigate")
		req.Header.Set("sec-fetch-site", "cross-site")
		req.Header.Set("cache-control", "max-age=0")
		req.Header.Set("priority", "u=0, i")
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		if method != http.MethodGet {
			req.Header.Set("Origin", protoBaseName)
			req.Header.Set("Referer", protoBaseName+"/")
		}
		if ck := f.jar.header(req.URL); ck != "" {
			req.Header.Set("Cookie", ck)
		}
		resp, derr := f.client.Do(req)
		if derr != nil {
			return "", 0, "", fmt.Errorf("%w: %s %s: %v", ErrProxyUnreachable, method, curURL, derr)
		}
		f.jar.store(resp, req.URL)
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
		resp.Body.Close()
		if protoRedirects[resp.StatusCode] {
			loc := strings.TrimSpace(resp.Header.Get("Location"))
			if loc == "" {
				return curURL, resp.StatusCode, string(data), nil
			}
			next, nerr := req.URL.Parse(loc)
			if nerr != nil {
				return "", 0, "", fmt.Errorf("OIDC 跳转地址无法解析: %q", loc)
			}
			curURL = next.String()
			method = http.MethodGet
			body = nil
			contentType = ""
			continue
		}
		return curURL, resp.StatusCode, string(data), nil
	}
	return "", 0, "", fmt.Errorf("OIDC 跳转次数过多")
}

// applyCommonHeaders 给 GET 请求加浏览器公共头。
func (f *protoFlow) applyCommonHeaders(req *http.Request) {
	req.Header.Set("User-Agent", protoUA)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	req.Header.Set("sec-ch-ua", `"Google Chrome";v="159", "Not/A)Brand";v="8", "Chromium";v="159"`)
	req.Header.Set("sec-ch-ua-mobile", "?0")
	req.Header.Set("sec-ch-ua-platform", `"Windows"`)
}

// postJSON 发 JSON POST（body=nil 表示无 body），返回状态码、解析后的 JSON（可能为 nil）与原始文本。
func (f *protoFlow) postJSON(ctx context.Context, path string, body any, extra map[string]string) (int, map[string]any, []byte, error) {
	st, raw, err := f.do(ctx, http.MethodPost, path, body, extra)
	if err != nil {
		return 0, nil, nil, err
	}
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return st, m, raw, nil
}

// getJSON 发 GET 并解析 JSON。
func (f *protoFlow) getJSON(ctx context.Context, path string) (int, map[string]any, []byte, error) {
	st, raw, err := f.do(ctx, http.MethodGet, path, nil, nil)
	if err != nil {
		return 0, nil, nil, err
	}
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return st, m, raw, nil
}

// waitActivation 轮询激活验收：auth/check 200+ok:true 且 /api/session status:"assigned"。
func (f *protoFlow) waitActivation(ctx context.Context) (bool, string) {
	deadline := time.Now().Add(activationTimeout)
	lastLog := time.Time{}
	lastDetail := "auth/check 未通过"
	lastStatus := 0
	for time.Now().Before(deadline) && ctx.Err() == nil {
		st1, j1, raw1, err1 := f.postJSON(ctx, "/api/auth/check", map[string]any{}, nil)
		checkOK := false
		if j1 != nil {
			checkOK, _ = j1["ok"].(bool)
		}
		st2, j2, _, err2 := f.getJSON(ctx, "/api/session")
		sessStatus, vmID := "", ""
		if j2 != nil {
			sessStatus, _ = j2["status"].(string)
			vmID, _ = j2["vm_id"].(string)
		}
		lastStatus = st1
		if err1 != nil || err2 != nil {
			e := err1
			if e == nil {
				e = err2
			}
			lastDetail = "probe err: " + clipStr(e.Error(), 120)
		} else {
			lastDetail = fmt.Sprintf("auth/check=%d ok=%v | session=%d status=%s vm=%s", st1, checkOK, st2, sessStatus, vmID)
		}
		if err1 == nil && err2 == nil && st1 == 200 && checkOK && st2 == 200 && sessStatus == "assigned" {
			f.log("工作区激活验收通过：auth/check 200 ok=true；session status=assigned vm=%s", vmID)
			return true, lastDetail
		}
		// auth/check 403 通常是「还没激活」（hatchAdmissionInvalidated，reason=activation），继续等；
		// 但如果是 checkpoint 或其它非 activation 原因，永远不会通过 → 立刻结束，别空等到超时。
		if err1 == nil && st1 == 403 {
			reason := ""
			if j1 != nil {
				reason, _ = j1["reason"].(string)
			}
			lowRaw := strings.ToLower(string(raw1))
			if strings.Contains(lowRaw, "checkpoint") || (reason != "" && !strings.EqualFold(reason, "activation")) {
				detail := "auth/check 403: " + clipStr(trimFields(string(raw1)), 160)
				f.log("工作区激活中止：%s", detail)
				return false, detail
			}
		}
		if time.Since(lastLog) > 10*time.Second {
			lastLog = time.Now()
			f.log("等待工作区激活… %s", lastDetail)
		}
		sleepCtx(ctx, 3*time.Second)
	}
	if ctx.Err() != nil {
		f.log("工作区激活被取消/中断（auth/check=%d）: %s", lastStatus, lastDetail)
		return false, lastDetail
	}
	f.log("工作区激活超时（%v）: %s", activationTimeout, lastDetail)
	return false, lastDetail
}

// setupInviteHTTP 协议版邀请处理：POST/GET /api/hatch/invite 取自己的码；有推荐码且未兑过就兑换。
func (f *protoFlow) setupInviteHTTP(ctx context.Context) {
	_, _, _, _ = f.postJSON(ctx, "/api/hatch/invite", nil, nil)
	_, inv, _, err := f.getJSON(ctx, "/api/hatch/invite")
	if err != nil || inv == nil {
		f.log("邀请：读取邀请信息失败，跳过")
		return
	}
	applyInviteToResult(f.res, inv)
	f.log("邀请：自己的邀请码 %q（名额 %d/%d 已用）| 已兑过=%v",
		f.res.InviteCode, f.res.InviteUseCount, f.res.InviteMaxUses, f.res.InviteRedeemed)

	refCode := strings.TrimSpace(f.in.ReferrerCode)
	if refCode == "" {
		f.res.InviteDetail = "no-referrer"
		return
	}
	if f.res.InviteRedeemed {
		f.log("邀请：本号已兑过邀请码，跳过兑换")
		f.res.InviteDetail = "already-redeemed"
		return
	}
	if strings.EqualFold(refCode, f.res.InviteCode) {
		f.log("邀请：推荐码与自己的邀请码相同，跳过兑换")
		f.res.InviteDetail = "same-code"
		return
	}
	f.log("邀请：兑换推荐码 %s（推荐人 %s）", refCode, f.in.ReferrerEmail)
	st, jr, raw, err := f.postJSON(ctx, "/api/hatch/invite-code/redeem", map[string]any{
		"code": refCode, "supportsRedemptionStatus": true,
	}, nil)
	detail := ""
	if err != nil {
		detail = "redeem err: " + clipStr(err.Error(), 120)
	} else {
		detail = fmt.Sprintf("%d %s", st, clipStr(trimFields(string(raw)), 120))
	}
	f.log("邀请：兑换返回 %s", detail)
	f.res.InviteDetail = detail
	if st == 200 {
		ok := false
		if jr != nil {
			ok, _ = jr["success"].(bool)
		}
		if ok {
			if _, inv2, _, ierr := f.getJSON(ctx, "/api/hatch/invite"); ierr == nil && inv2 != nil {
				applyInviteToResult(f.res, inv2)
				if f.res.InviteRedeemed {
					f.res.ReferredBy = f.in.ReferrerEmail
					f.log("邀请：兑换成功（has_redeemed_invite_code=true），推荐人 %s 与本号各 +1B token", f.in.ReferrerEmail)
				} else {
					f.log("邀请：回读仍未显示已兑换（has_redeemed_invite_code=false）")
				}
			}
		}
	}
}

// applyInviteToResult 把 /api/hatch/invite 的 JSON 写进 Result。
func applyInviteToResult(res *Result, inv map[string]any) {
	if inv == nil {
		return
	}
	if s, ok := inv["code"].(string); ok && s != "" {
		res.InviteCode = s
	}
	if s, ok := inv["invite_link"].(string); ok && s != "" {
		res.InviteLink = s
	}
	if v, ok := inv["max_uses"].(float64); ok {
		res.InviteMaxUses = int(v)
	}
	if v, ok := inv["use_count"].(float64); ok {
		res.InviteUseCount = int(v)
	}
	if b, ok := inv["has_redeemed_invite_code"].(bool); ok {
		res.InviteRedeemed = b
	}
}

// authJSON 打包注册结果（与浏览器版字段一致）。
func (f *protoFlow) authJSON() map[string]any {
	res := f.res
	return map[string]any{
		"email": f.in.Email, "first": res.First, "last": res.Last,
		"birthday": res.Birthday, "code": res.Code, "country": res.Country,
		"landing": res.Landing, "page": res.PageText, "mode": res.Mode,
		"exit_ip": res.ExitIP, "exit_city": res.ExitCity, "exit_org": res.ExitOrg,
		"ts": time.Now().Format("2006-01-02 15:04:05"),
	}
}

// fillSession 从 cookie jar 导出会话快照（Cookie-Editor 兼容格式；只留 muse.ai / .muse.ai 域）。
func (f *protoFlow) fillSession() {
	// 浏览器里 wd/dpr 是 JS 写入的（非 httpOnly、非鉴权）；协议版补上，保持指纹一致。
	f.jar.ensure("wd", "1920x1080", ".muse.ai", "/")
	f.jar.ensure("dpr", "1", ".muse.ai", "/")
	entries := f.jar.exportEntries()
	parts := make([]string, 0, len(entries))
	have := map[string]bool{}
	for _, e := range entries {
		name, _ := e["name"].(string)
		val, _ := e["value"].(string)
		have[name] = true
		if strings.TrimSpace(name) != "" {
			parts = append(parts, name+"="+val)
		}
	}
	sess := map[string]any{
		"platform":      "muse",
		"email":         f.in.Email,
		"mode":          "proto",
		"country":       f.in.Country,
		"exit_ip":       f.res.ExitIP,
		"exit_city":     f.res.ExitCity,
		"exit_org":      f.res.ExitOrg,
		"activated":     f.res.Activated,
		"captured_at":   time.Now().UTC().Format(time.RFC3339),
		"cookies":       entries,
		"cookie_header": strings.Join(parts, "; "),
		"user_agent":    protoUA,
		"fingerprint": map[string]any{
			"user_agent": protoUA,
			"platform":   "Win32",
			"languages":  []string{"en-US", "en"},
			"timezone":   "Asia/Tokyo",
			"screen":     map[string]any{"width": 1920, "height": 1080},
			"viewport":   map[string]any{"width": 1280, "height": 800},
			"dpr":        1,
		},
	}
	if f.res.ActivationDetail != "" {
		sess["activation"] = f.res.ActivationDetail
	}
	f.res.Session = sess
	missing := make([]string, 0, 5)
	for _, n := range []string{"hatch_sess", "__Host-hatch_one_tap", "hatch_native_auth_device", "hatch_vml", "datr"} {
		if !have[n] {
			missing = append(missing, n)
		}
	}
	if len(missing) > 0 {
		f.log("WARN 采集到的 muse.ai cookie 缺少关键项: %v（共 %d 个）", missing, len(entries))
	}
	f.log("已采集会话 cookie %d 个（仅 muse.ai/.muse.ai 域，proto 模式）", len(entries))
}

// protoRefusal 把接口 4xx/5xx 响应归类成 RefusalError（或普通错误）。
func protoRefusal(status int, jr map[string]any, raw, step string) error {
	msg := strings.ToLower(raw)
	typ, _ := jr["type"].(string)
	title, _ := jr["title"].(string)
	code := "signup_refused"
	switch {
	case strings.Contains(msg, "too many") || strings.Contains(msg, "rate limit") || strings.Contains(msg, "rate_limited") ||
		strings.Contains(msg, "limit how often") || strings.Contains(msg, "temporarily blocked"):
		code = "signup_limited"
	case strings.Contains(msg, "email") && (strings.Contains(msg, "invalid") || strings.Contains(msg, "not valid") || strings.Contains(msg, "can't be used")):
		code = "email_rejected"
	case strings.Contains(msg, "code") && (strings.Contains(msg, "incorrect") || strings.Contains(msg, "wrong") || strings.Contains(msg, "invalid")):
		code = "code_wrong"
	case strings.Contains(msg, "aren't able to create") || strings.Contains(msg, "not eligible") || strings.Contains(msg, "unable to create"):
		code = "signup_refused"
	}
	if typ == "" && title == "" && code == "signup_refused" {
		// 非预期错误（如 5xx）按可重试处理。
		return fmt.Errorf("%w: %s HTTP %d: %s", ErrRequestTransient, step, status, clipStr(trimFields(raw), 160))
	}
	matched := step
	if typ != "" {
		matched = typ
	} else if title != "" {
		matched = title
	}
	hint := ""
	for _, r := range refusalRules {
		if r.Code == code {
			hint = r.Hint
			break
		}
	}
	return &RefusalError{Code: code, Matched: matched, Hint: hint, Text: clipStr(trimFields(raw), 300)}
}

// protoLanding 按最终 URL / 正文判断落地状态。
func protoLanding(finalURL, html string) (string, string) {
	txt := trimFields(htmlText(html))
	low := strings.ToLower(txt)
	u := strings.ToLower(finalURL)
	switch {
	case strings.Contains(u, "/access/disclosure"):
		return "ready", txt
	case strings.Contains(u, "/access/waitlist") || strings.Contains(low, "join the waitlist") || strings.Contains(u, "waitlist"):
		return "waitlist", txt
	case strings.Contains(u, "/access/verification") || strings.Contains(low, "confirm your age") || strings.Contains(low, "confirm that you're human"):
		return "challenge", txt
	case strings.Contains(low, "log in or create an account"):
		return "login", txt
	}
	if strings.Contains(low, "get started with muse") {
		return "ready", txt
	}
	// 老号重登（之前已走过 disclosure）会直接进应用根路径：HTML 只剩 <title>Muse</title>，正文靠 JS 渲染。
	// 这时 URL 是 https://muse.ai/ 且不是登录/等待名单/验证页 → 视为 ready（继续走激活验收/邀请）。
	if (u == "https://muse.ai/" || u == "https://muse.ai") && txt != "" {
		return "ready", txt
	}
	return "unknown", txt
}

var protoTagRe = regexp.MustCompile(`(?s)<(script|style|noscript)[^>]*>.*?</(script|style|noscript)>|<[^>]+>`)

// htmlText 把 HTML 粗略转成纯文本（去脚本/样式/标签，解常见实体）。
func htmlText(html string) string {
	s := protoTagRe.ReplaceAllString(html, " ")
	s = strings.NewReplacer(
		"&amp;", "&", "&lt;", "<", "&gt;", ">", "&quot;", `"`, "&#x27;", "'", "&#39;", "'", "&nbsp;", " ", "&#x2F;", "/",
	).Replace(s)
	return s
}

// newUUID 生成 v4 UUID（X-Hatch-Waterfall-Id 用）。
func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%s-%s-%s-%s-%s", hex.EncodeToString(b[0:4]), hex.EncodeToString(b[4:6]),
		hex.EncodeToString(b[6:8]), hex.EncodeToString(b[8:10]), hex.EncodeToString(b[10:16]))
}

// ---------- 客户端漏斗事件（/api/auth/caa-events） ----------
//
// 抓包显示：真实浏览器在注册每一步都会用 sendBeacon 上报客户端漏斗事件（contactpoint_page_shown /
// contactpoint_focus / contactpoint_continue_clicked / registration_flow_state(create_attempt 等) /
// confirmation_flow_state / login_success / create_success …），带 waterfall_id 与 client_time_ms。
// 全协议版不报这些时，Meta 的风控很可能认为「客户端根本没走流程」→ register-completion 403
// registrationBlocked。这里按抓包结构（成功轨迹 #80）照发对应事件。

func caaLoginEvent(name, category, flow, step string, extra map[string]any) map[string]any {
	return map[string]any{
		"table": "caa_login_client_events_rl", "event_name": name, "event_category": category,
		"event_flow": flow, "event_step": step, "extra_client_data": extra,
	}
}

// caaRegState 构造 acquisition 漏斗的 registration_flow_state 事件。
func caaRegState(state, step string, withContactPoint bool, extra map[string]any) map[string]any {
	e := map[string]any{
		"table": "caa_acquisition_client_events_rl", "event_name": "registration_flow_state", "state": state,
		"event_category": "registration_funnel", "event_step": step, "event_flow": "ntm",
		"entry_point": "login_home", "extra_client_data": extra,
	}
	if withContactPoint {
		e["contact_point_type"] = "EMAIL_ADDRESS"
	}
	return e
}

// caaConfirmState 构造 acquisition 漏斗的 confirmation_flow_state 事件。
func caaConfirmState(state string) map[string]any {
	return map[string]any{
		"table": "caa_acquisition_client_events_rl", "event_name": "confirmation_flow_state", "state": state,
		"event_category": "confirmation_funnel", "event_step": "confirmation", "contact_point_type": "EMAIL_ADDRESS",
		"extra_client_data": map[string]any{"is_native": "1", "flow_source": "server"},
		"event_flow":        "ntm", "entry_point": "login_home",
	}
}

// caa 上报一批客户端事件（自动补 waterfall_id / client_time_ms；失败忽略）。
func (f *protoFlow) caa(ctx context.Context, events ...map[string]any) {
	if len(events) == 0 {
		return
	}
	list := make([]map[string]any, 0, len(events))
	for _, e := range events {
		if e == nil {
			continue
		}
		e["waterfall_id"] = f.waterfall
		if _, ok := e["client_time_ms"]; !ok {
			e["client_time_ms"] = time.Now().UnixMilli()
		}
		list = append(list, e)
	}
	if st, _, _, err := f.postJSON(ctx, "/api/auth/caa-events", map[string]any{"events": list}, nil); err != nil {
		f.log("caa-events 上报失败（忽略）: %v", err)
	} else if st >= 300 {
		f.log("caa-events HTTP %d（忽略）", st)
	}
}

// protoTransport 构造「像浏览器」的传输：socks5 渠道代理拨号 → uTLS（Chrome ClientHello）→ HTTP/2。
//
// 为什么必须这么做：Meta 的建号风控（register-completion）会看传输层指纹。用 Go 默认 TLS + HTTP/1.1
// 冒充 Chrome 时，restart/send-otp/confirm-otp 都能过，但 register-completion 一律
// 403 registrationBlocked（实测 0/13，跨 JP/US 出口、跨时段）；真实 Chrome 则能过。
// 换成 uTLS 的 Chrome 指纹 + h2 后尽量与浏览器一致。http/https 代理不支持该路径时回退普通 transport（强制 h2）。
func protoTransport(raw string) (http.RoundTripper, func(), error) {
	u, err := url.Parse(proxyutil.Normalize(raw))
	if err != nil {
		return nil, nil, fmt.Errorf("代理格式错误: %w", err)
	}
	if u.Host == "" {
		return nil, nil, fmt.Errorf("代理为空")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme == "socks5" || scheme == "socks5h" {
		var auth *proxy.Auth
		if u.User != nil {
			pw, _ := u.User.Password()
			auth = &proxy.Auth{User: u.User.Username(), Password: pw}
		}
		d, derr := proxy.SOCKS5("tcp", u.Host, auth, proxy.Direct)
		if derr != nil {
			return nil, nil, derr
		}
		cd, ok := d.(proxy.ContextDialer)
		if !ok {
			return nil, nil, fmt.Errorf("socks5 dialer 不支持 context")
		}
		h2t := &http2.Transport{
			DialTLSContext: func(ctx context.Context, network, addr string, _ *tls.Config) (net.Conn, error) {
				host, _, sperr := net.SplitHostPort(addr)
				if sperr != nil {
					host = addr
				}
				conn, cerr := cd.DialContext(ctx, network, addr)
				if cerr != nil {
					return nil, cerr
				}
				uconn := utls.UClient(conn, &utls.Config{ServerName: host, NextProtos: []string{"h2", "http/1.1"}}, utls.HelloChrome_Auto)
				if herr := uconn.HandshakeContext(ctx); herr != nil {
					_ = conn.Close()
					return nil, herr
				}
				return uconn, nil
			},
		}
		return h2t, func() {}, nil
	}
	tr, terr := proxyutil.Transport(raw)
	if terr != nil {
		return nil, nil, terr
	}
	if tr == nil {
		return nil, nil, fmt.Errorf("代理为空")
	}
	tr.ForceAttemptHTTP2 = true
	return tr, func() { tr.CloseIdleConnections() }, nil
}

// humanPause 在 [minMs, maxMs] 毫秒内随机停一下（模拟真人节奏；固定/过快的节奏也是风控特征）。
func humanPause(ctx context.Context, minMs, maxMs int) {
	if maxMs <= minMs {
		sleepCtx(ctx, time.Duration(minMs)*time.Millisecond)
		return
	}
	var b [2]byte
	_, _ = rand.Read(b[:])
	n := int(b[0])<<8 | int(b[1])
	sleepCtx(ctx, time.Duration(minMs+n%(maxMs-minMs+1))*time.Millisecond)
}

// ---------- cookie jar ----------

type protoCookie struct {
	Name, Value      string
	Domain, Path     string
	HostOnly         bool
	Secure, HttpOnly bool
	Expires          time.Time
	SameSite         string // "lax" / "strict" / "none" / ""
}

type protoJar struct {
	mu      sync.Mutex
	cookies []*protoCookie
}

func newProtoJar() *protoJar { return &protoJar{} }

func protoSameSite(v http.SameSite) string {
	switch v {
	case http.SameSiteStrictMode:
		return "strict"
	case http.SameSiteLaxMode:
		return "lax"
	case http.SameSiteNoneMode:
		return "none"
	}
	return ""
}

func sameSiteExport(v string) any {
	switch v {
	case "strict":
		return "strict"
	case "lax":
		return "lax"
	case "none":
		return "no_restriction"
	}
	return nil
}

// store 把响应的 Set-Cookie 存进 jar（处理删除/覆盖）。
func (j *protoJar) store(resp *http.Response, reqURL *url.URL) {
	if resp == nil || reqURL == nil {
		return
	}
	host := strings.ToLower(reqURL.Hostname())
	now := time.Now()
	for _, c := range resp.Cookies() {
		pc := &protoCookie{Name: c.Name, Value: c.Value, Path: c.Path}
		if pc.Path == "" {
			pc.Path = "/"
		}
		pc.Secure, pc.HttpOnly = c.Secure, c.HttpOnly
		pc.SameSite = protoSameSite(c.SameSite)
		pc.Expires = c.Expires
		if c.MaxAge > 0 {
			pc.Expires = now.Add(time.Duration(c.MaxAge) * time.Second)
		}
		if c.Domain != "" {
			d := strings.ToLower(strings.TrimSpace(c.Domain))
			if !strings.HasPrefix(d, ".") {
				d = "." + d
			}
			pc.Domain, pc.HostOnly = d, false
		} else {
			pc.Domain, pc.HostOnly = host, true
		}
		del := c.MaxAge < 0 || (!pc.Expires.IsZero() && pc.Expires.Before(now))
		j.mu.Lock()
		if del {
			keep := j.cookies[:0]
			for _, old := range j.cookies {
				if old.Name == pc.Name && old.Domain == pc.Domain && old.Path == pc.Path {
					continue
				}
				keep = append(keep, old)
			}
			j.cookies = keep
		} else {
			replaced := false
			for i, old := range j.cookies {
				if old.Name == pc.Name && old.Domain == pc.Domain && old.Path == pc.Path {
					j.cookies[i] = pc
					replaced = true
					break
				}
			}
			if !replaced {
				j.cookies = append(j.cookies, pc)
			}
		}
		j.mu.Unlock()
	}
}

// ensure 补一个 cookie（不存在才加）。
func (j *protoJar) ensure(name, value, domain, path string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, c := range j.cookies {
		if c.Name == name && c.Domain == domain && c.Path == path {
			return
		}
	}
	j.cookies = append(j.cookies, &protoCookie{Name: name, Value: value, Domain: domain, Path: path, HostOnly: !strings.HasPrefix(domain, ".")})
}

func protoCookieMatches(c *protoCookie, host, path string, now time.Time) bool {
	if !c.Expires.IsZero() && c.Expires.Before(now) {
		return false
	}
	if c.HostOnly {
		if host != strings.ToLower(c.Domain) {
			return false
		}
	} else {
		h := strings.ToLower(strings.TrimPrefix(c.Domain, "."))
		if host != h && !strings.HasSuffix(host, "."+h) {
			return false
		}
	}
	if !strings.HasPrefix(path, c.Path) {
		return false
	}
	return true
}

// header 拼出发给该 URL 的 Cookie 头。
func (j *protoJar) header(u *url.URL) string {
	if u == nil {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	path := u.Path
	if path == "" {
		path = "/"
	}
	now := time.Now()
	j.mu.Lock()
	defer j.mu.Unlock()
	parts := make([]string, 0, len(j.cookies))
	for _, c := range j.cookies {
		if protoCookieMatches(c, host, path, now) {
			parts = append(parts, c.Name+"="+c.Value)
		}
	}
	return strings.Join(parts, "; ")
}

// csrfToken 从 hatch_native_auth_csrf cookie 取 CSRF token（第一个 "." 之前的部分）。
func (j *protoJar) csrfToken() string {
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, c := range j.cookies {
		if c.Name == "hatch_native_auth_csrf" {
			v := c.Value
			if i := strings.Index(v, "."); i > 0 {
				return v[:i]
			}
			return v
		}
	}
	return ""
}

// exportEntries 导出差量 muse.ai / .muse.ai 域 cookie（Cookie-Editor 兼容格式）。
func (j *protoJar) exportEntries() []map[string]any {
	now := time.Now()
	j.mu.Lock()
	defer j.mu.Unlock()
	out := make([]map[string]any, 0, len(j.cookies))
	for _, c := range j.cookies {
		if !c.Expires.IsZero() && c.Expires.Before(now) {
			continue
		}
		if !museCookieDomain(c.Domain) {
			continue
		}
		session := c.Expires.IsZero()
		entry := map[string]any{
			"domain":   c.Domain,
			"hostOnly": c.HostOnly,
			"httpOnly": c.HttpOnly,
			"name":     c.Name,
			"path":     c.Path,
			"sameSite": sameSiteExport(c.SameSite),
			"secure":   c.Secure,
			"session":  session,
			"storeId":  nil,
			"value":    c.Value,
		}
		if !session {
			entry["expirationDate"] = float64(c.Expires.UnixNano()) / 1e9
		}
		out = append(out, entry)
	}
	return out
}
