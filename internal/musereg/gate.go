package musereg

import (
	"context"
	"fmt"
	"math/rand"
	"net/url"
	"strings"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
)

// shifterBase 是 Shifter 免费网页代理入口（对应 shifter_proxy.py BASE）。
const shifterBase = "https://shifter.io/cn/web-proxy"

// buildURL 拼 Shifter 直达地址（对应 shifter_proxy.py build_url）。
func buildURL(target, country string) string {
	return shifterBase + "/browse?url=" + url.QueryEscape(target) + "&country=" + url.QueryEscape(country)
}

// captchaTexts 验证弹窗的多语言文案（对应 shifter_proxy.py CAPTCHA_TEXTS）。
var captchaTexts = []string{
	"Verify you're human", "确认你是真人", "私は人間です", "본인입니다", "사람입니다",
	"Je suis humain", "Ich bin ein Mensch", "Soy humano", "Sono umano",
}

// captchaRectJS 定位验证复选框/文案行/容器（对应 shifter_proxy.py CAPTCHA_JS）。
const captchaRectJS = `(texts) => {
	const norm = s => (s || '')
		.replace(/[\u2018\u2019\u02BC\u2032]/g, "'")
		.replace(/\s+/g, ' ').trim();
	// Shifter 的验证组件是 Cap.js 的 <cap-widget>（shadow DOM 里的复选框在 shadow root 内，
	// 顶层 querySelectorAll 找不到）。宿主元素本身在 light DOM，取它的中心点最可靠。
	const cap = document.querySelector('cap-widget');
	if (cap) {
		const r = cap.getBoundingClientRect();
		if (r.width > 4 && r.height > 4) {
			return {x: r.x + r.width / 2, y: r.y + r.height / 2, width: r.width, height: r.height, kind: 'cap'};
		}
	}
	const boxes = [...document.querySelectorAll('input[type="checkbox"],[role="checkbox"]')]
		.filter(e => { const r = e.getBoundingClientRect(); return r.width > 4 && r.height > 4; });
	if (boxes.length) {
		const r = boxes[0].getBoundingClientRect();
		return {x: r.x + r.width / 2, y: r.y + r.height / 2, width: r.width, height: r.height, kind: 'box'};
	}
	const want = texts.map(norm);
	for (const el of document.querySelectorAll('label,div,span,p')) {
		if (!el.childElementCount && want.includes(norm(el.innerText))) {
			const r = el.getBoundingClientRect();
			if (r.width > 4) {
				return {x: r.x - 22, y: r.y + r.height / 2, width: r.width, height: r.height, kind: 'row'};
			}
		}
	}
	for (const el of document.querySelectorAll('label,div,span,p')) {
		const t = norm(el.innerText);
		if (t && want.some(w => t.includes(w))) {
			const r = el.getBoundingClientRect();
			if (r.width > 4 && r.height < 200) {
				return {x: r.x + 20, y: r.y + r.height / 2, width: r.width, height: r.height, kind: 'container'};
			}
		}
	}
	return null;
}`

type captchaRect struct {
	X      float64 `json:"x"`
	Y      float64 `json:"y"`
	Width  float64 `json:"width"`
	Height float64 `json:"height"`
	Kind   string  `json:"kind"`
}

// findCaptchaRect 返回验证控件中心坐标（顶层页求值），找不到返回 nil。
// 注意：rod 的 page.Eval(js, args...) 会自己把 js 当函数并用 args 调用它，
// 不能手工把参数拼进 js 字符串（那样会变成语法错误）。
// 另外 gson.JSON.Unmarshal 必须在任何 Val()/Nil() 调用之前执行——
// 一旦解析过，value 不再是 []byte，会返回 "value has been parsed"。
func findCaptchaRect(page *rod.Page) *captchaRect {
	res, err := page.Eval(captchaRectJS, captchaTexts)
	if err != nil {
		return nil
	}
	var r captchaRect
	if err := res.Value.Unmarshal(&r); err != nil || r.Width <= 4 {
		return nil
	}
	return &r
}

// modalVisible 验证弹窗标题是否在页面上可见（对应 modal_visible）。
func modalVisible(page *rod.Page) bool {
	ok, err := page.Eval(`() => {
		const wanted = ["One quick check", "Verify you're human", "确认你是真人"];
		const visible = e => !!(e.offsetWidth || e.offsetHeight || e.getClientRects().length);
		const norm = s => (s || '').replace(/[\u2018\u2019\u02BC\u2032]/g, "'").replace(/\s+/g, ' ').trim();
		for (const el of document.querySelectorAll('div,span,p,label,h1,h2,h3')) {
			if (!el.childElementCount && visible(el) && wanted.includes(norm(el.innerText))) return true;
		}
		return false;
	}`)
	if err != nil {
		return false
	}
	return ok.Value.Bool()
}

// isBlocked 是否被验证拦住（对应 is_blocked：弹窗可见或能定位到复选框）。
func isBlocked(page *rod.Page) bool {
	return modalVisible(page) || findCaptchaRect(page) != nil
}

// turnstileReady Cloudflare 验证 iframe 是否已挂上。
func turnstileReady(page *rod.Page) bool {
	ok, err := page.Eval(`() => !!document.querySelector('iframe[src*="challenges.cloudflare.com"], iframe[src*="turnstile"]')`)
	if err != nil {
		return false
	}
	return ok.Value.Bool()
}

// waitCaptchaReady 等验证框渲染完成：位置连续稳定后再返回坐标。
func waitCaptchaReady(ctx context.Context, page *rod.Page, timeout time.Duration, in Input) *captchaRect {
	deadline := time.Now().Add(timeout)
	start := time.Now()
	var last *captchaRect
	stable := 0
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return last
		}
		if time.Since(start) < 3*time.Second {
			sleepCtx(ctx, 400*time.Millisecond)
			continue
		}
		r := findCaptchaRect(page)
		if r != nil {
			if last != nil && absF(r.X-last.X) < 1 && absF(r.Y-last.Y) < 1 {
				stable++
			} else {
				stable = 0
			}
			last = r
			if stable >= 2 && (turnstileReady(page) || stable >= 4) {
				logf(in, "验证框已就绪（稳定 %d 次）", stable)
				return last
			}
		}
		sleepCtx(ctx, 500*time.Millisecond)
	}
	logf(in, "WARN: 验证框 %v 内没稳定出现，按当前状态尝试一次", timeout)
	return last
}

// humanClick 真实鼠标走弧线再按下（对应 shifter_proxy.py human_click）。
func humanClick(page *rod.Page, x, y float64) {
	sx := x - randRange(120, 260)
	sy := y - randRange(60, 140)
	_ = page.Mouse.MoveTo(proto.NewPoint(sx, sy))
	steps := 12 + rand.Intn(11)
	for i := 1; i <= steps; i++ {
		t := float64(i) / float64(steps)
		mx := sx + (x-sx)*t + randRangeF(-3, 3)
		my := sy + (y-sy)*t + randRangeF(-3, 3)
		_ = page.Mouse.MoveTo(proto.NewPoint(mx, my))
		time.Sleep(time.Duration(6+rand.Intn(13)) * time.Millisecond)
	}
	time.Sleep(time.Duration(120+rand.Intn(261)) * time.Millisecond)
	_ = page.Mouse.Down(proto.InputMouseButtonLeft, 1)
	time.Sleep(time.Duration(60+rand.Intn(81)) * time.Millisecond)
	_ = page.Mouse.Up(proto.InputMouseButtonLeft, 1)
}

// clickCaptcha 点掉验证框。
// Shifter 用的是 Cap.js 的 <cap-widget>：真正的按钮在 shadow DOM 里
// （.captcha-trigger[role=button]），CDP 鼠标坐标点击不会触发它的处理逻辑，
// 必须先派发 DOM click；坐标点击只作为兜底。
func clickCaptcha(page *rod.Page, r *captchaRect) {
	// 1) 直接 DOM 点击 shadow 内的触发元素（实测有效）。
	ok, err := page.Eval(`() => {
		const cap = document.querySelector('cap-widget');
		if (!cap || !cap.shadowRoot) return false;
		const trg = cap.shadowRoot.querySelector('.captcha-trigger,[role="button"]');
		if (!trg) return false;
		trg.click();
		return true;
	}`)
	if err == nil && ok.Value.Bool() {
		return
	}
	// 2) 兜底：真实鼠标轨迹点击坐标中心。
	x := r.X + randRangeF(-2, 2)
	y := r.Y + randRangeF(-2, 2)
	sx := x - randRange(80, 160)
	sy := y - randRange(40, 90)
	_ = page.Mouse.MoveTo(proto.NewPoint(sx, sy))
	steps := 10 + rand.Intn(9)
	_ = page.Mouse.MoveLinear(proto.NewPoint(x, y), steps)
	time.Sleep(time.Duration(120+rand.Intn(201)) * time.Millisecond)
	_ = page.Mouse.Down(proto.InputMouseButtonLeft, 1)
	time.Sleep(time.Duration(60+rand.Intn(81)) * time.Millisecond)
	_ = page.Mouse.Up(proto.InputMouseButtonLeft, 1)
}

// clickBack 点顶层页的「后退」按钮（仅当按钮存在且未禁用），返回是否点了。
func clickBack(page *rod.Page) bool {
	ok, err := page.Eval(`() => {
		const btn = document.querySelector('button[aria-label="后退"]');
		if (!btn) return false;
		if (btn.disabled) return false;
		btn.click();
		return true;
	}`)
	if err != nil {
		return false
	}
	return ok.Value.Bool()
}

// endSession 点 Shifter 顶栏的「结束会话」按钮，用于换一个出口 IP。
func endSession(page *rod.Page) bool {
	ok, err := page.Eval(`() => {
		const btn = document.querySelector('button[aria-label="结束会话"]');
		if (!btn || btn.disabled) return false;
		btn.click();
		return true;
	}`)
	if err != nil {
		return false
	}
	return ok.Value.Bool()
}

// chromeNetErrorCode 从页面正文里识别 Chrome 内建网络错误页的错误码。
// 直连时住宅代理节点会偶发掉线（如 ERR_SOCKS_CONNECTION_FAILED），
// 识别出来就能立刻换代理重试，而不是空等 3 分钟守门超时。
func chromeNetErrorCode(body string) string {
	low := strings.ToLower(body)
	for _, code := range []string{
		"err_socks_connection_failed", "err_proxy_connection_failed",
		"err_tunnel_connection_failed", "err_connection_closed",
		"err_connection_reset", "err_connection_timed_out",
		"err_connection_refused", "err_connection_failed",
		"err_name_not_resolved", "err_timed_out",
	} {
		if strings.Contains(low, code) {
			return strings.ToUpper(code)
		}
	}
	if strings.Contains(low, "this site can't be reached") ||
		strings.Contains(low, "this site can’t be reached") {
		return "SITE_UNREACHABLE"
	}
	return ""
}

// topURL 返回顶层页面当前 URL。
func topURL(page *rod.Page) string {
	if info, err := page.Info(); err == nil && info != nil {
		return info.URL
	}
	return ""
}

// isAuthRedirect 顶层是否停在 auth.meta.com（Meta 托管登录/风控跳转）。
func isAuthRedirect(page *rod.Page) bool {
	u := topURL(page)
	if u == "" {
		return false
	}
	parsed, err := url.Parse(u)
	if err != nil {
		return false
	}
	return strings.EqualFold(parsed.Hostname(), "auth.meta.com")
}

// handleGate 守门循环（对应 muse_register.py handle_gate）：验证弹窗就点、
// Shifter 报错页就重载、加载中就等，直到 muse 登录表单真的出来。
//
// 返回 (是否就绪, 错误)：命中明确拒绝时返回 *RefusalError（调用方据此早停归因，
// 而不是白等 180 秒再报"守门失败"）。
func handleGate(ctx context.Context, page *rod.Page, timeout time.Duration, in Input) (bool, error) {
	deadline := time.Now().Add(timeout)
	clicks, reloads := 0, 0
	var authSince time.Time
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}

		// 拒绝弹窗可能盖在注册表单上：必须先判拒绝，再看表单，否则会误以为表单可用
		if re := detectRefusal(page, true); re != nil {
			logf(in, "命中拒绝态: %s / %q", re.Code, re.Matched)
			return false, re
		}

		// 代理掉线 → Chrome 网络错误页：立刻返回可重试错误，别空等。
		if code := chromeNetErrorCode(bodyText(page)); code != "" {
			u := topURL(page)
			logf(in, "页面命中网络错误页 %s（%s）→ 换代理重试", code, u)
			return false, fmt.Errorf("%w: %s (%s)", ErrProxyNavigation, code, u)
		}
		// 被 Meta 跳去 auth.meta.com：给 20 秒让它跳回来，否则换代理重试。
		if isAuthRedirect(page) {
			if authSince.IsZero() {
				authSince = time.Now()
				logf(in, "页面被跳转到 auth.meta.com，等待跳回…")
			} else if time.Since(authSince) > 20*time.Second {
				return false, fmt.Errorf("%w: %s", ErrAuthRedirect, trimFields(topURL(page)))
			}
		} else {
			authSince = time.Time{}
		}

		if f := museFrame(page); f != nil && f.evalBool(emailJS) {
			logf(in, "登录表单已就绪（%v）", time.Since(deadline.Add(-timeout)).Round(time.Second))
			return true, nil
		}

		body := bodyText(page)
		// Shifter 的连接中断页有中英文两种文案（实测中文："连接中断。请选择“重新加载”以重试。"）
		if strings.Contains(body, "could not be established") || strings.Contains(body, "Select Reload") ||
			strings.Contains(body, "连接中断") || strings.Contains(body, "Connection interrupted") ||
			strings.Contains(body, "重新加载") {
			if reloads < 3 {
				reloads++
				logf(in, "代理报连接失败，点重新加载 第%d次", reloads)
				_, _ = page.Eval(`() => {
					const btn = document.querySelector('button[aria-label="重新加载"], button[aria-label="Reload"]');
					if (btn) btn.click();
				}`)
				sleepCtx(ctx, 8*time.Second)
				continue
			}
		}

		if isBlocked(page) {
			if r := waitCaptchaReady(ctx, page, 25*time.Second, in); r != nil && clicks < 3 {
				logf(in, "弹窗可见，验证行 %.0f,%.0f -> 点一次", r.X, r.Y)
				clickCaptcha(page, r)
				clicks++
				sleepCtx(ctx, 5*time.Second)
				continue
			}
			if clicks >= 3 {
				logf(in, "点了 3 次仍未过")
				return false, nil
			}
		}
		sleepCtx(ctx, 1500*time.Millisecond)
	}
	// 失败诊断：页面到底停在哪（空白？代理错误页？被拦？），否则只剩一句"守门失败"没法查。
	cur := ""
	if info, ierr := page.Info(); ierr == nil && info != nil {
		cur = info.URL
	}
	body := trimFields(bodyText(page))
	if len([]rune(body)) > 160 {
		body = string([]rune(body)[:160])
	}
	frameURLs := make([]string, 0, 4)
	for _, f := range contentFrames(page) {
		frameURLs = append(frameURLs, f.URL)
	}
	logf(in, "守门超时（%v）当前 URL: %s | 正文: %s | 内容 frame: %v",
		timeout, cur, body, frameURLs)
	return false, nil
}

func randRange(a, b float64) float64  { return a + rand.Float64()*(b-a) }
func randRangeF(a, b float64) float64 { return randRange(a, b) }

func absF(f float64) float64 {
	if f < 0 {
		return -f
	}
	return f
}
