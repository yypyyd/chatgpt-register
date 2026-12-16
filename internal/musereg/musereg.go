// Package musereg 实现 muse.ai 的全自动注册流程（移植自 muse-kit Python 项目）。
//
// 出口走 Shifter 免费网页代理（shifter.io/cn/web-proxy/browse?url=...&country=...），
// 页面本体在 shifter 顶层页的 iframe 里，所有交互通过 CDP 隔离世界（isolated world）
// 在该 frame 内求值，键鼠事件则从顶层页发出（CDP 会把按键路由到当前聚焦元素，
// 跨 frame 同样有效）。浏览器优先接管本机比特浏览器（BitBrowser）的指纹 profile，
// 不可用时回退到 rod 自带 launcher。
package musereg

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"chatgpt-register/internal/proxyutil"
)

// Input 是一次 Muse 注册的全部输入。
type Input struct {
	// Email 注册用邮箱（随机生成或邮箱账号本身地址）。
	Email string
	// Country Shifter 出口国家代码：hk/jp/tw/sg/kr/us/uk/mo，空串按 hk。
	Country string
	// BitAPI 比特浏览器本地 API 地址（如 http://127.0.0.1:54345）；空串或不可达时回退 rod launcher。
	BitAPI string
	// Headless 仅在回退到 rod launcher 时生效。
	Headless bool
	// Direct 直连模式：不经过 Shifter 网页代理，直接用浏览器/代理访问 muse.ai。
	// 只有直连时，住宅代理才是 Meta 真正看到的出口（走 Shifter 时出口是 Shifter 的
	// 共享 IP，浏览器里配什么代理都没用）。必须同时给 Proxy，否则自动回退 Shifter。
	Direct bool
	// Proxy 住宅代理（http/https/socks5，可带账号密码）。直连模式下生效。
	Proxy string
	// ExitIPs 出口 IP 查重存储（可为 nil）。非 nil 时保证一个出口只建一个号。
	ExitIPs ExitIPStore
	// DryRun 演练模式：跑到"邮箱已填好、Continue 可用"就停，不提交、不发验证码请求。
	// 用于验证门禁/出口 IP/输入框/按钮在真实站点上是否正常（不会创建账号）。
	DryRun bool
	// ReferrerCode / ReferrerEmail 本次注册要兑换的邀请码（来自已激活号；兑换成功双方各 +1B token）。
	// 为空表示不兑换（只揭示自己的邀请码）。
	ReferrerCode  string
	ReferrerEmail string
	// WaitCode 等待验证码邮件，返回 4-8 位验证码。由 producer 注入（IMAP 收信）。
	WaitCode func(ctx context.Context) (string, error)
	// Log 过程日志。
	Log func(format string, args ...any)
	// SaveShot 保存 PNG 截图（可为 nil）。
	SaveShot func(png []byte)
}

// Result 是一次注册的产出。
type Result struct {
	// Landing ready/waitlist/login/unknown/failed。
	Landing  string
	First    string
	Last     string
	Birthday string // YYYY-MM-DD
	Code     string
	Country  string
	PageText string
	ExitIP   string
	ExitCity string
	ExitOrg  string
	// Mode 运行模式：shifter / direct。
	Mode string
	// Session 是浏览器会话快照（cookies / cookie_header / user_agent / 时区/屏幕/语言），
	// 供号池恢复登录态；Shifter 模式下 cookie 属 Shifter 域（mode 字段标明），复用价值有限。
	Session  map[string]any
	AuthJSON map[string]any
	// Activated 工作区是否已激活并通过验收：
	//   POST /api/auth/check → 200 且 ok:true；GET /api/session → 200 且 status:"assigned"。
	Activated bool
	// ActivationDetail 激活验收的接口返回摘要（失败时用于归因；成功时含 vm_id）。
	ActivationDetail string
	// 邀请 / token（激活后处理）：自己的邀请码、被兑次数，以及本次是否兑了推荐码。
	InviteCode     string
	InviteLink     string
	InviteMaxUses  int
	InviteUseCount int
	InviteRedeemed bool
	ReferredBy     string
	InviteDetail   string
}

const (
	targetSite = "https://muse.ai/"
	accessSite = "https://muse.ai/access"
)

func logf(in Input, format string, args ...any) {
	if in.Log != nil {
		in.Log(format, args...)
	}
}

func shot(in Input, page *pageBundle, label string) {
	if in.SaveShot == nil || page == nil {
		return
	}
	// 多 iframe 的 Shifter 页面上 Page.captureScreenshot 可能无限期挂住（实测 20s 都不返回），
	// 必须带超时，否则失败分支会卡死整条注册流程（日志停在上一行）。
	var res []byte
	var err error
	func() {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("panic: %v", r)
			}
		}()
		res, err = page.Page.Context(context.Background()).Timeout(15*time.Second).Screenshot(false, &screenshotPng)
	}()
	if err != nil {
		logf(in, "截图失败(%s): %v", label, err)
		return
	}
	in.SaveShot(res)
	logf(in, "截图 %s（%d 字节）", label, len(res))
}

// sleepCtx 在总预算内小睡；ctx 取消时立即返回。
func sleepCtx(ctx context.Context, d time.Duration) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

// Register 跑一遍完整注册：开代理 → 过人机验证 → 填邮箱 → 收码 → 填资料 → 落地判定。
// 浏览器与临时 profile 由本函数负责清理。
func Register(ctx context.Context, in Input) (*Result, error) {
	if strings.TrimSpace(in.Country) == "" {
		in.Country = "hk"
	}
	if strings.TrimSpace(in.Email) == "" {
		return nil, fmt.Errorf("缺少注册邮箱")
	}
	// 直连必须配代理：没代理直连等于把本机真实 IP 暴露给 Meta（更容易被拒）。
	if in.Direct && !effectiveDirect(in) {
		logf(in, "直连模式需要渠道代理但没配，自动回退 Shifter 网页代理")
		in.Direct = false
	}
	identity := randIdentity()
	mode := "shifter"
	if in.Direct {
		mode = "direct"
	}
	logf(in, "本次账号: %s / %s %s / %s %s, %s（出口 %s / 模式 %s）",
		in.Email, identity.First, identity.Last, identity.Month, identity.Day, identity.Year, in.Country, mode)

	// 直连模式先探活：分到死代理时不要白等 3 分钟守门超时，直接返回可重试错误。
	if in.Direct {
		if perr := pingProxy(in.Proxy, 12*time.Second); perr != nil {
			return nil, fmt.Errorf("%w: %v", ErrProxyUnreachable, perr)
		}
		logf(in, "渠道代理探活通过")
	}

	// 1. 取浏览器：优先比特浏览器指纹 profile。
	var bit *BitClient
	if api := strings.TrimSpace(in.BitAPI); api != "" {
		c := NewBitClient(api)
		if c.Available() {
			bit = c
		} else {
			logf(in, "比特浏览器 %s 不可达，回退 rod 启动器", api)
		}
	}
	pages, bitID, cleanup, err := acquireBrowser(ctx, in, bit)
	if err != nil {
		if bit != nil && bitID != "" {
			bit.Close(bitID)
			bit.Delete(bitID)
		}
		return nil, err
	}
	defer cleanup()
	// 在导航前开始收集各 frame 的主世界执行上下文（测 Shifter 出口 IP 需要在主世界
	// 求值，隔离世界的 fetch 会绕过 Shifter 的代理改写）。
	watchMainWorlds(pages.Page)
	defer unregisterMainWorlds(pages.Page)
	blockTrackers(pages.Page)
	runner := &runner{in: in, page: pages, identity: identity}
	return runner.run(ctx)
}

// effectiveDirect 是否真的走直连：只有声明直连且给了代理才算。
// 单独抽出来是为了可单测（没有代理的"直连"会退化成 Shifter）。
func effectiveDirect(in Input) bool {
	return in.Direct && strings.TrimSpace(in.Proxy) != ""
}

// ProxyLabel 代理的展示文本（脱敏：只含协议与主机，不含账号密码）。
func ProxyLabel(raw string) string { return proxyLabel(raw) }

// ErrProxyUnreachable 渠道代理连不上/不可用（直连模式下先探活，避免分到死代理后
// 空等 3 分钟守门超时）。producer 会据此换一个代理重试。
var ErrProxyUnreachable = errors.New("渠道代理不可用")

// ErrProxyNavigation 打开页面时命中 Chrome 网络错误页（ERR_SOCKS_CONNECTION_FAILED 等）：
// 住宅代理节点偶发掉线，换一个代理重试即可（此时还没提交邮箱，重试无副作用）。
var ErrProxyNavigation = errors.New("代理访问页面失败（网络错误页）")

// ErrAuthRedirect 页面被跳去 auth.meta.com 且迟迟不回来（Meta 登录/风控跳转）。
// 换一个出口 IP 重试；仍反复出现再考虑指纹/邮箱问题。
var ErrAuthRedirect = errors.New("页面被跳转到 auth.meta.com 未返回")

// ErrRequestTransient 页面提示请求未完成（如 "We couldn't complete that request. Try again."），
// 通常是出口 IP 被瞬时限制或代理抖动，换一个出口可重试。
var ErrRequestTransient = errors.New("页面提示请求未完成（可换出口重试）")

// pingProxy 用给定代理发一个轻量请求，确认它真的能出去。
func pingProxy(raw string, timeout time.Duration) error {
	tr, err := proxyutil.Transport(raw)
	if err != nil {
		return fmt.Errorf("代理格式错误: %w", err)
	}
	if tr == nil {
		return fmt.Errorf("代理为空")
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: timeout}
	resp, err := client.Get("https://ipinfo.io/json")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("探测返回 HTTP %d", resp.StatusCode)
	}
	return nil
}
