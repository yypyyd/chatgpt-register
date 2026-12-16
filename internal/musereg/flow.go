package musereg

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/input"
	"github.com/go-rod/rod/lib/proto"
)

// 页面探针 JS（对应 muse_register.py 的 EMAIL_JS / CODE_JS / PROFILE_JS）。
// 注意：Muse 会跟随浏览器语言渲染（本机是中文），所以匹配同时覆盖中英文文案。
const (
	emailJS = `(() => {
		const i = document.querySelector('input[placeholder*="Mobile number or email"], input[placeholder*="手机号或邮箱"], input[placeholder*="邮箱"], input[autocomplete="username"][inputmode="email"]');
		const b = [...document.querySelectorAll('button')]
			.some(e => {
				const t = (e.innerText||'').trim();
				return (t === 'Continue' || t === '继续') && e.getBoundingClientRect().width > 0;
			});
		return !!(i && b);
	})()`
	codeJS = `(() => {
		const t = document.body ? document.body.innerText : '';
		const i = [...document.querySelectorAll('input')].find(e => e.getBoundingClientRect().width > 0 &&
			(/code/i.test(e.getAttribute('aria-label') || '') || /code/i.test(e.placeholder || '') ||
			 /验证码/.test(e.getAttribute('aria-label') || '') || /验证码/.test(e.placeholder || '') ||
			 e.inputMode === 'numeric'));
		return (/Enter your code|6-digit|输入验证码|验证码/i.test(t) && !!i);
	})()`
	// 资料页有两种变体：单页 Finish creating your account（姓名+生日），
	// 或分步 What's your birthday? → What's your name?。两种都要认。
	profileJS = `(() => {
		const t = (document.body ? document.body.innerText : '').replace(/\s+/g, ' ');
		const vis = e => !!(e.offsetWidth || e.offsetHeight || e.getClientRects().length);
		const combos = ['Month', 'Day', 'Year'].every(a =>
			document.querySelector('[role="combobox"][aria-label="' + a + '"]') ||
			document.querySelector('[aria-label="' + a + '"]'));
		const nameInput = document.querySelector('input[aria-label="First name"], input[placeholder="First name"], input[aria-label="名"], input[placeholder="名"]');
		const bday = /what.s your birthday|birthday\?|你的生日|出生日期|生年月日|생일/i.test(t);
		const name = /what.s your name|finish creating your account|完成创建|完成账户创建|完善.*资料|创建你的账户|姓名|お名前|이름/i.test(t);
		if (combos && bday) return true;
		if (nameInput && vis(nameInput) && (name || /finish creating/i.test(t))) return true;
		return combos && nameInput && vis(nameInput);
	})()`
	// Muse 条款同意页（KR 等地区建号后会先出这个页；TW/US 直接到 disclosure）：
	// "Agree to terms and policies" + "Agree to all" 开关 + "I agree" 按钮。
	termsJS = `(() => {
		const t = (document.body ? document.body.innerText : '').replace(/\s+/g, ' ');
		return /Agree to terms and policies/i.test(t) && /I agree/i.test(t);
	})()`
)

const (
	emailInputSel = `input[placeholder*="Mobile number or email"], input[placeholder*="手机号或邮箱"], input[placeholder*="邮箱"], input[autocomplete="username"][inputmode="email"]`
	codeInputSel  = `input[aria-label*="code" i], input[inputmode="numeric"], input[aria-label*="验证码"], input[placeholder*="验证码"]`
	firstNameSel  = `input[aria-label="First name"], input[placeholder="First name"], input[aria-label="名"], input[placeholder="名"]`
	lastNameSel   = `input[aria-label="Last name"], input[placeholder="Last name"], input[aria-label="姓"], input[placeholder="姓"]`
)

// birthdayLabels 生日三列 combobox 的 aria-label（按 月/日/年 顺序，中英双语）。
var birthdayLabels = [3]string{"Month|月", "Day|日", "Year|年"}

// runner 持有一次注册的现场。
type runner struct {
	in       Input
	page     *pageBundle
	identity identity
	res      Result
}

func (r *runner) p() *rod.Page { return r.page.Page }

func (r *runner) log(format string, args ...any) { logf(r.in, format, args...) }

// run 对照 muse_register.py main() 的完整流程。
func (r *runner) run(ctx context.Context) (*Result, error) {
	res := &r.res
	res.Country = r.in.Country
	page := r.p()
	// 临时抓包（MUSE_NETLOG=文件路径）：把注册全程 HTTP 流量写 jsonl，评估全协议化可行性。
	if lp := strings.TrimSpace(os.Getenv("MUSE_NETLOG")); lp != "" {
		startNetCapture(page, lp, r.log)
	}

	// 1. 打开入口：直连模式直接去 muse.ai（渠道代理即出口），否则经 Shifter。
	entry := targetSite
	if !r.direct() {
		entry = buildURL(targetSite, r.in.Country)
	}
	r.log("打开 %s…（模式 %s）", trimFields(entry), r.mode())
	gotoURL(page, entry, 90*time.Second)
	sleepCtx(ctx, 3*time.Second)

	// 2. 守门：验证 + 等表单；命中明确拒绝立刻归因返回（不再白等 180 秒）。
	ok, gerr := handleGate(ctx, page, 180*time.Second, r.in)
	if !ok {
		shot(r.in, r.page, "reg_fail_gate")
		if gerr != nil {
			return nil, gerr
		}
		return nil, fmt.Errorf("没进到登录表单（守门失败）")
	}

	// 3. 出口 IP 查重：一个出口只建一个号；重复就换会话/换代理，换不到就停。
	if err := r.ensureExitIP(ctx); err != nil {
		shot(r.in, r.page, "reg_fail_ip")
		return nil, err
	}

	// 4. 邮箱表单：填邮箱，等 Continue 真正可用。
	f, ferr := r.waitFrame(ctx, emailJS, "email-form", 60*time.Second)
	if f == nil {
		shot(r.in, r.page, "reg_fail_form")
		if ferr != nil {
			return nil, ferr
		}
		return nil, fmt.Errorf("email-form 超时未出现")
	}
	if !r.fillEmailUntilReady(ctx, f) {
		shot(r.in, r.page, "reg_fail_disabled")
		return nil, fmt.Errorf("Continue 一直不可用")
	}
	sleepCtx(ctx, 500*time.Millisecond)

	// 4b. 演练模式：停在提交之前，绝不向 muse 发送注册请求。
	if r.in.DryRun {
		res.First, res.Last = r.identity.First, r.identity.Last
		res.Birthday = r.identity.Birthday()
		res.Landing = "dry-run"
		res.Mode = r.mode()
		res.AuthJSON = map[string]any{
			"email": r.in.Email, "landing": "dry-run", "mode": r.mode(),
			"exit_ip": res.ExitIP, "exit_city": res.ExitCity, "exit_org": res.ExitOrg,
		}
		r.log("演练模式：邮箱已填好且 Continue 可用，停在提交前（未发送任何注册请求）")
		return res, nil
	}

	// 5. 提交：先回车，不行再点 Continue。
	if !r.submit(ctx, f) {
		shot(r.in, r.page, "reg_fail_submit")
		if re := detectRefusal(page, false); re != nil {
			return nil, re
		}
		return nil, fmt.Errorf("提交邮箱失败（没进验证码页）")
	}

	// 6. 验证码页 + 收码 + 填码。
	cf, cferr := r.waitFrame(ctx, codeJS, "code-form", 30*time.Second)
	if cf == nil {
		shot(r.in, r.page, "reg_fail_code")
		if cferr != nil {
			return nil, cferr
		}
		return nil, fmt.Errorf("code-form 超时未出现")
	}
	if r.in.WaitCode == nil {
		return nil, fmt.Errorf("缺少收码回调")
	}
	code, cerr := r.in.WaitCode(ctx)
	if cerr != nil || strings.TrimSpace(code) == "" {
		shot(r.in, r.page, "reg_fail_nocode")
		return nil, fmt.Errorf("没收到验证码: %v", cerr)
	}
	res.Code = strings.TrimSpace(code)
	r.typeExact(ctx, cf, codeInputSel, res.Code)
	r.log("已填验证码 %s", res.Code)
	sleepCtx(ctx, 800*time.Millisecond)
	clickButtonInFrame(cf, "Confirm|确认", false)
	r.log("已点 Confirm（验证码）")

	// 7. 资料页：Meta 的建号资料可能一步给全（Finish creating your account：姓名+生日），
	//    也可能拆成多步（What's your birthday? → What's your name?）。逐步填、逐步确认，
	//    直到落地或命中拒绝。
	res.First, res.Last = r.identity.First, r.identity.Last
	res.Birthday = r.identity.Birthday()
	codeConfirmRetries := 0
	silentCodeRetries := 0
	for step := 0; step < 4; step++ {
		// 老账号重登：验证码后可能先空白/加载工作区数分钟才进应用（实测补激活要 5~6 分钟），
		// 这里给 5 分钟窗口，避免把真实加载误判成「profile-form 超时」。
		pf, pferr := r.waitFrame(ctx, profileJS, "profile-form", 300*time.Second)
		// 验证码 Confirm 可能被 Meta 瞬时拒绝：页面红字 "We couldn't complete that request.
		// Try again."，此时仍停在验证码页。重新点一次 Confirm（最多 2 次），不丢当前会话。
		if pf == nil && errors.Is(pferr, ErrRequestTransient) && codeConfirmRetries < 2 {
			codeConfirmRetries++
			r.log("验证码提交被提示请求未完成，重新点 Confirm（第 %d 次重试）", codeConfirmRetries)
			clickButtonInFrame(cf, "Confirm|确认", false)
			step--
			continue
		}
		// 验证码页停留过久（无报错、无跳转）：重新点一次 Confirm（最多 1 次）。
		if pf == nil && pferr == nil && silentCodeRetries < 1 {
			if cur := museFrame(r.p()); cur != nil && cur.evalBool(codeJS) {
				silentCodeRetries++
				r.log("验证码页停留过久（无报错/无跳转），重新点 Confirm（第 %d 次重试）", silentCodeRetries)
				clickButtonInFrame(cur, "Confirm|确认", false)
				step--
				continue
			}
		}
		if pf == nil {
			// 老邮箱验证码后会先出「Continue with your Meta Account」选择页；waitFrame 已自动点
			// Continue 并提前返回。若此时已在落地页/登录页，就没有资料页可填，交给落地判定。
			if st, _ := r.classifyNow(); st == "ready" || st == "waitlist" || st == "challenge" || st == "refused" || st == "login" {
				r.log("跳过资料页（无资料表单），已到页面: %s", st)
				break
			}
		}
		if pf == nil {
			shot(r.in, r.page, "reg_fail_profile_wait")
			if pferr != nil {
				return nil, pferr
			}
			return nil, fmt.Errorf("profile-form 超时未出现")
		}
		if hasNameInputs(pf) {
			r.typeExact(ctx, pf, firstNameSel, r.identity.First)
			r.typeExact(ctx, pf, lastNameSel, r.identity.Last)
		}
		if hasBirthdayCombos(pf) {
			if !r.fillBirthday(ctx, pf) {
				shot(r.in, r.page, "reg_fail_birthday")
				return nil, fmt.Errorf("生日三项没选对，不点 Confirm")
			}
		}
		if !anyActionEnabled(pf) {
			shot(r.in, r.page, "reg_fail_profile")
			return nil, fmt.Errorf("资料页主按钮未启用")
		}
		clickButtonInFrame(pf, profileActionSel, false)
		r.log("已提交资料第 %d 步", step+1)
		// 观察：可能进入下一步资料页、直接落地、或被拒。
		landed := false
		for i := 0; i < 6; i++ {
			sleepCtx(ctx, 2*time.Second)
			if re := detectRefusal(page, false); refusalFatal(re) {
				return nil, re
			}
			if st, _ := r.classifyNow(); st == "ready" || st == "waitlist" {
				landed = true
				break
			}
		}
		if landed {
			break
		}
		// 若页面上已经没有资料表单（正在跳转/已到落地页），交给后面的落地检测。
		if cur := museFrame(page); cur == nil || !cur.evalBool(profileJS) {
			break
		}
	}
	r.log("资料流程结束")

	// 9. 落地。
	sleepCtx(ctx, 5*time.Second)
	r.ensureLanded(ctx, 150*time.Second)

	// 10. 落地判定：ready / waitlist；不明则复核 /access。
	state, txt := "unknown", ""
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) && ctx.Err() == nil {
		// 同一邮箱重登时 Muse 会先问「Continue with your Meta Account」（用已有 Meta 账号还是新建），
		// 这里点 Continue 继续用已有账号，再看落地。
		if r.clickContinueWithMeta(ctx) {
			r.log("选择 Continue with your Meta Account（用已有 Meta 账号）")
			sleepCtx(ctx, 3*time.Second)
			continue
		}
		state, txt = r.classifyNow()
		if state == "ready" || state == "waitlist" || state == "refused" || state == "challenge" {
			break
		}
		sleepCtx(ctx, 3*time.Second)
	}
	if state != "ready" && state != "waitlist" && state != "challenge" {
		// 回到登录页＝账号未建成或被 Meta 挂起验证，不必再做 /access 复核（复核同样会落在登录页）。
		if state == "login" {
			r.log("落地后回到登录页 ⇒ 账号未建成或被 Meta 挂起验证")
			state = "failed"
		}
		if state != "refused" && state != "failed" {
			state, txt = r.recheckAccess(ctx)
			if state == "login" {
				r.log("复核后是登录页 ⇒ 账号未建成")
				state = "failed"
			}
		}
		if state == "refused" {
			shot(r.in, r.page, "reg_refused")
			if re := detectRefusal(page, false); re != nil {
				return nil, re
			}
			return nil, fmt.Errorf("页面出现拒绝态（未取到具体文案）")
		}
	}
	// 等候名单：不点「Join waitlist」。用 Shifter 结束会话换出口重试；同国换 2 次仍等候就换别的国家出口。
	// 换出口后重新打开 /access 判定（可能直接进应用/出年龄验证；回到登录页则同邮箱重新登录再判）。
	if state == "waitlist" && !r.direct() && !r.in.DryRun {
		state, txt = r.retryWaitlist(ctx, state, txt)
	}
	// "Get started with Muse"（access/disclosure）页点 Continue 进入 Muse / onboarding
	// （起名、连接服务等）；只记录后续页面，不影响 ready=registered 的判定。
	if state == "ready" && !r.in.DryRun {
		state, txt = r.advanceDisclosure(ctx, txt)
	}
	// 首次工作区激活 + 验收（必须在注册时的同一个浏览器 + 出口 IP 下做；换 IP 重登可能要求年龄验证）：
	// 走完引导流程触发工作区 VM 分配，并验收两个接口：
	//   POST /api/auth/check → 200 且 ok:true；GET /api/session → 200 且 status:"assigned"。
	// 任一不满足都算废号（导出的 Cookie 在号池会被判 activation 无效），按失败记录。
	if state == "ready" && !r.in.DryRun {
		if ok, detail := r.activateWorkspace(ctx); ok {
			res.Activated = true
			res.ActivationDetail = detail
			// 激活后处理邀请：揭示自己的邀请码；若带了推荐码且尚未兑过，兑换它（双方各 +1B token）。
			r.setupInvite(ctx)
		} else {
			res.Activated = false
			res.ActivationDetail = detail
			state = "unactivated"
			txt = detail
		}
	}
	r.log("落地判定: %s | 文字: %.120s", state, txt)
	if state == "challenge" {
		full := trimFields(txt)
		if len([]rune(full)) > 400 {
			full = string([]rune(full)[:400])
		}
		r.log("落地页全文: %s", full)
	}
	shot(r.in, r.page, "landing_"+state)

	res.Landing = state
	res.PageText = txt
	if len(res.PageText) > 80 {
		res.PageText = res.PageText[:80]
	}
	res.AuthJSON = map[string]any{
		"email": r.in.Email, "first": res.First, "last": res.Last,
		"birthday": res.Birthday, "code": res.Code, "country": res.Country,
		"landing": state, "page": res.PageText, "mode": r.mode(),
		"exit_ip": res.ExitIP, "exit_city": res.ExitCity, "exit_org": res.ExitOrg,
		"ts": time.Now().Format("2006-01-02 15:04:05"),
	}
	// 11. 采集浏览器会话（全量 cookie / Cookie 头 / UA / 时区 / 屏幕 / 语言），
	// 供号池恢复登录态；采集失败不影响注册结果。
	if !r.in.DryRun {
		r.captureSession()
	}
	return res, nil
}

// captureSession 在落地（点完 Continue、激活完成）后抓取浏览器会话：
// 只保留 muse.ai / .muse.ai 域的 Cookie（CDP Network.getAllCookies，含 httpOnly）、Cookie 请求头、
// User-Agent、时区/屏幕/语言。第三方像素域名（twitter/linkedin/facebook… 的 datr、__cf_bm 等）
// 不导出，避免污染 cookie_header。
// 直连模式下 cookie 属 muse.ai 真域，配合同出口 IP + UA 可在浏览器里恢复登录态；
// Shifter 模式下 cookie 属 Shifter 域，仅供留档（mode 字段标明）。
func (r *runner) captureSession() {
	session := map[string]any{
		"platform":    "muse",
		"email":       r.in.Email,
		"mode":        r.mode(),
		"country":     r.in.Country,
		"exit_ip":     r.res.ExitIP,
		"exit_city":   r.res.ExitCity,
		"exit_org":    r.res.ExitOrg,
		"activated":   r.res.Activated,
		"captured_at": time.Now().UTC().Format(time.RFC3339),
	}
	if r.res.ActivationDetail != "" {
		session["activation"] = r.res.ActivationDetail
	}
	// 1) 全量 cookie（含 httpOnly）：NetworkGetAllCookies 一次拿全，避免按 URL 漏子域。
	all, err := proto.NetworkGetAllCookies{}.Call(r.p().Timeout(15 * time.Second))
	if err != nil {
		r.log("采集 cookie 失败: %v", err)
	} else {
		list := make([]map[string]any, 0, len(all.Cookies))
		parts := make([]string, 0, len(all.Cookies))
		have := map[string]bool{}
		for _, c := range all.Cookies {
			if !museCookieDomain(c.Domain) {
				continue
			}
			// 输出 Cookie-Editor / EditThisCookie 兼容格式（号池直接导入）：
			// domain/expirationDate/hostOnly/httpOnly/name/path/sameSite/secure/session/storeId/value。
			list = append(list, cookieEditorEntry(c))
			have[c.Name] = true
			if strings.TrimSpace(c.Name) != "" {
				parts = append(parts, c.Name+"="+c.Value)
			}
		}
		session["cookies"] = list
		session["cookie_header"] = strings.Join(parts, "; ")
		// 号池恢复登录态必需的 muse.ai 关键 cookie（缺了提前告警，避免出废号）。
		missing := make([]string, 0, 5)
		for _, n := range []string{"hatch_sess", "__Host-hatch_one_tap", "hatch_native_auth_device", "hatch_vml", "datr"} {
			if !have[n] {
				missing = append(missing, n)
			}
		}
		if len(missing) > 0 {
			r.log("WARN 采集到的 muse.ai cookie 缺少关键项: %v（共 %d 个）", missing, len(list))
		}
		r.log("已采集会话 cookie %d 个（仅 muse.ai/.muse.ai 域，%s 模式）", len(list), r.mode())
	}
	// 2) UA / 时区 / 屏幕 / 语言：顶层页面求值（与浏览器真实指纹一致）。
	if res, serr := r.p().Eval(`() => JSON.stringify({
		user_agent: navigator.userAgent,
		platform: navigator.platform,
		languages: navigator.languages,
		timezone: (() => { try { return Intl.DateTimeFormat().resolvedOptions().timeZone } catch (_) { return '' } })(),
		screen: { width: screen.width, height: screen.height },
		viewport: { width: innerWidth, height: innerHeight },
		dpr: devicePixelRatio,
	})`); serr == nil {
		var fp map[string]any
		if json.Unmarshal([]byte(res.Value.Str()), &fp) == nil {
			session["fingerprint"] = fp
			if ua, _ := fp["user_agent"].(string); ua != "" {
				session["user_agent"] = ua
			}
		}
	}
	r.res.Session = session
}

// cookieEditorEntry 把 CDP NetworkCookie 转成 Cookie-Editor / EditThisCookie 的导出格式。
// - hostOnly：CDP 以 "." 开头表示域 cookie，否则是 host-only；
// - sameSite：CDP 的 Strict/Lax/None 映射为 Cookie-Editor 的 strict/lax/no_restriction（未设置 null）；
// - session：无过期时间（Expires<=0）为会话 cookie，输出 session=true 且不带 expirationDate；
// - storeId：Cookie-Editor 保留字段，固定 null。
func cookieEditorEntry(c *proto.NetworkCookie) map[string]any {
	hostOnly := !strings.HasPrefix(c.Domain, ".")
	var sameSite any
	switch strings.ToLower(string(c.SameSite)) {
	case "strict":
		sameSite = "strict"
	case "lax":
		sameSite = "lax"
	case "none":
		sameSite = "no_restriction"
	default:
		sameSite = nil
	}
	session := c.Expires <= 0
	entry := map[string]any{
		"domain":   c.Domain,
		"hostOnly": hostOnly,
		"httpOnly": c.HTTPOnly,
		"name":     c.Name,
		"path":     c.Path,
		"sameSite": sameSite,
		"secure":   c.Secure,
		"session":  session,
		"storeId":  nil,
		"value":    c.Value,
	}
	if !session {
		entry["expirationDate"] = c.Expires
	}
	return entry
}

// museCookieDomain 只保留 muse.ai / .muse.ai 域的 cookie。号池恢复登录态只需要这些；
// 第三方像素域（twitter/linkedin/facebook…）的 datr / __cf_bm 等不导出，避免污染 cookie_header。
func museCookieDomain(domain string) bool {
	d := strings.ToLower(strings.TrimSpace(domain))
	return d == "muse.ai" || d == ".muse.ai"
}

// activationTimeout 等待工作区激活（云端 VM 分配）的最长时间：页面提示 "may take a few minutes"，
// 实测旧号补激活（重新登录后等 VM 就绪）要 5~6 分钟，留足余量设 10 分钟。
const activationTimeout = 10 * time.Minute

// workspaceProbe 是工作区激活验收的接口探测结果。
type workspaceProbe struct {
	CheckStatus   int
	CheckOK       bool
	SessionStatus string
	VMID          string
	Raw           string
}

// probeWorkspace 在 muse 页面上下文里调两个验收接口：
//
//	POST /api/auth/check → 200 且 ok:true（否则 403 hatchAdmissionInvalidated）
//	GET  /api/session    → 200 且 status:"assigned"（未激活时 status:"none"，无 vm_id）
//
// 在 muse frame 主世界执行（直连=顶层 muse.ai；Shifter=frame 经 Shifter 转发）。
func (r *runner) probeWorkspace() workspaceProbe {
	out := workspaceProbe{}
	f := museFrame(r.p())
	if f == nil {
		out.Raw = "no muse frame"
		return out
	}
	v, err := f.evalMain(`async () => {
		const o = {};
		try {
			const r1 = await fetch('/api/auth/check', {method: 'POST', headers: {'content-type': 'application/json'}, body: '{}', credentials: 'include'});
			o.checkStatus = r1.status;
			// 注意：不截断再解析——激活后 /api/session 响应有 1KB+（含 vms 数组、vm_id、endpoint_url），
			// 截断会变成非法 JSON，导致 status:"assigned" 识别不到。
			o.checkBody = (await r1.text()).slice(0, 8000);
		} catch (e) { o.checkErr = String(e); }
		try {
			const r2 = await fetch('/api/session', {credentials: 'include'});
			o.sessionStatus = r2.status;
			o.sessionBody = (await r2.text()).slice(0, 8000);
		} catch (e) { o.sessionErr = String(e); }
		return JSON.stringify(o);
	}`)
	if err != nil {
		out.Raw = "probe err: " + err.Error()
		return out
	}
	var raw struct {
		CheckStatus   int    `json:"checkStatus"`
		CheckBody     string `json:"checkBody"`
		SessionStatus int    `json:"sessionStatus"`
		SessionBody   string `json:"sessionBody"`
		CheckErr      string `json:"checkErr"`
		SessionErr    string `json:"sessionErr"`
	}
	if err := json.Unmarshal([]byte(v.Str()), &raw); err != nil {
		out.Raw = "parse err: " + trimFields(v.Str())
		return out
	}
	out.CheckStatus = raw.CheckStatus
	var chk map[string]any
	if json.Unmarshal([]byte(raw.CheckBody), &chk) == nil {
		if b, ok := chk["ok"].(bool); ok {
			out.CheckOK = b
		}
	}
	var sess map[string]any
	if json.Unmarshal([]byte(raw.SessionBody), &sess) == nil {
		if s, _ := sess["status"].(string); s != "" {
			out.SessionStatus = s
		}
		for _, k := range []string{"vm_id", "vmId", "vm"} {
			if vm, _ := sess[k].(string); vm != "" {
				out.VMID = vm
				break
			}
		}
	}
	short := func(s string, n int) string {
		s = trimFields(s)
		if len([]rune(s)) > n {
			s = string([]rune(s)[:n]) + "…"
		}
		return s
	}
	out.Raw = fmt.Sprintf("auth/check=%d ok=%v body=%s | session=%d status=%s vm=%s",
		raw.CheckStatus, out.CheckOK, short(raw.CheckBody, 120), raw.SessionStatus, out.SessionStatus, out.VMID)
	return out
}

// stepOnboarding 在 Muse 首次引导流程里推进一步：
//   - 有空的单行输入（起名/称呼）就填 first name；
//   - 有推进/跳过类按钮（Continue / Get started / Next / Skip / Not now…）就点一个；
//
// 不点授权 / 连接第三方 / 支付类按钮。
func (r *runner) stepOnboarding(ctx context.Context, f *frameRef) {
	filled := f.evalBool(`((name) => {
		const vis = e => !!(e.offsetWidth || e.offsetHeight || e.getClientRects().length);
		const ins = [...document.querySelectorAll('input[type="text"], input:not([type]), textarea')]
			.filter(e => vis(e) && !e.value && !/search|email|code/i.test((e.getAttribute('aria-label') || '') + ' ' + (e.placeholder || '') + ' ' + (e.name || '')));
		if (!ins.length) return false;
		const el = ins[0];
		el.focus();
		const proto = el.tagName === 'TEXTAREA' ? HTMLTextAreaElement.prototype : HTMLInputElement.prototype;
		const setter = Object.getOwnPropertyDescriptor(proto, 'value').set;
		setter.call(el, name);
		el.dispatchEvent(new Event('input', {bubbles: true}));
		el.dispatchEvent(new Event('change', {bubbles: true}));
		return true;
	})(` + jsArg(r.identity.First) + `)`)
	if filled {
		r.log("引导：已填名字输入框（%s）", r.identity.First)
		sleepCtx(ctx, 800*time.Millisecond)
	}
	for _, label := range []string{"Continue", "Get started", "Next", "Done", "Start", "Skip", "Not now", "Maybe later"} {
		if clickButtonInFrame(f, label, true) {
			r.log("引导：点了按钮「%s」", label)
			sleepCtx(ctx, 1500*time.Millisecond)
			return
		}
	}
}

// activateWorkspace 走完首次激活/引导流程并验收工作区（必须在注册时的同一浏览器 + 出口 IP 下）：
//
//	POST /api/auth/check → 200 且 ok:true
//	GET  /api/session    → 200 且 status:"assigned"（已拿到 vm_id）
//
// 成功返回 (true, 接口摘要)；超时/掉到年龄验证或等候名单返回 (false, 原因)。
func (r *runner) activateWorkspace(ctx context.Context) (bool, string) {
	deadline := time.Now().Add(activationTimeout)
	lastLog := time.Time{}
	var last workspaceProbe
	for time.Now().Before(deadline) && ctx.Err() == nil {
		f := museFrame(r.p())
		if f != nil {
			low := strings.ToLower(frameBodyText(f))
			// 掉到年龄验证/真人确认/等候名单/登录页：激活不可能完成，立刻返回失败原因。
			switch {
			case strings.Contains(low, "confirm your age") || strings.Contains(low, "confirm that you're human"):
				r.log("激活过程中出现验证挑战（年龄/真人确认），放弃激活")
				return false, "验证挑战: " + trimFields(frameBodyText(f))
			case strings.Contains(low, "join the waitlist") || strings.Contains(low, "isn't available in your country"):
				r.log("激活过程中出现等候名单，放弃激活")
				return false, "waitlist: " + trimFields(frameBodyText(f))
			}
			r.stepOnboarding(ctx, f)
		}
		p := r.probeWorkspace()
		last = p
		if p.CheckStatus == 200 && p.CheckOK && p.SessionStatus == "assigned" {
			r.log("工作区激活验收通过：auth/check 200 ok=true；session status=assigned vm=%s", p.VMID)
			return true, p.Raw
		}
		if time.Since(lastLog) > 10*time.Second {
			lastLog = time.Now()
			t := ""
			if f != nil {
				t = trimFields(frameBodyText(f))
			}
			r.log("等待工作区激活… 页面=%.80s | auth/check=%d ok=%v session=%s",
				t, p.CheckStatus, p.CheckOK, p.SessionStatus)
		}
		sleepCtx(ctx, 3*time.Second)
	}
	if ctx.Err() != nil {
		r.log("工作区激活被取消/中断: %s", last.Raw)
		return false, last.Raw
	}
	r.log("工作区激活超时（%v）: %s", activationTimeout, last.Raw)
	return false, last.Raw
}

// readInvite 读取 GET /api/hatch/invite（自己的邀请码 / 名额 / 是否已兑过）。
func (r *runner) readInvite() map[string]any {
	f := museFrame(r.p())
	if f == nil {
		return nil
	}
	v, err := f.evalMain(`async () => { try { const r = await fetch('/api/hatch/invite', {credentials:'include'}); return await r.text(); } catch (e) { return ''; } }`)
	if err != nil {
		return nil
	}
	var m map[string]any
	if json.Unmarshal([]byte(v.Str()), &m) != nil {
		return nil
	}
	return m
}

// revealInvite 调 POST /api/hatch/invite 生成/揭示自己的邀请码（幂等；只 GET 时未揭示的号 code 为 null）。
func (r *runner) revealInvite() {
	f := museFrame(r.p())
	if f == nil {
		return
	}
	_, _ = f.evalMain(`async () => { try { await fetch('/api/hatch/invite', {method:'POST', credentials:'include'}); } catch (e) {} return true; }`)
}

// applyInvite 把 /api/hatch/invite 的返回写进 Result（code/link/max_uses/use_count/has_redeemed）。
func (r *runner) applyInvite(inv map[string]any) {
	if inv == nil {
		return
	}
	if s, ok := inv["code"].(string); ok && s != "" {
		r.res.InviteCode = s
	}
	if s, ok := inv["invite_link"].(string); ok && s != "" {
		r.res.InviteLink = s
	}
	if v, ok := inv["max_uses"].(float64); ok {
		r.res.InviteMaxUses = int(v)
	}
	if v, ok := inv["use_count"].(float64); ok {
		r.res.InviteUseCount = int(v)
	}
	if b, ok := inv["has_redeemed_invite_code"].(bool); ok {
		r.res.InviteRedeemed = b
	}
}

// setupInvite 工作区激活后的邀请处理（必须在注册时的同一浏览器/出口下做）：
//  1. 揭示并读取自己的邀请码（POST /api/hatch/invite → GET），记录 code/链接/名额/已用次数；
//  2. 若本次带了推荐码（in.ReferrerCode）且本号还没兑过，兑换它：
//     POST /api/hatch/invite-code/redeem {code} → 双方各 +1B token（注册后 48h 内有效）；
//  3. 回读确认 has_redeemed_invite_code=true；自己的码若被隐藏则再揭示一次。
func (r *runner) setupInvite(ctx context.Context) {
	if museFrame(r.p()) == nil {
		r.log("邀请：页面无 muse frame，跳过邀请处理")
		return
	}
	r.revealInvite()
	sleepCtx(ctx, 800*time.Millisecond)
	inv := r.readInvite()
	if inv == nil {
		r.log("邀请：读取邀请信息失败，跳过")
		return
	}
	r.applyInvite(inv)
	r.log("邀请：自己的邀请码 %q（名额 %d/%d 已用）| 已兑过=%v",
		r.res.InviteCode, r.res.InviteUseCount, r.res.InviteMaxUses, r.res.InviteRedeemed)

	refCode := strings.TrimSpace(r.in.ReferrerCode)
	if refCode == "" {
		r.res.InviteDetail = "no-referrer"
		return
	}
	if r.res.InviteRedeemed {
		r.log("邀请：本号已兑过邀请码，跳过兑换")
		r.res.InviteDetail = "already-redeemed"
		return
	}
	if strings.EqualFold(refCode, r.res.InviteCode) {
		r.log("邀请：推荐码与自己的邀请码相同，跳过兑换")
		r.res.InviteDetail = "same-code"
		return
	}
	r.log("邀请：兑换推荐码 %s（推荐人 %s）", refCode, r.in.ReferrerEmail)
	body := `{"code":` + jsArg(refCode) + `,"supportsRedemptionStatus":true}`
	f := museFrame(r.p())
	detail := ""
	if v, err := f.evalMain(`async () => { try { const r = await fetch('/api/hatch/invite-code/redeem', {method:'POST', headers:{'Content-Type':'application/json'}, credentials:'include', body: ` + jsArg(body) + `}); return r.status + ' ' + (await r.text()).slice(0, 300); } catch (e) { return 'ERR ' + e; } }`); err != nil {
		detail = "redeem err: " + err.Error()
	} else {
		detail = trimFields(v.Str())
	}
	r.log("邀请：兑换返回 %s", detail)
	r.res.InviteDetail = detail
	sleepCtx(ctx, 1500*time.Millisecond)
	// 回读确认
	if inv2 := r.readInvite(); inv2 != nil {
		r.applyInvite(inv2)
		if r.res.InviteRedeemed {
			r.res.ReferredBy = r.in.ReferrerEmail
			r.log("邀请：兑换成功（has_redeemed_invite_code=true），推荐人 %s 与本号各 +1B token", r.in.ReferrerEmail)
		} else {
			r.log("邀请：回读仍未显示已兑换（has_redeemed_invite_code=false）")
		}
	}
	// 兑换后自己的邀请码可能被隐藏，再揭示一次保证导出有码。
	if r.res.InviteCode == "" {
		r.revealInvite()
		sleepCtx(ctx, 800*time.Millisecond)
		if inv3 := r.readInvite(); inv3 != nil {
			r.applyInvite(inv3)
		}
	}
}

// dismissOIDCDeadPage 处理 Meta OIDC 回调错误页（auth.meta.com 的
// "Sorry, something went wrong..."）：
//   - Shifter 模式：点顶栏「后退」；
//   - 直连模式：没有 Shifter 顶栏，点错误页里的 "Go Back" 链接/按钮。
//
// 返回 true 表示已点（调用方稍等后继续循环）。
func (r *runner) dismissOIDCDeadPage(ctx context.Context) bool {
	cb := findFrameByURL(r.p(), "auth.meta.com")
	if cb == nil {
		return false
	}
	low := strings.ToLower(frameBodyText(cb))
	if !strings.Contains(low, "something went wrong") && !strings.Contains(low, "sorry") {
		return false
	}
	r.log("命中 OIDC 回调错误页 -> 点返回")
	if clickBack(r.p()) {
		sleepCtx(ctx, 5*time.Second)
		return true
	}
	// 直连模式：错误页在自己的 iframe 里，点页面上的 Go Back。
	if cb.evalBool(`(() => {
		const vis = e => !!(e.offsetWidth || e.offsetHeight || e.getClientRects().length);
		const go = [...document.querySelectorAll('a,button,[role="button"]')]
			.find(e => vis(e) && /^(go back|返回|返回上一页)$/i.test((e.innerText || '').trim()));
		if (!go) return false;
		go.click();
		return true;
	})()`) {
		sleepCtx(ctx, 5*time.Second)
		return true
	}
	return false
}

// waitFrame 等某个 JS 探针连续两次命中（对应 wait_frame）。
// 等待期间一旦出现明确拒绝（如「你目前无法创建新账户」「验证码不正确」）立即返回错误，
// 不再傻等到超时——否则拒绝会被报成"profile-form 超时未出现"，看不出真实原因。
func (r *runner) waitFrame(ctx context.Context, js, label string, timeout time.Duration) (*frameRef, error) {
	deadline := time.Now().Add(timeout)
	hits := 0
	netRetries := 0
	for time.Now().Before(deadline) && ctx.Err() == nil {
		if re := detectRefusal(r.p(), false); refusalFatal(re) {
			r.log("等待 %s 时命中拒绝态: %s / %q", label, re.Code, re.Matched)
			return nil, re
		}
		// 页面红字 "We couldn't complete that request. Try again."：请求未完成（非硬拒），
		// 立刻返回可重试错误，交给 producer 换出口重试，不空等。
		if cur := museFrame(r.p()); cur != nil {
			low := strings.ToLower(frameBodyText(cur))
			// 线上实测的三种红字提示（都不是硬拒；可原地重点 Confirm / 换出口重试）：
			//   "We couldn't complete that request. Try again."（验证码/资料提交瞬时失败）
			//   "We couldn't complete your login. Try again."  （验证码确认失败，页面仍停在验证码页）
			//   "Check what you entered and try again."        （验证码不对）
			hit := ""
			switch {
			case strings.Contains(low, "couldn't complete that request") || strings.Contains(low, "couldn’t complete that request") ||
				strings.Contains(low, "couldn't complete this request"):
				hit = "couldn't complete that request"
			case strings.Contains(low, "couldn't complete your login") || strings.Contains(low, "couldn’t complete your login"):
				hit = "couldn't complete your login"
			case strings.Contains(low, "check what you entered and try again"):
				hit = "check what you entered and try again"
			}
			if hit != "" {
				r.log("等待 %s 时页面提示：%s", label, hit)
				return nil, fmt.Errorf("%w: %s", ErrRequestTransient, hit)
			}
		}
		// 资料等待阶段可能出现的两种「非资料页」：
		//  1) 老邮箱（已有 Meta 账号）验证码后会先出「Continue with your Meta Account」选择页，
		//     自动点 Continue 用已有账号；
		//  2) 点完 Continue 后 Meta 可能先跳 OIDC 错误页，像落地阶段那样点返回。
		// 若因此直接到了落地页（disclosure/waitlist/年龄验证/登录页），提前返回交给落地判定。
		if label == "profile-form" {
			if r.clickContinueWithMeta(ctx) {
				r.log("资料等待期间出现「Continue with your Meta Account」，点 Continue 用已有账号")
				sleepCtx(ctx, 2*time.Second)
				continue
			}
			if r.dismissOIDCDeadPage(ctx) {
				continue
			}
			if st, _ := r.classifyNow(); st == "ready" || st == "waitlist" || st == "challenge" || st == "refused" || st == "login" {
				r.log("资料等待期间已到页面: %s（无资料表单）", st)
				return nil, nil
			}
		}
		// 流程中段（邮箱/验证码可能已提交）遇到代理网络错误页：在同一个浏览器里重载恢复，
		// 保留 cookie 与 Meta 会话；整轮重来会丢会话，而且 Meta 未必给同一邮箱重发验证码。
		if code := chromeNetErrorCode(bodyText(r.p())); code != "" {
			if netRetries >= 3 {
				return nil, fmt.Errorf("%w: %s (%s)", ErrProxyNavigation, code, trimFields(topURL(r.p())))
			}
			netRetries++
			r.log("等待 %s 时命中网络错误页 %s（%s），重新加载恢复（第 %d/3 次）",
				label, code, trimFields(topURL(r.p())), netRetries)
			_ = rod.Try(func() { _ = r.p().Timeout(60 * time.Second).Reload() })
			sleepCtx(ctx, 3*time.Second)
			continue
		}
		f := museFrame(r.p())
		if f != nil && f.evalBool(js) {
			hits++
			if hits >= 2 {
				r.log("[%s] 就绪（%v）", label, timeout-time.Until(deadline))
				return f, nil
			}
		} else {
			hits = 0
		}
		sleepCtx(ctx, 1500*time.Millisecond)
	}
	frameTxt := ""
	if cur := museFrame(r.p()); cur != nil {
		frameTxt = trimFields(frameBodyText(cur))
	}
	r.log("[%s] 超时未出现（URL: %s | 顶层: %.80s | 内容 frame: %.100s）",
		label, trimFields(topURL(r.p())), trimFields(bodyText(r.p())), frameTxt)
	return nil, nil
}

// focusInput 在 frame 里聚焦某个输入框，返回是否成功。
func focusInput(f *frameRef, sel string) bool {
	expr := `((sel) => {
		const visible = e => !!(e.offsetWidth || e.offsetHeight || e.getClientRects().length);
		const els = [...document.querySelectorAll(sel)];
		const el = els.find(visible) || els[0];
		if (!el) return false;
		el.focus();
		return true;
	})(` + jsArg(sel) + `)`
	return f.evalBool(expr)
}

// readInputValue 读输入框当前值。
func readInputValue(f *frameRef, sel string) string {
	expr := `((sel) => {
		const visible = e => !!(e.offsetWidth || e.offsetHeight || e.getClientRects().length);
		const els = [...document.querySelectorAll(sel)];
		const el = els.find(visible) || els[0];
		return el ? el.value : '';
	})(` + jsArg(sel) + `)`
	v, err := f.eval(expr)
	if err != nil {
		return ""
	}
	return v.Str()
}

// setInputValue 原生 setter + input/change 事件兜底（React 受控组件）。
func setInputValue(f *frameRef, sel, value string) {
	expr := `((sel, v) => {
		const visible = e => !!(e.offsetWidth || e.offsetHeight || e.getClientRects().length);
		const els = [...document.querySelectorAll(sel)];
		const el = els.find(visible) || els[0];
		if (!el) return false;
		el.focus();
		const setter = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value').set;
		setter.call(el, v);
		el.dispatchEvent(new Event('input', { bubbles: true }));
		el.dispatchEvent(new Event('change', { bubbles: true }));
		return true;
	})(` + jsArg(sel) + `, ` + jsArg(value) + `)`
	_, _ = f.eval(expr)
}

// clearKeys Ctrl+A + Delete（真实按键）。
func (r *runner) clearKeys() {
	_ = r.p().Keyboard.Press(input.ControlLeft)
	_ = r.p().Keyboard.Press(input.Key('a'))
	_ = r.p().Keyboard.Release(input.Key('a'))
	_ = r.p().Keyboard.Release(input.ControlLeft)
	_ = r.p().Keyboard.Press(input.Backspace)
	_ = r.p().Keyboard.Release(input.Backspace)
}

// typeExact 往输入框填值并回读校验（对应 type_exact）。
// 说明：CDP 键盘事件进不了 Shifter 的 iframe（实测 Keyboard.Type 写不进值），
// 因此改为「真实鼠标点击输入框（解锁 React 交互态）+ native setter 写值」，
// 每轮写后回读，不一致就重试。
func (r *runner) typeExact(ctx context.Context, f *frameRef, sel, target string) bool {
	// 直连模式：输入框在顶层文档里，CDP 键盘事件能直接送达——用真实逐字输入，
	// 触发完整的 keydown/keypress/input 事件，比 native setter 更像真人操作。
	if r.direct() {
		if r.typeByKeyboard(ctx, f, sel, target) {
			return true
		}
		r.log("键盘输入没成功，回退 native setter")
	}
	for round := 0; round < 4; round++ {
		if ctx.Err() != nil {
			return false
		}
		if round == 0 {
			r.realClickInput(f, sel)
		}
		setInputValue(f, sel, target)
		sleepCtx(ctx, 350*time.Millisecond)
		if readInputValue(f, sel) == target {
			r.log("填值校验通过（第%d轮）", round+1)
			return true
		}
		r.log("WARN 第%d轮填值不符: %q", round+1, readInputValue(f, sel))
		r.realClickInput(f, sel)
		sleepCtx(ctx, 300*time.Millisecond)
	}
	return false
}

// typeByKeyboard 用 CDP 真实键盘逐字输入并回读校验（仅直连模式可用：
// Shifter 的 iframe 里 CDP 键盘事件进不去）。
func (r *runner) typeByKeyboard(ctx context.Context, f *frameRef, sel, target string) bool {
	for round := 0; round < 2; round++ {
		if ctx.Err() != nil {
			return false
		}
		r.realClickInput(f, sel)
		sleepCtx(ctx, 350*time.Millisecond)
		r.clearKeys()
		sleepCtx(ctx, 200*time.Millisecond)
		for _, ch := range target {
			_ = r.p().Keyboard.Type(input.Key(ch))
			sleepCtx(ctx, 80*time.Millisecond)
		}
		sleepCtx(ctx, 400*time.Millisecond)
		if readInputValue(f, sel) == target {
			r.log("键盘逐字输入校验通过（第%d轮）", round+1)
			return true
		}
		r.log("WARN 键盘输入第%d轮不一致: %q", round+1, readInputValue(f, sel))
	}
	return false
}

// continueLabelJS 返回匹配「继续/Continue」按钮的 JS 谓词片段（内联用）。
const continueMatch = `((e.innerText || '').trim() === 'Continue' || (e.innerText || '').trim() === '继续')`

// continueDisabled Continue 按钮是否缺失或禁用（对应 continue_disabled）。
func continueDisabled(f *frameRef) bool {
	expr := `(() => {
		const visible = e => !!(e.offsetWidth || e.offsetHeight || e.getClientRects().length);
		const btn = [...document.querySelectorAll('button')]
			.find(e => visible(e) && ` + continueMatch + `);
		if (!btn) return true;
		return !!btn.disabled;
	})()`
	return f.evalBool(expr)
}

// realClickInput 用顶层页的真实鼠标点击 frame 内某输入框的中心。
// Muse 的「继续」按钮在首次真实用户交互之前一直是 disabled 的，
// 只靠 JS focus 或 Keyboard 输入不会解除（实测）。
func (r *runner) realClickInput(f *frameRef, sel string) bool {
	v, err := f.eval(`((sel) => {
		const els = [...document.querySelectorAll(sel)];
		const el = els.find(e => e.offsetWidth) || els[0];
		if (!el) return null;
		el.scrollIntoView({block: 'center'});
		const r = el.getBoundingClientRect();
		return [r.x + r.width/2, r.y + r.height/2];
	})(` + jsArg(sel) + `)`)
	if err != nil {
		return false
	}
	arr := v.Arr()
	if len(arr) != 2 {
		return false
	}
	x, y := arr[0].Num(), arr[1].Num()
	// 顶层页里 iframe 的偏移（service iframe 嵌在 web.p.shifter.io 的 index 里，
	// 顶层只能看到最外层那个 iframe；它一般铺满整个视口，偏移取它的矩形即可）。
	if off, e := r.p().Eval(`() => {
		const fr = [...document.querySelectorAll('iframe')].find(f => (f.src||'').includes('shifter.io'));
		if (!fr) return [0, 0];
		const r = fr.getBoundingClientRect();
		return [r.x, r.y];
	}`); e == nil {
		if o := off.Value.Arr(); len(o) == 2 {
			x += o[0].Num()
			y += o[1].Num()
		}
	}
	_ = r.p().Mouse.MoveTo(proto.NewPoint(x-50, y-20))
	_ = r.p().Mouse.MoveLinear(proto.NewPoint(x, y), 8)
	time.Sleep(100 * time.Millisecond)
	_ = r.p().Mouse.Down(proto.InputMouseButtonLeft, 1)
	time.Sleep(60 * time.Millisecond)
	_ = r.p().Mouse.Up(proto.InputMouseButtonLeft, 1)
	time.Sleep(300 * time.Millisecond)
	return true
}

// fillEmailUntilReady 填邮箱后等 Continue 变可用；掉了重填（对应 fill_email_until_ready）。
// 说明：Muse 的「继续」按钮在首次真实用户交互前是 disabled；且 CDP 键盘事件
// 进不了该 iframe 的输入框，所以这里用「真实鼠标点击 + native setter」的组合。
func (r *runner) fillEmailUntilReady(ctx context.Context, f *frameRef) bool {
	r.realClickInput(f, emailInputSel)
	sleepCtx(ctx, 600*time.Millisecond)
	for round := 0; round < 6; round++ {
		if ctx.Err() != nil {
			return false
		}
		if r.direct() {
			// 直连时用真实键盘逐字输入（keydown/keypress/input 全齐），更像真人
			r.typeExact(ctx, f, emailInputSel, r.in.Email)
		} else {
			setInputValue(f, emailInputSel, r.in.Email)
		}
		sleepCtx(ctx, 400*time.Millisecond)
		if readInputValue(f, emailInputSel) != r.in.Email {
			r.log("第%d轮：输入没成功", round+1)
			sleepCtx(ctx, 1500*time.Millisecond)
			continue
		}
		// 直连键盘输入后 Continue 仍不可用：用 native setter 清空再填 + input/change 事件兜底一次
		// （极少数情况下键盘事件没把值同步进 React 受控状态，按钮一直 disabled）。
		if r.direct() && round < 2 {
			sleepCtx(ctx, 500*time.Millisecond)
			if continueDisabled(f) {
				setInputValue(f, emailInputSel, "")
				sleepCtx(ctx, 150*time.Millisecond)
				setInputValue(f, emailInputSel, r.in.Email)
				sleepCtx(ctx, 300*time.Millisecond)
			}
		}
		ready := false
		for i := 0; i < 15; i++ {
			if !continueDisabled(f) {
				r.log("Continue 已可用（第%d轮，等待 %ds）", round+1, i*2)
				ready = true
				break
			}
			sleepCtx(ctx, 2*time.Second)
			if readInputValue(f, emailInputSel) != r.in.Email {
				r.log("第%d轮：等待期间输入被清空，重填", round+1)
				break
			}
		}
		if ready {
			return true
		}
		r.log("第%d轮：Continue 未就绪", round+1)
		r.realClickInput(f, emailInputSel)
		sleepCtx(ctx, 600*time.Millisecond)
	}
	return false
}

// submit 回车提交，不行再点 Continue，各轮询 12×1s 等验证码页。
func (r *runner) submit(ctx context.Context, f *frameRef) bool {
	focusInput(f, emailInputSel)
	_ = r.p().Keyboard.Type(input.Enter)
	r.log("已按回车提交")
	if r.pollCodePage(ctx, 12) {
		return true
	}
	clickButtonInFrame(f, "Continue|继续", true)
	r.log("回车没进验证码页，改点 Continue")
	return r.pollCodePage(ctx, 12)
}

func (r *runner) pollCodePage(ctx context.Context, rounds int) bool {
	for i := 0; i < rounds; i++ {
		if ctx.Err() != nil {
			return false
		}
		time.Sleep(time.Second)
		if cf := museFrame(r.p()); cf != nil && cf.evalBool(codeJS) {
			return true
		}
	}
	return false
}

// clickButtonInFrame 在 frame 内点文案匹配的按钮；text 可用 "|" 分隔多个候选
// （如 "Continue|继续"），exact=true 表示必须整体相等。
func clickButtonInFrame(f *frameRef, text string, exact bool) bool {
	labels := strings.Split(text, "|")
	predParts := make([]string, 0, len(labels))
	for _, lb := range labels {
		if exact {
			predParts = append(predParts, "(e.innerText || '').trim() === "+jsArg(lb))
		} else {
			predParts = append(predParts, "(e.innerText || '').trim().includes("+jsArg(lb)+")")
		}
	}
	match := "(" + strings.Join(predParts, " || ") + ")"
	expr := `(() => {
		const visible = e => !!(e.offsetWidth || e.offsetHeight || e.getClientRects().length);
		const btn = [...document.querySelectorAll('button')]
			.find(e => visible(e) && ` + match + `);
		if (!btn) return false;
		btn.click();
		return true;
	})()`
	return f.evalBool(expr)
}

// pickOption 开下拉并点精确选项；values 是多个可接受文案（如 "10 月"/"10"/"October"）。
// 页面同时有原生 <select>（隐藏）和 role=combobox 的按钮：直接改原生 select 最稳，
// 改完派发 input/change；不行再走“点开下拉→找选项→点掉”的旧路径，最后键盘兜底。
func (r *runner) pickOption(ctx context.Context, f *frameRef, label, value string) {
	labels := strings.Split(label, "|")
	values := strings.Split(value, "|")

	selectExpr := `((labels, vals) => {
		const norm = s => (s || '').replace(/\s+/g, '');
		for (const lb of labels) {
			const btn = document.querySelector('[role="combobox"][aria-label="' + lb + '"]');
			if (!btn) continue;
			// 找到与按钮同容器（或相邻）的原生 select
			let container = btn.parentElement;
			let sel = null;
			for (let i = 0; i < 4 && container && !sel; i++) {
				sel = container.querySelector('select');
				container = container.parentElement;
			}
			if (!sel) continue;
			const opts = [...sel.options];
			let opt = null;
			for (const v of vals) {
				const nv = norm(v);
				opt = opts.find(o => norm(o.textContent) === nv || norm(o.value) === nv);
				if (opt) break;
			}
			if (!opt) continue;
			sel.value = opt.value;
			sel.dispatchEvent(new Event('input', {bubbles: true}));
			sel.dispatchEvent(new Event('change', {bubbles: true}));
			return 'select';
		}
		return '';
	})(` + jsArg(labels) + `, ` + jsArg(values) + `)`
	if v, err := f.eval(selectExpr); err == nil && v.Str() == "select" {
		time.Sleep(250 * time.Millisecond)
		return
	}

	openExpr := `((labels) => {
		for (const lb of labels) {
			const el = document.querySelector('[role="combobox"][aria-label="' + lb + '"]') || document.querySelector('[aria-label="' + lb + '"]');
			if (!el) continue;
			el.click();
			return true;
		}
		return false;
	})(` + jsArg(labels) + `)`
	if !f.evalBool(openExpr) {
		return
	}
	time.Sleep(300 * time.Millisecond)

	optionExpr := `((vals) => {
		const norm = s => (s || '').replace(/\s+/g, '');
		const opts = [...document.querySelectorAll('[role="option"],[role="menuitem"],li')];
		for (const v of vals) {
			const nv = norm(v);
			const el = opts.find(e => norm(e.innerText) === nv);
			if (el) { el.scrollIntoView({block: 'center'}); el.click(); return 'clicked'; }
		}
		const lb = [...document.querySelectorAll('[role="listbox"],div,ul')]
			.find(e => e.scrollHeight > e.clientHeight + 30 && e.querySelector('[role="option"]'));
		if (lb) { lb.scrollTop += Math.max(120, lb.clientHeight * 0.8); return 'scrolled'; }
		return 'none';
	})(` + jsArg(values) + `)`
	for round := 0; round < 30; round++ {
		if ctx.Err() != nil {
			return
		}
		v, err := f.eval(optionExpr)
		if err == nil && v.Str() == "clicked" {
			time.Sleep(300 * time.Millisecond)
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	// 兜底：typeahead + 回车（结果交给 readCombos 回读校验）。
	for _, lb := range labels {
		if focusInput(f, `[role="combobox"][aria-label="`+lb+`"]`) || focusInput(f, `[aria-label="`+lb+`"]`) {
			break
		}
	}
	for _, ch := range values[0] {
		_ = r.p().Keyboard.Type(input.Key(ch))
		time.Sleep(80 * time.Millisecond)
	}
	_ = r.p().Keyboard.Type(input.Enter)
	time.Sleep(300 * time.Millisecond)
	_ = r.p().Keyboard.Press(input.Escape)
	_ = r.p().Keyboard.Release(input.Escape)
}

// readCombos 回读 月/日/年 三个下拉的当前文案（中英双语，aria-label 找 combobox 按钮）。
// 返回去掉空白后的纯数字或文案，如 ["10","15","2002"]。
func (r *runner) readCombos(f *frameRef) []string {
	expr := `(() => {
		const labels = ['Month|月', 'Day|日', 'Year|年'].map(s => s.split('|'));
		return labels.map(opts => {
			for (const lb of opts) {
				const btn = document.querySelector('[role="combobox"][aria-label="' + lb + '"]');
				if (btn) return (btn.innerText || '').replace(/\s+/g, '');
				const el = document.querySelector('[aria-label="' + lb + '"]');
				if (el) return (el.innerText || el.value || '').replace(/\s+/g, '');
			}
			return null;
		});
	})()`
	v, err := f.eval(expr)
	if err != nil || v.Nil() {
		return nil
	}
	arr := v.Arr()
	out := make([]string, 0, len(arr))
	for _, item := range arr {
		if item.Nil() {
			out = append(out, "")
		} else {
			out = append(out, normalizeMonthDay(item.Str()))
		}
	}
	return out
}

// normalizeMonthDay 把下拉文案归一成数字：中文页 "10月" → "10"，英文页 "October" → "10"，
// "15" 保持原样。英文页的月份下拉显示的是月份名，不做归一的话回读永远对不上数字期望。
func normalizeMonthDay(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimSpace(strings.TrimSuffix(s, "月"))
	s = strings.TrimSpace(strings.TrimSuffix(s, "日"))
	for name, num := range Months {
		if strings.EqualFold(s, name) {
			return strings.TrimLeft(num, "0")
		}
	}
	return s
}

// profileActionSel 资料页主按钮文案（Meta 各步骤/语言不一，按词表匹配）。
const profileActionSel = "Confirm|确认|Next|下一步|Continue|继续"

// hasNameInputs 当前资料页是否出现姓名输入框。
func hasNameInputs(f *frameRef) bool {
	return f.evalBool(`(() => {
		const vis = e => !!(e.offsetWidth || e.offsetHeight || e.getClientRects().length);
		return [...document.querySelectorAll('input')].some(e => vis(e) &&
			/first name|last name|名|姓/i.test((e.getAttribute('aria-label') || '') + ' ' + (e.placeholder || '')));
	})()`)
}

// hasBirthdayCombos 当前资料页是否有生日三列。
func hasBirthdayCombos(f *frameRef) bool {
	return f.evalBool(`(() => ['Month', 'Day', 'Year'].every(a =>
		document.querySelector('[role="combobox"][aria-label="' + a + '"]') ||
		document.querySelector('[aria-label="' + a + '"]')))()`)
}

// anyActionEnabled 资料页主按钮（Confirm/Next/继续）是否存在且可用。
func anyActionEnabled(f *frameRef) bool {
	return f.evalBool(`(() => {
		const vis = e => !!(e.offsetWidth || e.offsetHeight || e.getClientRects().length);
		const labels = ['Confirm', '确认', 'Next', '下一步', 'Continue', '继续'];
		const btn = [...document.querySelectorAll('button')].find(e => vis(e) &&
			labels.some(l => (e.innerText || '').trim().includes(l)));
		if (!btn) return false;
		return !btn.disabled;
	})()`)
}

// fillBirthday 填生日三列并回读校验（月份中英/数字都能对上）。
func (r *runner) fillBirthday(ctx context.Context, pf *frameRef) bool {
	want := []string{strings.TrimLeft(Months[r.identity.Month], "0"), r.identity.Day, r.identity.Year}
	wantValues := [3][]string{
		{r.identity.Month, want[0], want[0] + " 月"},
		{r.identity.Day},
		{r.identity.Year},
	}
	for attempt := 0; attempt < 3; attempt++ {
		for i := range birthdayLabels {
			r.pickOption(ctx, pf, birthdayLabels[i], strings.Join(wantValues[i], "|"))
		}
		sleepCtx(ctx, 700*time.Millisecond)
		got := r.readCombos(pf)
		r.log("回读 %v (第%d次)", got, attempt+1)
		if len(got) == 3 && got[0] == want[0] && got[1] == want[1] && got[2] == want[2] {
			return true
		}
	}
	return false
}

// acceptTerms 处理 Muse 条款同意页：打开 "Agree to all" 开关，再点 "I agree"。
// 页面结构（2026-12-16 实测 KR 流程）：一组开关行 + 底部 "I agree" 按钮（未全开时 disabled）。
func (r *runner) acceptTerms(ctx context.Context, f *frameRef) bool {
	toggleAll := `(() => {
		const vis = e => !!(e.offsetWidth || e.offsetHeight || e.getClientRects().length);
		const norm = s => (s || '').replace(/\s+/g, ' ').trim();
		const cands = [...document.querySelectorAll('div,label,section,li')]
			.filter(e => vis(e) && norm(e.innerText).startsWith('Agree to all'));
		cands.sort((a, b) => norm(a.innerText).length - norm(b.innerText).length);
		for (const c of cands) {
			const sw = c.querySelector('[role="switch"],[role="checkbox"],input[type="checkbox"],button');
			if (sw && vis(sw)) {
				if (sw.getAttribute('aria-checked') !== 'true' && !sw.checked) sw.click();
				return true;
			}
		}
		return false;
	})()`
	clickAgree := `(() => {
		const vis = e => !!(e.offsetWidth || e.offsetHeight || e.getClientRects().length);
		const norm = s => (s || '').replace(/\s+/g, ' ').trim();
		const btn = [...document.querySelectorAll('button,[role="button"]')]
			.filter(vis).find(e => norm(e.innerText) === 'I agree');
		if (!btn || btn.disabled || btn.getAttribute('aria-disabled') === 'true') return false;
		btn.click();
		return true;
	})()`
	for attempt := 0; attempt < 3; attempt++ {
		if ctx.Err() != nil {
			return false
		}
		_ = f.evalBool(toggleAll)
		sleepCtx(ctx, 1200*time.Millisecond)
		if f.evalBool(clickAgree) {
			r.log("已勾选 Agree to all 并点 I agree（第%d次）", attempt+1)
			return true
		}
		// 备选：逐个打开所有开关（有些版本 Agree to all 不是独立开关）
		_ = f.evalBool(`(() => {
			const vis = e => !!(e.offsetWidth || e.offsetHeight || e.getClientRects().length);
			for (const sw of document.querySelectorAll('[role="switch"],[role="checkbox"],input[type="checkbox"]')) {
				if (vis(sw) && sw.getAttribute('aria-checked') !== 'true' && !sw.checked) sw.click();
			}
			return true;
		})()`)
		sleepCtx(ctx, 1200*time.Millisecond)
	}
	return false
}

// exitInfo 是一次出口探测的结果。
type exitInfo struct {
	IP      string `json:"ip"`
	City    string `json:"city"`
	Org     string `json:"org"`
	Country string `json:"country"`
}

// measureExitIP 在承载 muse 内容的 frame 里查出口 IP（对应 get_exit_ip）。
// 走 Shifter 时测到的是 Shifter 的出口；直连时测到的是渠道代理的出口——
// 两种情况下它都是「目标站点看到的 IP」，因此都可用于查重。
func (r *runner) measureExitIP() *exitInfo {
	f := museFrame(r.p())
	if f == nil {
		return nil
	}
	// 必须在主世界求值：隔离世界的 fetch 绕过 Shifter 的代理改写，测到的是本机出口
	// （详见 frames.go evalMain 的注释）。
	v, err := f.evalMain(`async () => {
		const resp = await fetch('https://ipinfo.io/json', {cache: 'no-store'});
		return await resp.text();
	}`)
	if err != nil {
		r.log("查 IP 失败: %v", err)
		return nil
	}
	var info exitInfo
	if err := json.Unmarshal([]byte(v.Str()), &info); err != nil || info.IP == "" {
		r.log("查 IP 失败: %v", err)
		return nil
	}
	return &info
}

// ensureExitIP 保证本次会话的出口 IP 没被用过（对应 ensure_unique_exit_ip）。
//   - 没配置查重存储时只记录（保持旧行为）；
//   - 重复且是 Shifter 模式：点「结束会话」重开，最多换 3 次；
//   - 重复且是直连模式：出口由代理决定，本函数换不了 → 返回 ErrIPReused，
//     由 producer 换一个代理重新跑。
func (r *runner) ensureExitIP(ctx context.Context) error {
	store := r.in.ExitIPs
	for attempt := 0; attempt < 4; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		info := r.measureExitIP()
		if info == nil {
			r.log("拿不到出口 IP，跳过查重")
			return nil
		}
		// Shifter 出口池里混着机房/云/移动运营商 IP，线上实测这类出口基本必被拒或进等候名单。
		// 在提交邮箱之前就换会话（最多 2 次），不浪费邮箱。
		if !r.direct() && attempt < 2 {
			if why := shifterEgressRisk(info.Org); why != "" {
				r.log("出口 %s（%s）风险高（%s），结束会话换一个", info.IP, info.Org, why)
				if r.rotateShifterSession(ctx) {
					continue
				}
			}
		}
		if store == nil || !store.Used(info.IP) {
			r.res.ExitIP, r.res.ExitCity, r.res.ExitOrg = info.IP, info.City, info.Org
			r.log("出口 IP: %s / %s / %s（%s，未使用过）", info.IP, info.City, info.Org, r.mode())
			if store != nil {
				rec := ExitIP{IP: info.IP, Country: info.Country, City: info.City,
					Org: info.Org, Mode: r.mode()}
				if err := store.Record(rec); err != nil {
					r.log("记录出口 IP 失败: %v", err)
				}
			}
			return nil
		}
		r.log("出口 IP %s 已被使用过（第 %d/3 次）", info.IP, attempt+1)
		if r.direct() {
			return ErrIPReused
		}
		if !r.rotateShifterSession(ctx) {
			return ErrIPReused
		}
	}
	return ErrIPReused
}

// shifterEgressRisk 判断 Shifter 出口是否属于已知高危类型（机房/云/移动运营商）。
// 只看运营商名，命中返回中文原因，否则返回空串。
func shifterEgressRisk(org string) string {
	low := strings.ToLower(org)
	if low == "" {
		return ""
	}
	datacenter := []string{
		"cloudflare", "datacamp", "m247", "amazon", "aws", "microsoft", "azure",
		"digitalocean", "ovh", "hetzner", "oracle", "vultr", "linode", "akamai",
		"leaseweb", "choopa", "colo", "datacenter", "data center", "hosting",
	}
	// Google Fiber 是住宅宽带（Shifter US 出过，实测可用）；Google Cloud 才算机房。
	if strings.Contains(low, "google") && !strings.Contains(low, "google fiber") {
		return "机房/云出口(google)"
	}
	for _, k := range datacenter {
		if strings.Contains(low, k) {
			return "机房/云出口(" + k + ")"
		}
	}
	// 移动运营商：NTT DOCOMO(AS9605) / T-Mobile / Vodafone 等。注意 NTT DOCOMO BUSINESS
	// (AS4713) 是固网宽带，别误伤。
	if strings.Contains(low, "ntt docomo, inc") || strings.Contains(low, "ntt docomo inc") {
		return "NTT DOCOMO 移动出口"
	}
	for _, k := range []string{"t-mobile", "vodafone", "cellular", "mobile", "wireless"} {
		if strings.Contains(low, k) {
			return "移动运营商(" + k + ")"
		}
	}
	return ""
}

// rotateShifterSession 结束当前 Shifter 会话并重开，尝试换一个出口 IP。
func (r *runner) rotateShifterSession(ctx context.Context) bool {
	r.log("结束当前 Shifter 会话并重开，尝试换出口…")
	if !endSession(r.p()) {
		r.log("找不到「结束会话」按钮，无法换会话")
		return false
	}
	sleepCtx(ctx, 2500*time.Millisecond)
	gotoURL(r.p(), buildURL(targetSite, r.in.Country), 90*time.Second)
	sleepCtx(ctx, 2500*time.Millisecond)
	ok, err := handleGate(ctx, r.p(), 120*time.Second, r.in)
	return ok && err == nil
}

// direct 是否直连模式（不经 Shifter，出口即渠道代理）。
func (r *runner) direct() bool { return r.in.Direct }

// mode 当前运行模式名，写进日志与 AuthJSON。
func (r *runner) mode() string {
	if r.direct() {
		return "direct"
	}
	return "shifter"
}

// classifyNow 对当前 muse frame 做一次落地判定。
func (r *runner) classifyNow() (string, string) {
	best, bestTxt := "unknown", ""
	order := map[string]int{"login": 1, "ready": 2, "waitlist": 2, "challenge": 3, "refused": 4}
	consider := func(u, txt string) {
		st, t := classifyLanding(u, txt)
		if st == "unknown" {
			if bestTxt == "" && t != "" {
				bestTxt = t
			}
			return
		}
		if best == "unknown" || order[st] > order[best] {
			best, bestTxt = st, t
		}
	}
	frames := contentFrames(r.p())
	for i := range frames {
		f := &frames[i]
		consider(f.URL, frameBodyText(f))
	}
	// 顶层页也看：直连时顶层就是 muse；被跳去 auth.meta.com/facebook 时也能识别。
	if u := topURL(r.p()); u != "" {
		consider(u, bodyText(r.p()))
	}
	return best, bestTxt
}

// ensureLanded 按 frame 状态决定是否点返回（对应 ensure_landed）。
func (r *runner) ensureLanded(ctx context.Context, timeout time.Duration) bool {
	start := time.Now()
	deadline := start.Add(timeout)
	backs := 0
	netRetries := 0
	lastLog := time.Time{}
	termsTries := 0
	loginSince := time.Time{}
	for time.Now().Before(deadline) && ctx.Err() == nil {
		if re := detectRefusal(r.p(), false); refusalFatal(re) {
			r.log("落地阶段命中拒绝态: %s / %q", re.Code, re.Matched)
			return false
		}
		if code := chromeNetErrorCode(bodyText(r.p())); code != "" {
			if netRetries < 3 {
				netRetries++
				r.log("落地阶段命中网络错误页 %s（%s），重新加载恢复（第 %d/3 次）",
					code, trimFields(topURL(r.p())), netRetries)
				_ = rod.Try(func() { _ = r.p().Timeout(60 * time.Second).Reload() })
				sleepCtx(ctx, 3*time.Second)
				continue
			}
			r.log("落地阶段网络错误页重载 3 次仍失败: %s", code)
			return false
		}
		// 登录页（还在表单上）不算落地；其余 ready/waitlist/challenge 都算到达新页面。
		state, txt := r.classifyNow()
		if state == "ready" || state == "waitlist" || state == "challenge" {
			r.log("已落地: %s（%.60s）", state, trimFields(txt))
			return true
		}
		if state == "refused" {
			return false
		}
		// 提交资料后又回到登录页：Meta 把账号挂起（邮件 "Action needed"）或建号未成，
		// 不值得再空等 150 秒——给 15 秒看会不会跳走，否则早停交给落地判定。
		if state == "login" {
			if loginSince.IsZero() {
				loginSince = time.Now()
			} else if time.Since(loginSince) > 15*time.Second {
				r.log("落地阶段回到登录页，疑似账号未建成或被 Meta 挂起验证")
				return false
			}
		} else {
			loginSince = time.Time{}
		}
		// Muse 条款同意页：自动勾选 Agree to all 并点 I agree，然后继续等落地。
		if cur := museFrame(r.p()); cur != nil && cur.evalBool(termsJS) && termsTries < 3 {
			termsTries++
			r.log("检测到 Muse 条款同意页，自动勾选并同意（第 %d 次）", termsTries)
			if r.acceptTerms(ctx, cur) {
				sleepCtx(ctx, 3*time.Second)
				continue
			}
		}
		if cb := findFrameByURL(r.p(), "auth.meta.com"); cb != nil {
			txt := strings.ToLower(frameBodyText(cb))
			if strings.Contains(txt, "something went wrong") || strings.Contains(txt, "sorry") {
				if backs < 2 && r.dismissOIDCDeadPage(ctx) {
					backs++
					continue
				}
			} else {
				r.log("OIDC 回调页还在加载，等待")
			}
			sleepCtx(ctx, 3*time.Second)
			continue
		}
		body := bodyText(r.p())
		// 注意：Shifter 顶栏的「正在通过Shifter浏览」是常驻文案，不能当作加载中的证据，
		// 否则循环永远停在这里（run7 实测卡了 150 秒）。只认「正在加载您的网站」。
		if strings.Contains(body, "正在加载您的网站") {
			r.log("代理正在切换页面，等待")
			sleepCtx(ctx, 3*time.Second)
			continue
		}
		// 状态不明时定期把现场打出来，便于定位（之前只有一句"落地未知"无从排查）。
		if time.Since(lastLog) > 5*time.Second {
			lastLog = time.Now()
			r.log("等待落地… 状态=%s URL=%s 正文=%.100s", state, trimFields(topURL(r.p())), trimFields(txt))
		}
		if time.Since(start) > 60*time.Second && backs < 2 {
			if clickBack(r.p()) {
				r.log("状态不明 -> 点一次返回")
				backs++
				sleepCtx(ctx, 6*time.Second)
				continue
			}
		}
		sleepCtx(ctx, 3*time.Second)
	}
	r.log("ensure_landed 超时")
	return false
}

// advanceDisclosure 在「Get started with Muse」（access/disclosure）页点 Continue 进入 Muse，
// 并把后续 onboarding（起名、连接服务等）页面记进日志；遇到可点的 Continue/Get started 也继续点，
// 但绝不点授权/连接类按钮（那属于用户自己的账号授权，不在自动注册范围内）。
func (r *runner) advanceDisclosure(ctx context.Context, txt string) (string, string) {
	f := museFrame(r.p())
	if f == nil {
		return "ready", txt
	}
	low := strings.ToLower(txt + " " + frameBodyText(f))
	if !strings.Contains(low, "get started with muse") && !strings.Contains(low, "access/disclosure") {
		return "ready", txt
	}
	if !clickButtonInFrame(f, "Continue|继续", true) {
		return "ready", txt
	}
	r.log("在 Get started with Muse 页点 Continue，进入 Muse")
	timeout := time.Now().Add(30 * time.Second)
	for i := 0; i < 10; i++ {
		if ctx.Err() != nil || time.Now().After(timeout) {
			break
		}
		sleepCtx(ctx, 2*time.Second)
		cur := museFrame(r.p())
		if cur == nil {
			continue
		}
		t := trimFields(frameBodyText(cur))
		if t == "" {
			continue
		}
		r.log("Continue 后页面: %.100s", t)
		// onboarding 里的 Continue / Get started 继续走；没按钮（比如要起名）就停在这里
		if anyActionEnabled(cur) && clickButtonInFrame(cur, "Continue|继续|Get started|Next", true) {
			r.log("点 onboarding 的 Continue/Get started")
			sleepCtx(ctx, 2*time.Second)
			continue
		}
		break
	}
	return "ready", txt
}

// waitlistCountryPlan 等候名单时换出口的国家顺序：先同国换 2 次，仍等候再依次换别的国家
// （Shifter 支持 hk/jp/tw/sg/kr/us/uk/mo）。
func waitlistCountryPlan(home string) []string {
	home = strings.ToLower(strings.TrimSpace(home))
	plan := make([]string, 0, 8)
	if home != "" {
		plan = append(plan, home, home)
	}
	for _, c := range []string{"jp", "tw", "uk", "us", "sg", "kr", "hk"} {
		if c != home {
			plan = append(plan, c)
		}
	}
	return plan
}

// rotateShifterSessionTo 结束当前 Shifter 会话换出口，并在指定国家重新打开 /access。
// 新会话可能直接给出落地页/选择页/登录页，也可能还被 Shifter 验证拦着——逐个处理到页面可用为止。
func (r *runner) rotateShifterSessionTo(ctx context.Context, country string) bool {
	if !endSession(r.p()) {
		r.log("找不到「结束会话」按钮，无法换会话")
		return false
	}
	sleepCtx(ctx, 2500*time.Millisecond)
	gotoURL(r.p(), buildURL(accessSite, country), 90*time.Second)
	sleepCtx(ctx, 2500*time.Millisecond)
	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) && ctx.Err() == nil {
		if re := detectRefusal(r.p(), true); re != nil {
			return true // 拒绝交给后面的落地判定
		}
		if isBlocked(r.p()) {
			if rc := waitCaptchaReady(ctx, r.p(), 20*time.Second, r.in); rc != nil {
				r.log("弹窗可见，验证行 %.0f,%.0f -> 点一次", rc.X, rc.Y)
				clickCaptcha(r.p(), rc)
				sleepCtx(ctx, 4*time.Second)
				continue
			}
		}
		body := bodyText(r.p())
		if strings.Contains(body, "连接中断") || strings.Contains(body, "could not be established") {
			_, _ = r.p().Eval(`() => {
				const b = document.querySelector('button[aria-label="重新加载"], button[aria-label="Reload"]');
				if (b) b.click();
			}`)
			sleepCtx(ctx, 6*time.Second)
			continue
		}
		if f := museFrame(r.p()); f != nil {
			low := strings.ToLower(frameBodyText(f))
			if strings.Contains(low, "waitlist") || strings.Contains(low, "continue with your meta account") ||
				strings.Contains(low, "found a meta account") || strings.Contains(low, "get started with muse") ||
				strings.Contains(low, "confirm your age") || strings.Contains(low, "log in or create") ||
				strings.Contains(low, "enter your code") || f.evalBool(emailJS) {
				return true
			}
		}
		sleepCtx(ctx, 1500*time.Millisecond)
	}
	ok, gerr := handleGate(ctx, r.p(), 60*time.Second, r.in)
	if gerr != nil {
		r.log("换出口后守门提示: %v", gerr)
	}
	return ok
}

// landingAfterRotate 换出口打开 /access 后的判定；会处理「Continue with your Meta Account」选择页。
func (r *runner) landingAfterRotate(ctx context.Context) (string, string) {
	for i := 0; i < 10; i++ {
		if ctx.Err() != nil {
			break
		}
		if r.clickContinueWithMeta(ctx) {
			r.log("出现「Continue with your Meta Account」，点 Continue 用已有 Meta 账号")
			sleepCtx(ctx, 3*time.Second)
			continue
		}
		state, txt := r.classifyNow()
		if state == "ready" || state == "waitlist" || state == "challenge" || state == "refused" {
			return state, txt
		}
		sleepCtx(ctx, 2*time.Second)
	}
	state, txt := r.classifyNow()
	if state == "unknown" {
		if f := museFrame(r.p()); f != nil && f.evalBool(emailJS) {
			return "login", txt
		}
	}
	return state, txt
}

// clickContinueWithMeta 在「Continue with your Meta Account」选择页点 Continue（用已有 Meta 账号）。
// 只在识别到该选择页文案时才点，避免误点邮箱/验证码页的 Continue。
func (r *runner) clickContinueWithMeta(ctx context.Context) bool {
	f := museFrame(r.p())
	if f == nil {
		return false
	}
	low := strings.ToLower(frameBodyText(f))
	if !strings.Contains(low, "continue with your meta account") && !strings.Contains(low, "found a meta account associated") {
		return false
	}
	return clickButtonInFrame(f, "Continue|继续", true)
}

// reloginAndClassify 在同一浏览器里用同一邮箱重新登录（邮箱→验证码→Continue with your Meta Account），
// 返回落地判定。用于换 Shifter 出口后登录态丢失的场合。
func (r *runner) reloginAndClassify(ctx context.Context) (string, string, bool) {
	f, ferr := r.waitFrame(ctx, emailJS, "email-form", 60*time.Second)
	if f == nil || ferr != nil {
		return "", "", false
	}
	if !r.fillEmailUntilReady(ctx, f) {
		return "", "", false
	}
	if !r.submit(ctx, f) {
		return "", "", false
	}
	cf, cferr := r.waitFrame(ctx, codeJS, "code-form", 30*time.Second)
	if cf == nil || cferr != nil {
		return "", "", false
	}
	if r.in.WaitCode == nil {
		return "", "", false
	}
	code, cerr := r.in.WaitCode(ctx)
	if cerr != nil || strings.TrimSpace(code) == "" {
		return "", "", false
	}
	code = strings.TrimSpace(code)
	r.log("重新登录：已填验证码 %s", code)
	r.typeExact(ctx, cf, codeInputSel, code)
	sleepCtx(ctx, 800*time.Millisecond)
	clickButtonInFrame(cf, "Confirm|确认", false)
	deadline := time.Now().Add(50 * time.Second)
	for time.Now().Before(deadline) && ctx.Err() == nil {
		sleepCtx(ctx, 2*time.Second)
		if r.clickContinueWithMeta(ctx) {
			r.log("选择「Continue with your Meta Account」")
			continue
		}
		state, txt := r.classifyNow()
		if state == "ready" || state == "waitlist" || state == "challenge" || state == "refused" {
			return state, txt, true
		}
	}
	state, txt := r.classifyNow()
	return state, txt, state != "unknown"
}

// retryWaitlist 落地在等候名单时的处理：不点「Join waitlist」，用 Shifter 结束会话换出口重试；
// 同国换 2 次仍等候就换别的国家出口。换出口后重新打开 /access 判定：
// ready/challenge/refused 即返回；仍等候继续换；回到登录页则同一邮箱重新登录再判。
func (r *runner) retryWaitlist(ctx context.Context, state, txt string) (string, string) {
	plan := waitlistCountryPlan(r.in.Country)
	for i, country := range plan {
		if ctx.Err() != nil {
			return state, txt
		}
		r.log("落地在等候名单（不点 Join waitlist）→ 换 Shifter 出口重试（第 %d/%d 次，地区 %s）", i+1, len(plan), country)
		if !r.rotateShifterSessionTo(ctx, country) {
			r.log("换出口失败，继续下一次")
			continue
		}
		st, t := r.landingAfterRotate(ctx)
		if st == "ready" || st == "challenge" || st == "refused" {
			r.log("换出口后落地: %s", st)
			return st, t
		}
		if st == "waitlist" {
			state, txt = st, t
			continue
		}
		// 登录页/选择页：用同一邮箱重新登录一次再判
		if st == "login" {
			r.log("换出口后回到登录页，用同一邮箱重新登录再判定")
			if st2, t2, ok := r.reloginAndClassify(ctx); ok {
				r.log("重新登录后落地: %s", st2)
				if st2 == "ready" || st2 == "challenge" || st2 == "refused" {
					return st2, t2
				}
				if st2 == "waitlist" {
					state, txt = st2, t2
				}
			}
		}
	}
	return state, txt
}

// recheckAccess 落地不明时直接去 /access 复核登录态（对应 recheck_access）。
func (r *runner) recheckAccess(ctx context.Context) (string, string) {
	r.log("落地未知，复核 /access …")
	target := accessSite
	if !r.direct() {
		target = buildURL(accessSite, r.in.Country)
	}
	gotoURL(r.p(), target, 90*time.Second)
	if ok, err := handleGate(ctx, r.p(), 180*time.Second, r.in); !ok && err != nil && IsRefusal(err) {
		return "refused", err.Error()
	}
	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) && ctx.Err() == nil {
		state, txt := r.classifyNow()
		if state == "ready" || state == "waitlist" || state == "login" || state == "refused" || state == "challenge" {
			r.log("复核结果: %s", state)
			return state, txt
		}
		sleepCtx(ctx, 3*time.Second)
	}
	return "unknown", ""
}

// classifyLanding 纯函数：按 frame URL 与 body 文本判定落地状态（对应 classify_landing）。
func classifyLanding(frameURL, body string) (string, string) {
	txt := trimFields(body)
	low := strings.ToLower(txt)

	// 先判拒绝：页面文字里出现「无法创建新账户」这类硬拒文案时，就算 URL 看着像
	// 登录页/首页，也应按被拒处理，而不是落进 unknown 让人以为是脚本没等到。
	if _, _, rule := classifyRefusalText([]string{txt}, []string{txt}); rule != nil && rule.Strong {
		return "refused", txt
	}
	// 账号已建成但 Meta 要求"确认是真人"（邮件：Action needed on your Meta account /
	// Confirm that you're human to use your profile）。这不是失败，也不能当 ready。
	if strings.Contains(low, "confirm that you're human") || strings.Contains(low, "confirm that you’re human") ||
		strings.Contains(low, "confirm you're human") || strings.Contains(low, "confirm you’re human") ||
		strings.Contains(low, "confirm that it's you") || strings.Contains(low, "confirm that it’s you") ||
		strings.Contains(low, "action needed on your meta account") ||
		strings.Contains(low, "help us confirm") || strings.Contains(low, "verify your account") ||
		strings.Contains(low, "confirm your age") || strings.Contains(low, "confirm your age") {
		return "challenge", txt
	}
	switch {
	case strings.Contains(low, "join the waitlist"),
		strings.Contains(low, "isn't available in your country"),
		strings.Contains(low, "加入等候名单"), strings.Contains(low, "加入候补名单"),
		strings.Contains(low, "加入候補名單"), strings.Contains(low, "等候名單"),
		strings.Contains(low, "你已加入等候名单"), strings.Contains(low, "尚未在你的国家或地区开放"),
		strings.Contains(low, "尚未在你的國家或地區開放"),
		strings.Contains(low, "目前无法在你所在的国家"):
		return "waitlist", txt
	case strings.Contains(frameURL, "access/disclosure"),
		strings.Contains(low, "get started with muse"),
		strings.Contains(low, "开始使用 muse"), strings.Contains(low, "開始使用 muse"),
		// 老账号重登后验证码直接进 Muse 应用（聊天/工作区界面），也算 ready——
		// 工作区是否已激活由后面的 activateWorkspace 用 auth/check + /api/session 验收。
		strings.Contains(low, "open chat and side chats"),
		strings.Contains(low, "show in library"),
		(strings.Contains(low, "personal agent") && strings.Contains(low, "hey ")):
		return "ready", txt
	case strings.Contains(low, "log in or create an account"),
		strings.Contains(low, "mobile number or email"),
		strings.Contains(low, "登录或创建账户"), strings.Contains(low, "登入或建立帳戶"),
		strings.Contains(low, "登录或注册"), strings.Contains(low, "手机号或邮箱"),
		strings.Contains(low, "手機號碼或電子郵件"):
		return "login", txt
	}
	return "unknown", txt
}
