package adobereg

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"chatgpt-register/internal/proxyutil"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/input"
	"github.com/go-rod/rod/lib/launcher"
	launcherflags "github.com/go-rod/rod/lib/launcher/flags"
	"github.com/go-rod/rod/lib/proto"
)

const (
	signInURL  = "https://account.adobe.com/"
	fireflyURL = "https://firefly.adobe.com/generate/images"

	// 与下游 image2api 完全一致的 cookie→token 交换参数：注册末尾用它主动探测账号是否被
	// Adobe ride 身份核验拦住（邮箱未验证 acct_evs），并拿到跳转链接去过验证。
	adobeClientID = "clio-playground-web"
	adobeScope    = "AdobeID,firefly_api,openid,pps.read,pps.write,additional_info.projectedProductContext,additional_info.ownerOrg,uds_read,uds_write,ab.manage,read_organizations,additional_info.roles,account_cluster.read,creative_production,profile"

	// stuckReloadAfter 登录页卡住（只转圈、没渲染出创建账号入口）多久后重新加载页面。
	stuckReloadAfter = 25 * time.Second
)

// cookie→token 交换的端点（与下游 image2api 一致）和失败后的重试间隔。
// 声明成变量只是为了让测试能指向本地服务、调小间隔，运行时不会改动。
var (
	adobeTokenURL  = "https://adobeid-na1.services.adobe.com/ims/check/v6/token?jslVersion=v2-v0.48.0-1-g1e322cb"
	rideRetryPause = 2 * time.Second
)

// launchAdobeBrowser 按注册用的一整套反爬/代理配置启动并连接 Adobe 专用 Chromium。
// 返回的 browser 由调用方负责关闭；若返回了 bridge（认证代理桥），也要一并 Close；
// cleanup 在浏览器关闭后调用，负责清理 launcher 的临时用户数据目录。
func launchAdobeBrowser(in Input) (browser *rod.Browser, bridge *proxyutil.AuthBridge, cleanup func(), err error) {
	// 与 grokreg 一致：删掉 rod 默认追加的一批自动化特征标志，降低被反爬识别的概率。
	l := launcher.New()
	for _, flag := range []string{
		"no-startup-window",
		"disable-features",
		"disable-dev-shm-usage",
		"disable-background-networking",
		"disable-background-timer-throttling",
		"disable-backgrounding-occluded-windows",
		"disable-breakpad",
		"disable-client-side-phishing-detection",
		"disable-component-extensions-with-background-pages",
		"disable-default-apps",
		"disable-hang-monitor",
		"disable-ipc-flooding-protection",
		"disable-prompt-on-repost",
		"disable-renderer-backgrounding",
		"disable-sync",
		"disable-site-isolation-trials",
		"enable-automation",
		"enable-features",
		"force-color-profile",
		"metrics-recording-only",
		"use-mock-keychain",
	} {
		l = l.Delete(launcherflags.Flag(flag))
	}
	if in.Headless {
		// 与 grokreg 一致：Chrome 128 的 --headless 仍是旧无头，指纹差异大容易被拦，
		// 必须显式 new headless。
		l = l.Set("headless", "new")
		// 尽量让无头也用真 GPU（本机有显卡时 WebGL 才不会报 SwiftShader——那是无头/
		// 无 GPU 的明显特征，Arkose 会据此提高风险分）。拿不到 GPU 时自动回退，不会崩。
		l = l.Set("use-angle", "d3d11").Set("ignore-gpu-blocklist")
	}
	l = l.
		NoSandbox(true).
		Set("no-default-browser-check").
		Set("disable-suggestions-ui").
		Set("no-first-run").
		Set("disable-infobars").
		Set("disable-popup-blocking").
		Set("hide-crash-restore-bubble").
		// 反检测：关掉 AutomationControlled，navigator.webdriver 才会是 false
		// （这是 Arkose/各家风控权重最高的信号之一）。
		Set("disable-blink-features", "AutomationControlled").
		Set("lang", "en-US").
		// 防 WebRTC 用非代理通道把真实 IP 捅出去（Arkose/Adobe 会比对 WebRTC 探到的 IP
		// 与出口 IP 是否一致）。保留 WebRTC API 本身，只是不走非代理 UDP。
		Set("force-webrtc-ip-handling-policy", "disable_non_proxied_udp").
		Set("webrtc-ip-handling-policy", "disable_non_proxied_udp").
		// 关掉站点隔离：让 arks-client.adobe.com 的 Arkose iframe 与父页同进程，
		// 其 /fc/gt2/public_key/ 请求才能被父 page 的 HijackRequests 拦到（抓 blob）。
		Set("disable-features", "PrivacySandboxSettings4,IsolateOrigins,site-per-process").
		Set("disable-site-isolation-trials")
	if strings.TrimSpace(in.Proxy) != "" {
		// DNS 也走代理，别用本机 DNS 暴露真实位置；loopback 不走代理（认证桥在本地）。
		l = l.Set("proxy-bypass-list", "<-loopback>")
	}
	debugPort, perr := availableLoopbackPort()
	if perr != nil {
		return nil, nil, nil, fmt.Errorf("分配 Chrome 调试端口失败: %w", perr)
	}
	l = l.Set("remote-debugging-port", strconv.Itoa(debugPort))
	if chromePath, cerr := adobeChromiumBin(); cerr != nil {
		in.logf("准备 Adobe 专用 Chromium 失败，回退默认浏览器: %v", cerr)
	} else {
		l = l.Bin(chromePath)
	}
	// 启动前抹掉二进制里的 $cdc_ 指纹（每进程一次）。
	patchAdobeChromeCDC(in)

	if strings.TrimSpace(in.Proxy) != "" {
		server, user, pass, perr := proxyutil.Parse(in.Proxy)
		if perr != nil {
			return nil, nil, nil, fmt.Errorf("解析代理失败: %w", perr)
		}
		if user != "" || pass != "" {
			bridge, server, perr = proxyutil.StartAuthBridge(in.Proxy)
			if perr != nil {
				return nil, nil, nil, fmt.Errorf("启动认证代理桥失败: %w", perr)
			}
		}
		l = l.Set("proxy-server", server)
	}

	controlURL, lerr := l.Launch()
	if lerr != nil {
		if bridge != nil {
			bridge.Close()
		}
		return nil, nil, nil, fmt.Errorf("启动 Chrome 失败: %w", lerr)
	}
	browser = rod.New().NoDefaultDevice().ControlURL(controlURL)
	if cerr := browser.Connect(); cerr != nil {
		if bridge != nil {
			bridge.Close()
		}
		// 进程已经起来了但连不上：不回收的话这个 Chrome 会一直留在后台。
		l.Kill()
		go l.Cleanup()
		return nil, nil, nil, fmt.Errorf("连接 Chrome 失败: %w", cerr)
	}
	return browser, bridge, func() { cleanupLauncher(l) }, nil
}

// closeAdobeBrowser 关闭浏览器。必须用独立的限时上下文：收尾时注册任务的 ctx 往往
// 已经取消（手动停止/超时），沿用它会让关闭指令直接失败、浏览器进程残留。
func closeAdobeBrowser(browser *rod.Browser) {
	if browser == nil {
		return
	}
	_ = rod.Try(func() {
		_ = browser.Context(context.Background()).Timeout(10 * time.Second).Close()
	})
}

// cleanupLauncher 等浏览器退出后清理临时用户数据目录。rod 的 Cleanup 会一直阻塞到
// 浏览器进程退出；浏览器卡死或 CDP 已断时关闭指令不生效，这里超时后强杀，保证
// 注册任务一定能收尾——否则这个任务会永久占住一个并发槽位。
func cleanupLauncher(l *launcher.Launcher) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		l.Cleanup()
	}()
	select {
	case <-done:
		return
	case <-time.After(8 * time.Second):
	}
	l.Kill()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
	}
}

func registerBrowser(ctx context.Context, in Input) (res *Result, err error) {
	if in.Headless {
		in.logf("启动无头浏览器，打开 Adobe 注册页")
	} else {
		in.logf("启动可见浏览器，打开 Adobe 注册页")
	}

	rootBrowser, authBridge, cleanup, err := launchAdobeBrowser(in)
	if err != nil {
		return nil, err
	}
	proxyConfigured := strings.TrimSpace(in.Proxy) != ""
	if authBridge != nil {
		defer authBridge.Close()
	}
	defer func() {
		// 关浏览器后清理 launcher 临时用户数据目录，避免残留 Profile 堆积
		closeAdobeBrowser(rootBrowser)
		cleanup()
	}()
	// 所有页面操作都挂在 ctx 上：手动停止、代理会话到期或单次注册超时的时候，卡住的
	// CDP 调用会立刻返回。否则页面一卡死，这个任务就永远挂着并占住一个并发槽位。
	browser := rootBrowser.Context(ctx)

	var page *rod.Page
	watch := newSignupWatch(in.Trace)
	defer func() {
		if r := recover(); r != nil {
			err = flowPanicError(ctx, "Adobe 注册流程异常", r)
		}
		if err == nil {
			return
		}
		err = normalizeCtxError(err)
		// 建号接口已经返回成功：账号确实存在了。无论后面哪一步出错，都不能当成普通的
		// “注册失败”——那样下次重试只会撞上“账号已存在”，这个邮箱就废了。
		if watch.created() {
			// 先试着把浏览器里现成的登录会话抢救出来：已经登录上的话，这就是一次成功的注册。
			if auth := salvageSession(page, in); auth != nil {
				in.logf("账号已创建，流程中断（%v），已保存当前登录会话", err)
				res, err = &Result{AuthJSON: auth}, nil
				return
			}
			if !errors.Is(err, ErrSessionLanding) {
				err = fmt.Errorf("%w: %v", ErrSessionLanding, err)
			}
		}
		// 可重试的“软失败”（换代理重开 / 代理不通）不算现场，别浪费一张截图。
		if page != nil && in.SaveShot != nil && !errors.Is(err, ErrArkoseChallenged) && !errors.Is(err, ErrProxyUnusable) {
			saveFailureShot(page, in)
		}
	}()
	// 查出口 IP 的地理位置，用来把浏览器时区/定位/语言对齐到代理所在地（消除“IP 在
	// 一地、浏览器却在另一地”的矛盾——这是人机校验的常用判据）。失败不阻断，顶多少对齐
	// 一层；代理是不是真的通由后面首个导航来判定。
	var geo *egressGeo
	if proxyConfigured {
		if geo = lookupEgressGeo(ctx, in.Proxy); geo != nil {
			in.logf("Chromium 实际代理出口: %s（%s/%s，%s）", geo.Query, geo.CountryCode, geo.City, geo.Timezone)
		} else {
			in.logf("出口地理位置查询失败，跳过时区/定位对齐（不影响注册）")
		}
	}

	page = browser.MustPage("")
	// 导航前把页面伪装成普通真人 Chrome（反检测脚本 + UA 品牌 + 时区/定位对齐）。
	// 这些必须在任何导航之前设置好，Arkose 的 SDK 一加载就会读这些值。
	applyAdobeStealth(page, browser, geo, in)

	// Arkose 的 data[blob] 由站点 JS 运行时生成，只出现在 enforcement 请求
	// /fc/gt2/public_key/ 的 postData 里（JS hook 抓不到）。这里拦截该请求、抠出
	// blob 写回页面的 window.__arkBlob，供 arkoseInfo 读取后喂给打码服务。
	arkoseRouter := page.HijackRequests()
	arkoseRouter.MustAdd("*/fc/gt2/public_key/*", func(h *rod.Hijack) {
		if body := h.Request.Body(); body != "" {
			if vals, perr := url.ParseQuery(body); perr == nil {
				if blob := strings.TrimSpace(vals.Get("data[blob]")); blob != "" {
					_, _ = page.Eval(`(b) => { window.__arkBlob = b; }`, blob)
				}
			}
		}
		h.ContinueRequest(&proto.FetchContinueRequest{})
	})
	go arkoseRouter.Run()
	defer func() { _ = arkoseRouter.Stop() }()
	defer watch.start(page)()

	if err = openSignInPage(ctx, page, in); err != nil {
		return nil, err
	}
	in.logf("Adobe 登录页已加载")
	traceFingerprint(page, in)

	if err = gotoCreateForm(ctx, page, in); err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return nil, cerr
		}
		// 反复重载后注册页仍停在加载动画、表单一直没渲染出来：这条出口太慢或被 Adobe
		// 拦了。此时什么都还没提交，和“代理连不上”一样换一条代理重来即可。
		return nil, fmt.Errorf("%w: %v", ErrProxyUnusable, err)
	}
	if err = fillStep1(ctx, page, in, watch); err != nil {
		// 邮箱已有 Adobe 账号时直接返回给 producer，由它标记为“已存在/跳过”，
		// 后续批量任务也会排除这个邮箱，不再重复注册或尝试登录。
		return nil, err
	}
	// 步骤顺序自适应：姓名/生日步与邮箱验证可能以任意顺序出现。
	if err = completeSignup(ctx, page, in, watch); err != nil {
		if !watch.created() {
			return nil, err
		}
		// 建号接口已返回成功，账号已经存在：注册页后续的小插曲（验证码页没过、
		// 页面没跳走等）不影响账号本身，继续把登录会话保存下来。
		in.logf("账号已创建，注册页后续流程异常，继续保存登录会话: %v", err)
		err = nil
	}
	return collectSession(ctx, page, in)
}

// collectSession 在账号建成之后采集登录会话。走到这里账号一定已经存在，所以除了
// “拿不到任何 Cookie”之外的问题都只记日志：邮箱核验没过只影响下游换 token，
// 之后可以用「救回」补过；而一旦在这里报注册失败，这个号就丢了。
func collectSession(ctx context.Context, page *rod.Page, in Input) (*Result, error) {
	// 新号邮箱可能未验证（Adobe 把邮箱核验延后到换 token 时），下游用
	// clio-playground-web 换 token 会被 ride_AdobeID_acct_evs 身份核验拦住。建号后
	// 立刻用浏览器 cookie 探一次交换：命中核验就直接去核验页，省掉先打开 Firefly
	// 白等一轮就绪超时。探测本身失败（网络等）则回退到采集会话后再探的老路径。
	in.logf("账号创建完成，检查换 token 状态")
	// settled 表示“下游能换到 token”这件事已经落实（本来就能换，或核验已过）。没落实的
	// 话采集完会话后再试一轮：核验页偶尔加载不出来、读邮箱偶尔超时，第一次没过就放弃
	// 的话，一个建好的号会被标成失效，只能等人工救回。
	settled := false
	if cookie := cookieHeaderFromPage(page); cookie != "" {
		switch jump, perr := adobeRideJump(ctx, cookie, in.Proxy); {
		case perr != nil:
			in.logf("检查换 token 状态失败（稍后重试）: %v", perr)
		case jump == "":
			settled = true
			in.logf("cookie→token 交换成功，登录会话有效")
		default:
			if verr := rideVerify(ctx, page, in, jump); verr != nil {
				in.logf("自动通过身份核验失败（采集会话后再试一次）: %v", verr)
			} else {
				settled = true
			}
		}
	}

	in.logf("打开 Firefly 确认会话")
	if err := gotoStable(ctx, page, fireflyURL, in, 120*time.Second); err != nil {
		in.logf("打开 Firefly 时页面跳转异常，继续检测验证页: %v", err)
	}
	if err := handleEmailVerification(ctx, page, in); err != nil {
		in.logf("邮箱验证未完成（账号已建好，登录会话照常保存，可稍后救回）: %v", err)
	}
	// 登录 Cookie 的保存不依赖 Firefly 编辑器或 ARP SDK 就绪。
	auth, cerr := captureAuth(page, in)
	if cerr != nil {
		return nil, fmt.Errorf("%w: %v", ErrSessionLanding, cerr)
	}
	if len(cookiesFromAuthMap(auth)) == 0 {
		return nil, fmt.Errorf("%w: 浏览器里没有任何登录 Cookie", ErrSessionLanding)
	}

	// 建号后那次探测/核验没落实时，用采集到的会话再来一轮并按需过核验，确保导出的号
	// 下游可直接用。仍然失败只记日志、保留原会话（账号仍算注册成功，之后可救回）。
	if !settled && ctx.Err() == nil {
		func() {
			// 这一轮是锦上添花：中途出任何岔子（包括超时导致的 panic）都不能把上面
			// 已经采到的会话丢掉。
			defer func() {
				if r := recover(); r != nil {
					in.logf("再次核验时中断，保留已采集的登录会话: %v", r)
				}
			}()
			if newAuth, ok := passAdobeRide(ctx, page, in, auth); ok {
				auth = newAuth
			}
		}()
	}
	return &Result{AuthJSON: auth}, nil
}

// hasIMSSession 会话里是否有 IMS 登录 Cookie（ims_sid）。有它才算真正登录上了，
// 下游换 token 靠的就是它。
func hasIMSSession(auth map[string]any) bool {
	for _, ck := range cookiesFromAuthMap(auth) {
		if name, _ := ck["name"].(string); name != "ims_sid" {
			continue
		}
		if value, _ := ck["value"].(string); strings.TrimSpace(value) != "" {
			return true
		}
	}
	return false
}

// salvageSession 在账号已建成、但流程被打断（手动停止、超时、页面异常）时，尽力把浏览器
// 里现成的登录会话抢救出来。用独立的短超时：这时任务自己的 ctx 多半已经结束了。
// 只有确实登录上了（有 ims_sid）才返回会话，否则返回 nil。
func salvageSession(page *rod.Page, in Input) (auth map[string]any) {
	if page == nil {
		return nil
	}
	defer func() {
		if recover() != nil {
			auth = nil
		}
	}()
	detached := page.Context(context.Background()).Timeout(20 * time.Second)
	got, err := captureAuth(detached, in)
	if err != nil || !hasIMSSession(got) {
		return nil
	}
	return got
}

// ErrProxyUnusable 表示这条代理连第一个页面都打不开。此时还没有向 Adobe 提交过
// 任何东西，上层换一条代理重试即可，不应记作该邮箱的一次注册失败（否则它会白白
// 进入失败冷却）。
var ErrProxyUnusable = errors.New("代理不可用（连接不上或超时）")

// openSignInPage 打开 Adobe 登录页。首个导航就报网络层错误说明代理不通，直接返回
// ErrProxyUnusable 让上层换代理，而不是在一条死代理上干等两分钟。
func openSignInPage(ctx context.Context, page *rod.Page, in Input) error {
	navErr := rod.Try(func() { page.Timeout(60 * time.Second).MustNavigate(signInURL) })
	if cerr := ctx.Err(); cerr != nil {
		return cerr
	}
	if navErr != nil && isProxyNetError(navErr) {
		return fmt.Errorf("%w: %s", ErrProxyUnusable, trimText(navErr.Error(), 120))
	}
	return waitStable(ctx, page, signInURL, 120*time.Second)
}

// isProxyNetError 判断导航错误是否为网络层故障（连不上/超时/隧道失败）。
// ERR_ABORTED 是跳转过程中正常的“上一次导航被取代”，不算。
func isProxyNetError(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	return strings.Contains(s, "net::ERR_") && !strings.Contains(s, "net::ERR_ABORTED")
}

// platformForUA 按 UA 里的操作系统给出对应的 navigator.platform。
func platformForUA(ua string) string {
	switch {
	case strings.Contains(ua, "Windows"):
		return "Win32"
	case strings.Contains(ua, "Macintosh"):
		return "MacIntel"
	default:
		return "Linux x86_64"
	}
}

// flowPanicError 把页面操作里的 panic 归一成错误。ctx 结束后 rod 的 Must* 调用会把
// 取消错误以 panic 抛出，这里还原成取消/超时本身，而不是显示成“流程异常”。
func flowPanicError(ctx context.Context, what string, r any) error {
	if cerr := ctx.Err(); cerr != nil {
		return cerr
	}
	return fmt.Errorf("%s: %v", what, r)
}

// isCtxError 错误本身是否就是“任务被取消/超时”。
func isCtxError(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// normalizeCtxError 把上下文结束类错误换成用户看得懂的说法：手动停止记为“已取消”，
// 超时点明是代理会话到期或单次注册超出时限。其它错误原样返回。
func normalizeCtxError(err error) error {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("注册超时（代理会话到期或单次注册超出时限）: %w", err)
	case errors.Is(err, context.Canceled):
		return fmt.Errorf("已取消: %w", err)
	}
	return err
}

// saveFailureShot 保存失败现场截图。用独立的限时上下文：任务 ctx 已取消（手动停止/
// 超时）时也要能截到图，那恰恰是最需要看现场的时候。
func saveFailureShot(page *rod.Page, in Input) {
	defer func() {
		if r := recover(); r != nil {
			in.logf("截图失败(panic): %v", r)
		}
	}()
	data, serr := page.Context(context.Background()).Timeout(15*time.Second).Screenshot(false, nil)
	if serr != nil || len(data) == 0 {
		in.logf("截图失败: %v", serr)
		return
	}
	in.SaveShot(data)
	in.logf("已保存失败现场截图")
}

// cleanUserAgent 与 grokreg 一致：去掉无头 Chrome UA 里的 Headless 标记。
func cleanUserAgent(ua string) string {
	ua = strings.TrimSpace(ua)
	ua = strings.ReplaceAll(ua, "HeadlessChrome", "Chrome")
	ua = strings.ReplaceAll(ua, "Headless", "")
	ua = strings.Join(strings.Fields(ua), " ")
	if !strings.Contains(ua, "Chrome/") {
		return userAgent
	}
	return ua
}

// passAdobeRide 用与下游一致的 cookie→token 交换探测账号是否被 Adobe ride 拦。
// 被拦时打开跳转核验页、自动填邮箱验证码过掉核验并重新采集会话；返回是否已更新会话。
func passAdobeRide(ctx context.Context, page *rod.Page, in Input, auth map[string]any) (map[string]any, bool) {
	cookie := cookieHeaderFromAuth(auth)
	if cookie == "" {
		return auth, false
	}
	jump, err := adobeRideJump(ctx, cookie, in.Proxy)
	if err != nil {
		in.logf("检查换 token 状态失败（不影响注册结果）: %v", err)
		return auth, false
	}
	if jump == "" {
		in.logf("cookie→token 交换成功，登录会话有效")
		return auth, false
	}
	if err := rideVerify(ctx, page, in, jump); err != nil {
		in.logf("自动通过身份核验失败: %v", err)
		return auth, false
	}
	if err := gotoStable(ctx, page, fireflyURL, in, 60*time.Second); err != nil {
		in.logf("核验后打开 Firefly 异常: %v", err)
	}
	newAuth, err := captureAuth(page, in)
	if err != nil {
		in.logf("核验后重新采集会话失败: %v", err)
		return auth, false
	}
	// 复验一次确认现在能换到 token。
	if jump2, e := adobeRideJump(ctx, cookieHeaderFromAuth(newAuth), in.Proxy); e == nil && jump2 == "" {
		in.logf("身份核验已通过，登录会话有效")
	} else {
		in.logf("身份核验后仍未能换到 token，可能需人工处理")
	}
	return newAuth, true
}

// rideVerify 打开 ride 身份核验页并用邮箱验证码过掉。取码与打开核验页并行：
// 核验页是 deeplink SPA，验证码框要几秒才渲染，这段时间正好用来收码。
func rideVerify(ctx context.Context, page *rod.Page, in Input, jump string) error {
	in.logf("检测到 Adobe 身份核验(ride_AdobeID_acct_evs)，打开核验页尝试用邮箱验证码通过")
	// 重置验证码基线，确保取到的是核验页新发的验证码而非注册阶段旧码。
	if in.ResetCodeBaseline != nil {
		in.ResetCodeBaseline()
	}
	codeCtx, cancelCode := context.WithCancel(ctx)
	defer cancelCode()
	type codeOutcome struct {
		code string
		err  error
	}
	codeCh := make(chan codeOutcome, 1)
	go func() {
		code, err := in.WaitCode(codeCtx)
		codeCh <- codeOutcome{code: code, err: err}
	}()
	verifyIn := in
	verifyIn.WaitCode = func(ctx context.Context) (string, error) {
		select {
		case out := <-codeCh:
			return out.code, out.err
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}

	if err := gotoStable(ctx, page, jump, in, 60*time.Second); err != nil {
		return fmt.Errorf("打开身份核验页失败: %w", err)
	}
	// 先等验证码框出现再处理，否则会误判为"无需验证"直接跳过。
	if !waitCleared(ctx, page, 30*time.Second, func() bool { return onEmailVerify(page, pageURL(page)) }) {
		return fmt.Errorf("等待身份核验页出现超时，当前页面: %s", trimText(pageURL(page), 120))
	}
	return handleEmailVerification(ctx, page, verifyIn)
}

// RescueRide 针对已注册但被 ride 卡住的号：用导出的 cookie 还原会话、打开核验页
// 自动用邮箱验证码过掉身份核验，再重新采集会话返回。cookies 为注册时导出的 cookie
// 列表（每项含 name/value/domain 等字段）。过验证失败不报错，返回当前会话由调用方判定。
func RescueRide(ctx context.Context, in Input, cookies []map[string]any) (res *Result, err error) {
	if in.Headless {
		in.logf("启动无头浏览器，还原会话过身份核验")
	} else {
		in.logf("启动可见浏览器，还原会话过身份核验")
	}
	rootBrowser, bridge, cleanup, err := launchAdobeBrowser(in)
	if err != nil {
		return nil, err
	}
	if bridge != nil {
		defer bridge.Close()
	}
	defer func() {
		// 关浏览器后清理 launcher 临时用户数据目录，避免残留 Profile 堆积
		closeAdobeBrowser(rootBrowser)
		cleanup()
	}()
	defer func() {
		if r := recover(); r != nil {
			err = flowPanicError(ctx, "Adobe 救回流程异常", r)
		}
		if err != nil {
			err = normalizeCtxError(err)
		}
	}()
	// 与注册流程一样把页面操作挂在 ctx 上，停止或超时时不会卡死。
	browser := rootBrowser.Context(ctx)

	page := browser.MustPage("")
	// 救回也套同一套反检测（webdriver/品牌/UA 一致）；救回只验证已有会话、不碰 Arkose
	// 建号，所以省掉出口地理查询那一步（geo 传 nil）。
	applyAdobeStealth(page, browser, nil, in)

	if err := setAdobeCookies(page, cookies); err != nil {
		return nil, fmt.Errorf("还原 cookie 失败: %w", err)
	}
	if err := gotoStable(ctx, page, fireflyURL, in, 90*time.Second); err != nil {
		in.logf("打开 Firefly 异常（继续尝试过核验）: %v", err)
	}
	// 恢复登录只需要 Cookie，无需等待编辑器或采集 ARP。
	auth, cerr := captureAuth(page, in)
	if cerr != nil {
		return nil, cerr
	}
	if newAuth, ok := passAdobeRide(ctx, page, in, auth); ok {
		auth = newAuth
	}
	return &Result{AuthJSON: auth}, nil
}

// setAdobeCookies 把导出的 cookie 列表注入浏览器，用于还原已注册号的登录态。
func setAdobeCookies(page *rod.Page, cookies []map[string]any) error {
	params := make([]*proto.NetworkCookieParam, 0, len(cookies))
	for _, c := range cookies {
		name, _ := c["name"].(string)
		if strings.TrimSpace(name) == "" {
			continue
		}
		value, _ := c["value"].(string)
		p := &proto.NetworkCookieParam{Name: name, Value: value}
		if d, ok := c["domain"].(string); ok {
			p.Domain = d
		}
		if pt, ok := c["path"].(string); ok {
			p.Path = pt
		}
		if b, ok := c["secure"].(bool); ok {
			p.Secure = b
		}
		if b, ok := c["httpOnly"].(bool); ok {
			p.HTTPOnly = b
		}
		if f, ok := c["expires"].(float64); ok && f > 0 {
			p.Expires = proto.TimeSinceEpoch(f)
		}
		if ss, ok := c["sameSite"].(string); ok {
			switch ss {
			case "Strict", "Lax", "None":
				p.SameSite = proto.NetworkCookieSameSite(ss)
			}
		}
		params = append(params, p)
	}
	if len(params) == 0 {
		return fmt.Errorf("无有效 cookie")
	}
	return page.SetCookies(params)
}

// cookieHeaderFromPage 直接从浏览器读全量 cookie 拼成 HTTP Cookie 请求头，
// 用于建号后立即探测换 token 状态（不必先采集整份会话）。
func cookieHeaderFromPage(page *rod.Page) string {
	all, err := proto.NetworkGetAllCookies{}.Call(page)
	if err != nil {
		return ""
	}
	parts := make([]string, 0, len(all.Cookies))
	for _, c := range all.Cookies {
		if strings.TrimSpace(c.Name) == "" {
			continue
		}
		parts = append(parts, c.Name+"="+c.Value)
	}
	return strings.Join(parts, "; ")
}

// cookieHeaderFromAuth 把 captureAuth 产出的 cookies 拼成 HTTP Cookie 请求头。
func cookieHeaderFromAuth(auth map[string]any) string {
	list := cookiesFromAuthMap(auth)
	parts := make([]string, 0, len(list))
	for _, ck := range list {
		name, _ := ck["name"].(string)
		if strings.TrimSpace(name) == "" {
			continue
		}
		value, _ := ck["value"].(string)
		parts = append(parts, name+"="+value)
	}
	return strings.Join(parts, "; ")
}

// adobeRideJump 做一次 cookie→token 交换：换到 token 返回空串（登录会话有效）；被 ride
// 身份核验拦住则返回跳转核验页的 URL；其它错误返回 err（调用方按不阻断处理）。
//
// 请求走的是住宅代理，偶尔会 “socks connect … EOF” 或超时。这类网络层错误（以及 429/5xx）
// 重试几次——只因为一次连接没通，就让「救回」不去做核验、让刚注册的号拿不到结论，太亏。
// Adobe 明确答复了（换到 token / 要求核验 / 拒绝）就不重试。
func adobeRideJump(ctx context.Context, cookie, proxy string) (string, error) {
	const tries = 3
	start := time.Now()
	var lastErr error
	for try := 1; try <= tries; try++ {
		jump, transient, err := adobeRideJumpOnce(ctx, cookie, proxy)
		if !transient {
			return jump, err
		}
		lastErr = err
		// 别拖太久：调用方后面还有别的步骤要做。
		if try == tries || time.Since(start) > 45*time.Second {
			break
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(rideRetryPause):
		}
	}
	return "", lastErr
}

// adobeRideJumpOnce 发一次交换请求。transient 表示这次失败只是暂时的（网络没通、被限流、
// 服务端 5xx），值得重试。
func adobeRideJumpOnce(ctx context.Context, cookie, proxy string) (jump string, transient bool, err error) {
	body := "client_id=" + adobeClientID + "&guest_allowed=true&scope=" + url.QueryEscape(adobeScope)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, adobeTokenURL, strings.NewReader(body))
	if err != nil {
		return "", false, err
	}
	req.Header.Set("content-type", "application/x-www-form-urlencoded;charset=UTF-8")
	req.Header.Set("origin", "https://firefly.adobe.com")
	req.Header.Set("referer", "https://firefly.adobe.com/")
	req.Header.Set("cookie", cookie)
	req.Header.Set("user-agent", userAgent)
	client := httpClientWithProxy(proxy)
	client.Timeout = 30 * time.Second
	defer client.CloseIdleConnections()
	resp, err := client.Do(req)
	if err != nil {
		// 任务自己被取消/超时不算“暂时性”，不重试。
		return "", ctx.Err() == nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var payload struct {
		Error       string `json:"error"`
		Jump        string `json:"jump"`
		AccessToken string `json:"access_token"`
	}
	_ = json.Unmarshal(raw, &payload)
	if resp.StatusCode == http.StatusOK && strings.TrimSpace(payload.AccessToken) != "" {
		return "", false, nil
	}
	if payload.Jump != "" {
		return payload.Jump, false, nil
	}
	transient = resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500
	return "", transient, fmt.Errorf("换 token 失败(%d) %s", resp.StatusCode, payload.Error)
}

// gotoStable 导航到目标 URL 并容忍 Adobe 的多级跳转：
// account.adobe.com 会连续重定向到 IMS 登录域，期间 CDP 目标可能短暂
// 报「target navigated or closed」，这里吞掉瞬时错误，轮询到 URL 稳定在
// adobe 域后返回，避免误判为注册失败。
func gotoStable(ctx context.Context, page *rod.Page, target string, in Input, timeout time.Duration) error {
	_ = rod.Try(func() { page.Timeout(timeout).MustNavigate(target) })
	return waitStable(ctx, page, target, timeout)
}

// waitStable 等当前导航落定：URL 稳定在 adobe 域后返回。
func waitStable(ctx context.Context, page *rod.Page, target string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var last string
	stable := 0
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		_ = rod.Try(func() { page.Timeout(8 * time.Second).MustWaitLoad() })
		u := pageURL(page)
		if strings.Contains(u, "adobe.com") {
			if u == last {
				if stable++; stable >= 1 {
					return nil
				}
			} else {
				stable = 0
				last = u
			}
		}
		time.Sleep(300 * time.Millisecond)
	}
	if last != "" {
		return nil
	}
	return fmt.Errorf("导航到 %s 超时", target)
}

// gotoCreateForm 从登录页进入「创建账号」表单（同时出现邮箱与密码输入框）。
// 登录页是 SPA，代理慢时偶发一直转圈、什么都不渲染；卡住就重新加载页面重试，
// 而不是干等到超时判失败（同一个号第二次点生产往往就过，就是这个原因）。
func gotoCreateForm(ctx context.Context, page *rod.Page, in Input) error {
	deadline := time.Now().Add(90 * time.Second)
	nextReload := time.Now().Add(stuckReloadAfter)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if hasSel(page, `input[name="username"]`) && hasSel(page, `input[name="password"]`) {
			in.logf("已进入创建账号表单")
			return nil
		}
		if time.Now().After(nextReload) {
			in.logf("登录页仍未渲染出创建账号入口，重新加载后再试")
			_ = gotoStable(ctx, page, signInURL, in, 45*time.Second)
			nextReload = time.Now().Add(stuckReloadAfter)
			continue
		}
		clickByText(page, `a,span,button`, `create an account`)
		time.Sleep(300 * time.Millisecond)
	}
	return fmt.Errorf("未能进入 Adobe 创建账号表单")
}

// fillStep1 填写邮箱+密码并提交第一步。整段最多重试 3 次：某次输入/提交
// 卡住或超时，就重新加载注册页、重新进入创建表单后再来一遍，而不是直接判失败
// （headed 模式下 React 表单偶发重渲染/节点失效，整体重试比单点重试更稳）。
func fillStep1(ctx context.Context, page *rod.Page, in Input, w *signupWatch) error {
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if attempt > 0 {
			in.logf("第一步重试第 %d 次：重新加载注册页", attempt)
			_ = gotoStable(ctx, page, signInURL, in, 60*time.Second)
			if err := gotoCreateForm(ctx, page, in); err != nil {
				lastErr = err
				continue
			}
		}
		if err := fillInput(ctx, page, `input[name="username"]`, in.Email, 45*time.Second); err != nil {
			lastErr = fmt.Errorf("输入邮箱失败: %w", err)
			continue
		}
		if onAccountExists(page) {
			return ErrAccountExists
		}
		if err := fillInput(ctx, page, `input[name="password"]`, in.Password, 30*time.Second); err != nil {
			lastErr = fmt.Errorf("输入密码失败: %w", err)
			continue
		}
		if onAccountExists(page) {
			return ErrAccountExists
		}
		in.logf("已填写邮箱与密码，提交第一步")
		// 提交后等待离开邮箱/密码步：出现姓名框、出现验证码框，或密码框消失。
		leftStep1 := func() bool {
			return hasSel(page, `input[name="firstname"]`) ||
				onEmailVerify(page, pageURL(page)) ||
				selGone(page, `input[name="password"]`)
		}
		if err := submitAndAdvance(ctx, page, in, w, leftStep1, 60*time.Second); err != nil {
			if isCtxError(err) || errors.Is(err, ErrArkoseChallenged) {
				return err // 换代理重开类：直接上交，别在本浏览器里重试
			}
			if ctx.Err() != nil {
				// ctx 已结束但错误本身带着更具体的原因（如打码一直没解出）：保留它，不再重试。
				return fmt.Errorf("提交第一步失败: %w", err)
			}
			if errors.Is(err, ErrAccountExists) || onAccountExists(page) {
				return ErrAccountExists
			}
			lastErr = fmt.Errorf("提交第一步失败: %w", err)
			if errors.Is(err, errCaptchaPuzzle) || errors.Is(err, errArkosePuzzle) || errors.Is(err, errArkoseUnsolved) {
				break // 图形验证是 IP 级风控，重新加载注册页也过不去
			}
			continue
		}
		return nil
	}
	return lastErr
}

// completeSignup 在第一步之后自适应处理后续步骤：邮箱验证与姓名/生日步
// 可能以任意顺序出现，循环处理直到两者都已完成、页面离开注册表单。
//
// 超时按“阶段”计算：每完成邮箱验证或创建账号提交，就重置 3 分钟窗口。
// Arkose 打码可能耗时数分钟，不能用进入函数时的固定截止时间把提交后的
// 结果检查窗口挤掉；判定超时前也会再查一次页面，避免刚好跳转完成被误判。
func completeSignup(ctx context.Context, page *rod.Page, in Input, w *signupWatch) error {
	const stepTimeout = 180 * time.Second
	// 建号成功后页面要经过 IMS 多级跳转才离开注册页。等这么久还没跳走就不再等：
	// 账号已经在了，后面会主动打开 Firefly 把会话落地。
	const settleAfterCreate = 45 * time.Second
	deadline := time.Now().Add(stepTimeout)
	extend := func() { deadline = time.Now().Add(stepTimeout) }
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		u := pageURL(page)
		created := w.created()
		// 建号接口已返回成功时不再看 URL 里的 error 字样：账号已经存在，这时判
		// “落到错误页”只会把一个建好的号丢掉。
		if !created && isSignupErrorURL(u) {
			return signupErrorPage(u, w)
		}
		if isSignupDoneURL(u) {
			in.logf("注册表单已完成")
			return nil
		}
		if onEmailVerify(page, u) {
			if err := handleEmailVerification(ctx, page, in); err != nil {
				return err
			}
			extend()
			continue
		}
		// 账号已建好就不要再填一遍资料重复提交了（只会得到“账号已存在”）。
		if !created && hasSel(page, `input[name="firstname"]`) {
			if err := fillStep2(ctx, page, in, w); err != nil {
				return err
			}
			extend()
			continue
		}
		if created && w.createdFor() > settleAfterCreate {
			in.logf("账号已创建，注册页没有自动跳转，直接进入会话采集")
			return nil
		}
		if time.Now().After(deadline) {
			// 页面可能刚好在超时边界跳转完成，失败前再确认一次。
			u = pageURL(page)
			if isSignupDoneURL(u) {
				in.logf("注册表单已完成")
				return nil
			}
			return fmt.Errorf("完成注册步骤超时（可能遇到额外校验，当前页面: %s）", urlRoute(u))
		}
		time.Sleep(300 * time.Millisecond)
	}
}

// signupErrorPage 生成“落到错误页”的错误，并带上建号接口的真实返回——同样是错误页，
// “接口拒绝建号”和“人机校验没跑完、建号请求根本没发出去”是两回事，处理办法也不同。
func signupErrorPage(u string, w *signupWatch) error {
	status, code := w.lastCreate()
	captcha := strings.Contains(strings.ToLower(code), "captcha")
	switch {
	case status == 0 && !w.observed():
		// 网络监听没有看到任何请求，无从判断原因，不乱下结论。
		return fmt.Errorf("注册落到错误页: %s", urlRoute(u))
	case status == 0:
		return fmt.Errorf("注册落到错误页：未收到建号接口返回（人机校验可能没完成，多为代理过慢或出口被风控）: %s", urlRoute(u))
	case captcha && w.injectedTokens() == 0:
		// 我们一枚 token 都没提交过，建号接口却一直回 captcha_required：是页面自己的人机
		// 校验没拿到结果。实测是这条出口加载不动 Arkose（脚本从开页起就卡着，会话请求
		// 一次都没发出去），页面等了二十来秒后在没有校验结果的情况下硬提交、被拒，连试
		// 几次就跳到 “Something went wrong”。账号没建成、也没碰打码——换一条代理重来
		// 即可，不该记成这个邮箱的一次注册失败。
		sessions, _ := w.arkoseSession()
		return fmt.Errorf("%w: 这条出口上 Adobe 的人机校验没能跑完（Arkose 会话 %d 次，建号接口返回 %d %s）",
			ErrProxyUnusable, sessions, status, code)
	case captcha:
		// 提交过打码 token，但页面在人机验证上反复不过后放弃了。
		return fmt.Errorf("注册落到错误页：图形验证未通过（建号接口返回 %d %s）: %s", status, code, urlRoute(u))
	case code != "":
		return fmt.Errorf("注册落到错误页：建号接口返回 %d %s: %s", status, code, urlRoute(u))
	default:
		return fmt.Errorf("注册落到错误页：建号接口返回 %d: %s", status, urlRoute(u))
	}
}

// urlRoute 取 URL 里真正有信息量的部分：主机 + 路径 + SPA 路由(#hash)。Adobe 注册页
// 的查询串是上千字符的回调参数，原样截断 200 字符根本看不到落在哪个页面。
func urlRoute(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return trimText(raw, 160)
	}
	route := u.Host + u.Path
	if u.Fragment != "" {
		route += "#" + trimText(u.Fragment, 80)
	}
	return route
}

// isSignupErrorURL 判断是否落到了 Adobe 的错误页。
func isSignupErrorURL(u string) bool {
	lu := strings.ToLower(strings.TrimSpace(u))
	return strings.Contains(lu, "/error") || strings.Contains(lu, "error=")
}

// isSignupDoneURL 判断注册表单是否已经完成（离开 signup/create-account 流程）。
// 空 URL（正在跳转）和邮箱验证页不算完成。
func isSignupDoneURL(u string) bool {
	lu := strings.ToLower(strings.TrimSpace(u))
	if lu == "" || isSignupErrorURL(lu) || !strings.Contains(lu, "adobe.com") {
		return false
	}
	for _, block := range []string{"signup", "create-account", "#/create", "email-verification", "/password"} {
		if strings.Contains(lu, block) {
			return false
		}
	}
	return true
}

func fillStep2(ctx context.Context, page *rod.Page, in Input, w *signupWatch) error {
	if err := fillInput(ctx, page, `input[name="firstname"]`, in.FirstName, 60*time.Second); err != nil {
		return fmt.Errorf("输入名字失败: %w", err)
	}
	if err := fillInput(ctx, page, `input[name="lastname"]`, in.LastName, 45*time.Second); err != nil {
		return fmt.Errorf("输入姓氏失败: %w", err)
	}

	month := ri(12)
	year := GenBirthYear()
	set, evErr := page.Eval(`(month, year) => {
		const setNative = (el, val) => {
			if (!el) return;
			const proto = el.tagName === 'SELECT' ? HTMLSelectElement.prototype : HTMLInputElement.prototype;
			const setter = Object.getOwnPropertyDescriptor(proto, 'value').set;
			setter.call(el, val);
			el.dispatchEvent(new Event('input', { bubbles: true }));
			el.dispatchEvent(new Event('change', { bubbles: true }));
		};
		const mo = document.querySelector('select[name="month"]');
		const yr = document.querySelector('input[name="bday-year"]');
		const cc = document.querySelector('select[name="countryCode"]');
		setNative(mo, String(month));
		setNative(yr, String(year));
		if (cc && cc.value !== 'US') setNative(cc, 'US');
		return JSON.stringify({ mo: mo && mo.value, yr: yr && yr.value, cc: cc && cc.value });
	}`, month, year)
	if evErr != nil {
		return fmt.Errorf("填写生日/地区失败: %w", evErr)
	}
	in.logf("已填写姓名与生日(%d/%d)/地区: %s", month+1, year, trimText(set.Value.Str(), 80))

	// 提交“创建账号”会立刻触发 Arkose。先做几秒真人交互（鼠标漂移+停顿），把这次会话的
	// 行为分抬一点，提高 Arkose 免题放行的概率——原来填完表单 3 秒内就提交，太机械。
	humanBeforeArkose(ctx, page)

	// 提交后等待离开姓名步（姓名框消失）或出现邮箱验证。
	leftStep2 := func() bool {
		return selGone(page, `input[name="firstname"]`) || onEmailVerify(page, pageURL(page))
	}
	if err := submitAndAdvance(ctx, page, in, w, leftStep2, 60*time.Second); err != nil {
		if isCtxError(err) || errors.Is(err, ErrAccountExists) || errors.Is(err, ErrProxyUnusable) || errors.Is(err, ErrArkoseChallenged) {
			return err
		}
		return fmt.Errorf("提交创建账号失败: %w", err)
	}
	if w.created() {
		in.logf("已提交创建账号（建号接口已返回成功）")
	} else {
		in.logf("已提交创建账号")
	}
	return nil
}

// errCaptchaPuzzle 表示 Adobe 弹出了 hCaptcha 图形验证（同一出口 IP 注册过多触发），
// 刷新页面无法消除，直接失败并提示换 IP 比反复重试更省时间。
var errCaptchaPuzzle = errors.New("触发 Adobe 图形验证（同 IP 注册过多），建议开启 2Captcha 打码、开启 Adobe 独立代理或降低注册频率")

// errArkosePuzzle 表示 Adobe 走到了 Arkose FunCaptcha。它和 hCaptcha 是两套
// 完全不同的接口，不能用 hCaptcha 的打码结果顶替。
var errArkosePuzzle = errors.New("触发 Adobe Arkose 图形验证，请在系统设置启用打码（YesCaptcha/2Captcha）后重试")

// errArkoseUnsolved 表示打码已启用并尝试过，但这道 Arkose 没解出来（UNSOLVABLE / 超时 /
// token 被拒）。与 errArkosePuzzle（压根没配打码）区分，免得已启用打码还提示去「启用打码」。
var errArkoseUnsolved = errors.New("Adobe Arkose 打码未通过：已尝试但未解出（UNSOLVABLE/超时），可重试；频繁如此多为打码服务对该 Arkose 解出率偏低")

// errArkoseTokenRejected 表示打码服务返回了 token，但 Adobe 没有接受：页面忽略了它，
// 或者服务端校验不通过又重新出题。这类情况应切换到备用打码服务重试，而不是用同一家
// 继续解。
var errArkoseTokenRejected = errors.New("Arkose token 未被 Adobe 接受")

// errVerifyStalled 表示提交之后页面一直在转圈、迟迟没有结论：人机校验既没出题也没
// 放行，建号请求也没返回。多见于代理太慢，Arkose 的脚本或题目资源加载不出来。
var errVerifyStalled = errors.New("提交后 Adobe 长时间没有结果，处理超时（人机校验既没出题也没放行，多为代理过慢，可重试）")

// ErrAccountExists 表示 Adobe 明确提示该邮箱已有账号。此时继续重试注册页
// 没有意义，应改用库存密码登录复用这个账号。
var ErrAccountExists = errors.New("Adobe 邮箱已有账号")

// ErrArkoseChallenged 表示 Arkose 真出了图形验证，而本次选择“换代理重开”而不是打码。
// 此刻账号还没创建，上层换一条代理重来即可（再碰一次“免题”），不浪费邮箱。
var ErrArkoseChallenged = errors.New("Arkose 出了图形验证，换会话重碰免题")

// onCaptchaPuzzle 检测 hCaptcha 验证弹窗（"Please solve a few puzzles"）。
func onCaptchaPuzzle(page *rod.Page) bool {
	return hasSel(page, `iframe[src*="hcaptcha.com"]`)
}

// arkoseActive 检测 Arkose 是否在页面上运行（arks-client/adobe 或 arkoselabs 的
// enforcement iframe，新版还会同时渲染 arkose-<id>-wrapper）。
//
// 注意它只说明“校验在跑”，不等于“出了谜题”。实测（2026-11）不出题的情况有两种：
//
//   - Arkose 会话带 sup=1（免题）：连 iframe 都不出现，页面立刻提交建号；
//   - 会话不带 sup=1：enforcement iframe 会全屏显示十秒左右，但里面不加载谜题，随后
//     自行完成、页面照常提交建号并成功。
//
// 第二种最容易误判——iframe 明明显示出来了，却不需要也没法打码。要不要解题只看
// arkoseGameURL（谜题 iframe 是否真的出现）。
func arkoseActive(page *rod.Page) bool {
	return hasSel(page, `iframe[src*="arkoselabs"],iframe[src*="arks-client"],div[class*="arkose-"]`)
}

// onAccountExists 检测 Adobe 创建账号页的“该邮箱已有账号”提示。
func onAccountExists(page *rod.Page) bool {
	res, err := page.Timeout(3 * time.Second).Eval(`() => (document.body ? document.body.innerText : '').toLowerCase()`)
	if err != nil {
		return false
	}
	s := res.Value.Str()
	return strings.Contains(s, "already exists") ||
		strings.Contains(s, "account with this email") ||
		strings.Contains(s, "已有账号")
}

// maxCaptchaSolves 单次提交里最多打码几次，避免反复失败白烧打码额度。
const maxCaptchaSolves = 2

// maxArkoseSolves 单次提交里最多解几次 Arkose；token 被拒时再解一次仍失败就
// 直接报错，避免无限循环。
const maxArkoseSolves = 4

// Arkose 的消息 id / blob 捕获逻辑已并入 adobeStealthJS（见 stealth.go），由
// applyAdobeStealth 在导航前统一 EvalOnNewDocument 注入。父页面 Arkose API 校验的 id 是
// 它自己生成的 io.id，不是 iframe hash 里的 session；直接拿 hash 里的 session 注入会被丢弃。

// arkoseChallenge 是 Arkose enforcement iframe 里的打码参数。iframe 的 hash
// 形如 #<publickey>&<session-id>&<parent-origin>；GameURL 是内层 game-core
// 谜题 iframe，2Captcha 只有拿这个 URL 当 pageurl 才能解出来。
type arkoseChallenge struct {
	Src       string
	PublicKey string
	SessionID string
	MessageID string
	Surl      string
	GameURL   string
	Blob      string
}

// arkoseInfo 从当前页面的 Arkose iframe 解析 publickey / session id / surl，
// 并读取提前捕获到的父页面消息 id。
func arkoseInfo(page *rod.Page) (*arkoseChallenge, error) {
	res, err := page.Timeout(10 * time.Second).Eval(`() => {
		const f = [...document.querySelectorAll('iframe')].find(x => /enforcement/.test(x.src) && /(arkoselabs|arks-client)/.test(x.src));
		if (!f) return '';
		const u = new URL(f.src);
		const parts = decodeURIComponent((u.hash || '').replace(/^#/, '')).split('&');
		return JSON.stringify({ src: f.src, pk: parts[0] || '', sid: parts[1] || '', surl: u.origin, mid: window.__adobeArkId || '', blob: window.__arkBlob || '' });
	}`)
	if err != nil {
		return nil, fmt.Errorf("读取 Arkose 参数失败: %w", err)
	}
	var raw struct {
		Src  string `json:"src"`
		PK   string `json:"pk"`
		SID  string `json:"sid"`
		Surl string `json:"surl"`
		MID  string `json:"mid"`
		Blob string `json:"blob"`
	}
	if json.Unmarshal([]byte(res.Value.Str()), &raw) != nil || raw.PK == "" {
		return nil, fmt.Errorf("未取到 Arkose publickey")
	}
	mid := raw.MID
	if mid == "" {
		mid = raw.SID
	}
	return &arkoseChallenge{Src: raw.Src, PublicKey: raw.PK, SessionID: raw.SID, MessageID: mid, Surl: raw.Surl, Blob: raw.Blob}, nil
}

// arkoseGameURL 从 CDP 的 frame tree 里找内层 game-core 谜题 iframe。它存在才说明
// Arkose 真的出了题、需要打码；免题放行时永远不会有这个 iframe。
func arkoseGameURL(page *rod.Page) string {
	p, cancel := withTimeout(page, 8*time.Second)
	defer cancel()
	res, err := proto.PageGetFrameTree{}.Call(p)
	if err != nil || res == nil || res.FrameTree == nil {
		return ""
	}
	var walk func(*proto.PageFrameTree) string
	walk = func(t *proto.PageFrameTree) string {
		if t == nil {
			return ""
		}
		if t.Frame != nil && strings.Contains(t.Frame.URL, "game-core") {
			return t.Frame.URL
		}
		for _, c := range t.ChildFrames {
			if u := walk(c); u != "" {
				return u
			}
		}
		return ""
	}
	return walk(res.FrameTree)
}

// solveArkose 用打码服务解一道已经出现的 Arkose 谜题（challenge.GameURL 必须已取到），
// 并把 token 以 Arkose iframe 完成事件的形式回送给页面。父页面监听 message 事件，并
// 校验 event.source / id，所以这里用 MessageEvent 构造事件，而不是直接改隐藏域。
//
// 只有确实出了题才会走到这里。旧版在这里干等谜题 iframe、等不到就报“打码未通过”，
// 把免题放行（账号正在被创建）的情况一律判成了失败。
func solveArkose(ctx context.Context, page *rod.Page, in Input, w *signupWatch, challenge *arkoseChallenge, advanced func() bool) error {
	ua := userAgent
	if v, err := page.Timeout(5 * time.Second).Eval(`navigator.userAgent`); err == nil && strings.TrimSpace(v.Value.Str()) != "" {
		ua = v.Value.Str()
	}
	if strings.TrimSpace(challenge.Blob) == "" {
		in.logf("检测到 Adobe Arkose 图形验证（未捕获到 blob，解出率会明显下降）")
	} else {
		in.logf("检测到 Adobe Arkose 图形验证")
	}
	seenCreates := w.createCount()
	token, err := in.Captcha.SolveFunCaptcha(ctx, challenge.PublicKey, challenge.GameURL, challenge.Surl, challenge.Blob, ua)
	if err != nil {
		return fmt.Errorf("Arkose 打码失败: %w", err)
	}
	if strings.TrimSpace(token) == "" {
		return fmt.Errorf("Arkose 打码返回空 token")
	}
	// 解题要几十秒到几分钟，这期间页面可能已经自己往前走了。
	if w.created() || advanced() {
		return nil
	}
	if err := injectArkoseToken(page, challenge, token); err != nil {
		return err
	}
	w.noteTokenInjected()
	in.logf("Arkose 打码成功")
	accepted, err := awaitArkoseVerdict(ctx, page, w, advanced, challenge.GameURL, seenCreates)
	if accepted {
		// 告诉打码方这枚 token 管用（多家打码时用来判断该优先用哪一家）。
		if fb, ok := in.Captcha.(SolverFeedback); ok {
			fb.TokenAccepted()
		}
	}
	return err
}

// awaitArkoseVerdict 注入 token 后等 Adobe 给结论。页面会把 token 交给建号接口，由
// 服务端向 Arkose 校验：
//
//   - 建号接口返回成功 / 页面推进        → 通过
//   - 建号接口返回错误（要求重新验证）     → token 被服务端拒绝
//   - 页面换了一道新题，或原题迟迟不消失   → token 没被接受
//
// 旧逻辑只看“谜题有没有消失”。可服务端拒绝时谜题同样会先消失、十几秒后再重弹，于是
// 被判成“通过”，下一轮继续用同一家打码服务——主打码的 token 一直被拒也永远切不到
// 备用，白白多烧一轮时间和额度。
//
// accepted 只在确认 token 被接受时为 true，供调用方反馈给打码服务。
func awaitArkoseVerdict(ctx context.Context, page *rod.Page, w *signupWatch, advanced func() bool, solvedGame string, seenCreates int) (accepted bool, err error) {
	const (
		verdictWait = 60 * time.Second
		stillThere  = 12 * time.Second
	)
	start := time.Now()
	for time.Since(start) < verdictWait {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if w.created() {
			return true, nil
		}
		if advanced() {
			// 表单消失不等于 token 被接受：Adobe 跳到错误页时表单同样会消失。能看到接口
			// 返回时只认建号接口的成功；看不到（监听没生效）才退回按页面变化判断。
			return !w.observed(), nil
		}
		if w.createCount() > seenCreates {
			status, code := waitCreateError(ctx, w)
			if code == "account_exists" {
				return false, ErrAccountExists
			}
			return false, fmt.Errorf("%w（建号接口返回 %d %s）", errArkoseTokenRejected, status, code)
		}
		switch game := arkoseGameURL(page); {
		case game != "" && game != solvedGame:
			return false, fmt.Errorf("%w（页面换了一道新题）", errArkoseTokenRejected)
		case game != "" && time.Since(start) > stillThere:
			return false, fmt.Errorf("%w（原题没有消失）", errArkoseTokenRejected)
		}
		time.Sleep(300 * time.Millisecond)
	}
	// 一分钟内没有明确结论：交回外层循环继续观察，不在这里下判断。
	return false, nil
}

// waitCreateError 读取最近一次建号返回的状态码和错误码。错误码要再读一次响应体，
// 是异步拿到的，这里稍等一下。
func waitCreateError(ctx context.Context, w *signupWatch) (status int, code string) {
	deadline := time.Now().Add(3 * time.Second)
	for {
		status, code = w.lastCreate()
		if code != "" || status < 400 || time.Now().After(deadline) || ctx.Err() != nil {
			return status, code
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func injectArkoseToken(page *rod.Page, challenge *arkoseChallenge, token string) error {
	// 1.40.0 的父页面只接受 source=window、id 为捕获到的 message id 的完成事件；
	// iframe 当 source 或 hash 里的 session 当 id 都会被静默忽略，页面会重弹 Arkose。
	mid := challenge.MessageID
	if mid == "" {
		mid = challenge.SessionID
	}
	ok, err := page.Timeout(15*time.Second).Eval(`(token, mid, src) => {
		const ev = new MessageEvent('message', {
			data: JSON.stringify({ message: 'challenge completed', id: mid, data: { token: token } }),
			origin: new URL(src).origin,
			source: window,
		});
		window.dispatchEvent(ev);
		return true;
	}`, token, mid, challenge.Src)
	if err != nil {
		return fmt.Errorf("注入 Arkose token 失败: %w", err)
	}
	if !ok.Value.Bool() {
		return fmt.Errorf("注入 Arkose token 失败")
	}
	return nil
}

// solveCaptcha 调打码服务解掉页面上的 hCaptcha，并把 token 回填进页面。
func solveCaptcha(ctx context.Context, page *rod.Page, in Input) error {
	sitekey, rqdata := hcaptchaInfo(page)
	if sitekey == "" {
		return fmt.Errorf("未取到 hCaptcha sitekey")
	}
	in.logf("检测到 hCaptcha（sitekey=%s），提交打码服务", trimText(sitekey, 40))
	token, err := in.Captcha.SolveHCaptcha(ctx, sitekey, pageURL(page), rqdata, userAgent)
	if err != nil {
		return err
	}
	if err := injectHCaptchaToken(page, token); err != nil {
		return fmt.Errorf("回填打码结果失败: %w", err)
	}
	in.logf("打码成功，已回填 token 并继续提交")
	return nil
}

// hcaptchaInfo 从 hCaptcha iframe 的 URL（参数可能在 query 或 hash 里）取 sitekey 与
// enterprise 版的 rqdata；取不到 iframe 时退回读 data-sitekey 属性。
func hcaptchaInfo(page *rod.Page) (sitekey, rqdata string) {
	res, err := page.Eval(`() => {
		const pick = (raw) => {
			const p = new URLSearchParams(raw.replace(/^[?#]/, ''));
			return { sitekey: p.get('sitekey') || '', rqdata: p.get('rqdata') || '' };
		};
		for (const f of document.querySelectorAll('iframe[src*="hcaptcha.com"]')) {
			try {
				const u = new URL(f.src);
				const a = pick(u.search), b = pick(u.hash);
				const sk = a.sitekey || b.sitekey;
				if (sk) return JSON.stringify({ sitekey: sk, rqdata: a.rqdata || b.rqdata });
			} catch (e) {}
		}
		const el = document.querySelector('[data-sitekey]');
		if (el) return JSON.stringify({ sitekey: el.getAttribute('data-sitekey'), rqdata: '' });
		return '';
	}`)
	if err != nil || res == nil {
		return "", ""
	}
	var info struct {
		Sitekey string `json:"sitekey"`
		Rqdata  string `json:"rqdata"`
	}
	if json.Unmarshal([]byte(res.Value.Str()), &info) != nil {
		return "", ""
	}
	return info.Sitekey, info.Rqdata
}

// injectHCaptchaToken 把打码拿到的 token 写进 h-captcha-response 隐藏域并触发
// 页面注册的 data-callback，让表单认为验证已通过。
func injectHCaptchaToken(page *rod.Page, token string) error {
	_, err := page.Eval(`(token) => {
		const setVal = (el) => {
			el.value = token;
			el.dispatchEvent(new Event('input', { bubbles: true }));
			el.dispatchEvent(new Event('change', { bubbles: true }));
		};
		const sel = 'textarea[name="h-captcha-response"],input[name="h-captcha-response"],textarea[name="g-recaptcha-response"]';
		const fields = document.querySelectorAll(sel);
		fields.forEach(setVal);
		if (!fields.length) {
			const ta = document.createElement('textarea');
			ta.name = 'h-captcha-response';
			ta.style.display = 'none';
			(document.querySelector('form') || document.body).appendChild(ta);
			setVal(ta);
		}
		const holder = document.querySelector('[data-callback]');
		const cb = holder && holder.getAttribute('data-callback');
		if (cb && typeof window[cb] === 'function') {
			try { window[cb](token); } catch (e) {}
		}
		return fields.length;
	}`, token)
	return err
}

const (
	// reclickEvery 页面毫无动静时隔多久补点一次提交按钮（首次点击偶尔不生效）。
	reclickEvery = 8 * time.Second
	// arkoseQuiet Arkose 最后一次网络活动之后多久内仍视为“校验还在进行”。
	arkoseQuiet = 15 * time.Second
	// verifyLimit 人机校验“既不出题也不放行”最多等多久。实测免题放行是秒级、自行完成
	// 也就十几二十秒；等到 90 秒还没结论基本就是这条出口上 Arkose 卡死了，换一条更划算。
	verifyLimit = 90 * time.Second
)

// submitAndAdvance 点击当前表单主按钮（Continue / Create account），并等到页面真正
// 进入下一步。判定以接口返回为准、页面元素为辅：
//
//   - 建号接口返回成功：账号已建好，直接算完成，不再等页面跳转。
//   - Arkose 出了谜题（出现 game-core iframe）：调打码服务解题。
//   - Arkose 在跑但没出题、或建号请求在途：这是免题放行或题目还在加载，只能等。
//     旧版在这里等 20 秒见不到谜题就判“打码未通过”，而账号往往正在被创建。
//   - 页面空闲且按钮可点：补点一次（Adobe 的按钮偶尔首次点击不生效）。
func submitAndAdvance(ctx context.Context, page *rod.Page, in Input, w *signupWatch, advanced func() bool, timeout time.Duration) error {
	// idleDeadline 只约束“页面毫无动静”的时长；校验在跑、请求在途、正在打码都会顺延。
	idleDeadline := time.Now().Add(timeout)
	touch := func() { idleDeadline = time.Now().Add(timeout) }
	var (
		solves, arkoseSolves int
		createFailures       int
		lastClick            time.Time
		verifyingSince       time.Time
		announced            bool
		lastTrace            string
		lastCreateLog        string
		seenCreates          = w.createCount()
	)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if w.created() || advanced() {
			return nil
		}
		traceSignupState(page, in, w, &lastTrace)

		// 页面已经跳到错误路由（Something went wrong）：直接收场。此刻表单还没卸载、
		// “Create account” 按钮看起来又能点了——继续往下走会对着错误页再点一次提交。
		if u := pageURL(page); isSignupErrorURL(u) {
			return signupErrorPage(u, w)
		}

		// 建号接口返回了非成功结果（成功的情况上面已经返回了）。
		if n := w.createCount(); n > seenCreates {
			seenCreates = n
			status, code := waitCreateError(ctx, w)
			// 页面被拒后会连着重提好几次，同样的返回只记一行。
			if line := fmt.Sprintf("建号接口返回 %d %s", status, code); line != lastCreateLog {
				lastCreateLog = line
				in.logf("%s", line)
			}
			switch {
			case code == "account_exists":
				return ErrAccountExists
			case strings.Contains(strings.ToLower(code), "captcha"):
				// 要求（重新）过人机验证，页面会自己再弹，回到循环里处理。
			default:
				if createFailures++; createFailures >= 2 {
					return fmt.Errorf("Adobe 拒绝创建账号（建号接口返回 %d %s）", status, code)
				}
			}
			verifyingSince, announced = time.Time{}, false
			touch()
		}

		if onCaptchaPuzzle(page) {
			if in.Captcha == nil || solves >= maxCaptchaSolves {
				return errCaptchaPuzzle
			}
			solves++
			if err := solveCaptcha(ctx, page, in); err != nil {
				in.logf("打码失败: %v", err)
				return errCaptchaPuzzle
			}
			lastClick = time.Time{} // 回填 token 后需要再点一次提交
			touch()                 // 打码耗时不算进提交超时
			continue
		}

		gameURL := arkoseGameURL(page)
		// 页面是否还在处理我们的提交：
		//   - 提交按钮在转圈（页面自己给出的最直接信号，实测整个人机校验期间都如此）；
		//   - Arkose 在页面上运行，或建号请求已发出未返回；
		//   - 点提交之后才触发的 Arkose 网络活动。注册页一打开就会预加载 Arkose 脚本，
		//     那和提交无关，算进来的话这里会一直等、永远不去点提交。
		verifying := gameURL == "" && (submitPending(page) || arkoseActive(page) || w.createInFlight() ||
			(!lastClick.IsZero() && w.arkoseBusySince(lastClick, arkoseQuiet)))
		switch {
		case gameURL != "":
			// 真的出题了。默认不打码（实测基本解不开），直接放弃本次会话、换代理重开，
			// 再碰一次“免题”往往更快更稳；账号还没创建，重开不浪费邮箱。
			if in.RerollOnArkose {
				in.logf("Arkose 出题了：放弃本次会话，换一条代理重开（比死磕打码更快命中免题）")
				return ErrArkoseChallenged
			}
			// 配置成坚持打码时才走打码。
			if in.Captcha == nil {
				return errArkosePuzzle
			}
			if arkoseSolves >= maxArkoseSolves {
				return errArkoseUnsolved
			}
			arkoseSolves++
			challenge, err := arkoseInfo(page)
			if err != nil {
				in.logf("读取 Arkose 参数失败: %v", err)
				return errArkoseUnsolved
			}
			challenge.GameURL = gameURL
			switch err = solveArkose(ctx, page, in, w, challenge, advanced); {
			case err == nil:
			case errors.Is(err, ErrAccountExists):
				return err
			case errors.Is(err, errArkoseTokenRejected):
				in.logf("%v", err)
				// 配了多家打码时换另一家再试；只有真的换了才提示。
				if fb, ok := in.Captcha.(SolverFeedback); ok && fb.TokenRejected() {
					in.logf("这家打码服务的 token 未通过，后续改用备用打码服务")
				}
			default:
				in.logf("%v", err)
				switch cerr := ctx.Err(); {
				case cerr == nil:
					return errArkoseUnsolved
				case errors.Is(cerr, context.DeadlineExceeded):
					// 时间全耗在这道题上直到超时：如实报“打码没解出”，而不是笼统的
					// “注册超时”——该换打码商/换 IP，而不是去查网络。
					return fmt.Errorf("%w（一直没解出，直到单次注册超时）", errArkoseUnsolved)
				default:
					return cerr // 手动停止
				}
			}
			seenCreates = w.createCount()
			verifyingSince, announced = time.Time{}, false
			touch()

		case verifying:
			// 校验在跑或建号请求已发出，但没有谜题可解：等结果。
			if verifyingSince.IsZero() {
				verifyingSince = time.Now()
			}
			if !announced && time.Since(verifyingSince) > 4*time.Second {
				// 只有确实看到 Arkose 在跑才说是人机校验，否则只是页面请求还没返回。
				if arkoseActive(page) || (!lastClick.IsZero() && w.arkoseBusySince(lastClick, time.Minute)) {
					announced = true
					in.logf("Adobe 正在后台做人机校验（暂未出题），等待结果")
				} else if time.Since(verifyingSince) > 12*time.Second {
					announced = true
					in.logf("提交后页面仍在处理，等待 Adobe 返回")
				}
			}
			if time.Since(verifyingSince) > verifyLimit {
				// 卡死的会话和“出题”一样，换一条代理重开最划算（账号还没创建）。
				if in.RerollOnArkose {
					in.logf("人机校验卡住（既没出题也没放行），换一条代理重开")
					return ErrArkoseChallenged
				}
				return errVerifyStalled
			}
			touch()

		default:
			if time.Now().After(idleDeadline) {
				if w.created() || advanced() {
					return nil
				}
				return fmt.Errorf("提交后页面未进入下一步")
			}
			if time.Since(lastClick) >= reclickEvery {
				clickPrimary(page)
				lastClick = time.Now()
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// clickPrimary 点击表单主按钮：优先可点的 type=submit，否则按按钮文字兜底。
//
// 不等待按钮变成可点：暂时点不了（表单校验没过/请求在途）就直接返回 false，由调用方
// 下一轮再试。旧版会在这里阻塞 10 秒，这期间对页面状态一无所知。
func clickPrimary(page *rod.Page) bool {
	p, cancel := withTimeout(page, 8*time.Second)
	defer cancel()
	// 提交后按钮进入处理中状态时只会带 aria-disabled="true"（不带 disabled 属性），
	// 两种都要排除，否则会对着一个正在转圈的按钮反复点击。
	if els, err := p.Elements(`button[type="submit"]:not([disabled]):not([aria-disabled="true"])`); err == nil {
		for _, el := range els {
			// 页面可能同时渲染多份表单（一份隐藏），只点可见的那个。
			if visible, verr := el.Visible(); verr != nil || !visible {
				continue
			}
			if mouseClickElement(el) {
				return true
			}
			return el.Click(proto.InputMouseButtonLeft, 1) == nil
		}
	}
	return clickButtonExact(page, "continue", "create account")
}

// submitPending 提交按钮是否处于“处理中”：aria-disabled="true" 且里面在转圈。
// 只是置灰但不转圈的按钮（表单校验没过）不算，那种情况页面并没有在处理什么。
func submitPending(page *rod.Page) bool {
	p, cancel := withTimeout(page, 6*time.Second)
	defer cancel()
	res, err := p.Eval(`() => {
		const visible = el => !!(el.offsetWidth || el.offsetHeight || el.getClientRects().length);
		return [...document.querySelectorAll('button[type="submit"]')].some(b =>
			visible(b) && b.getAttribute('aria-disabled') === 'true' &&
			!!b.querySelector('[role="progressbar"],[class*="oader"],[class*="rogress"]'));
	}`)
	if err != nil {
		return false
	}
	return res.Value.Bool()
}

// clickButtonExact 点击文字与给定文案完全一致（忽略大小写与首尾空白）的可见按钮。
// 必须精确匹配：注册页上还有 “Continue with Google” 这类第三方登录按钮，按“包含
// continue”去点会误点到它们，把页面带去 Google 登录。
func clickButtonExact(page *rod.Page, texts ...string) bool {
	p, cancel := withTimeout(page, 8*time.Second)
	defer cancel()
	ok, err := p.Eval(`(wanted) => {
		const visible = el => !!(el.offsetWidth || el.offsetHeight || el.getClientRects().length);
		const el = [...document.querySelectorAll('button')].find(e =>
			visible(e) && !e.disabled && e.getAttribute('aria-disabled') !== 'true' &&
			wanted.includes((e.textContent || '').trim().toLowerCase()));
		if (!el) return false;
		el.click();
		return true;
	}`, texts)
	if err != nil {
		return false
	}
	return ok.Value.Bool()
}

// signupStateJS 采集注册页当前状态的快照（跟踪输出用）。
const signupStateJS = `() => {
	const vis = e => !!(e.offsetWidth || e.offsetHeight || e.getClientRects().length);
	const short = (s, n) => (s || '').toString().replace(/\s+/g, ' ').trim().slice(0, n);
	const frames = [...document.querySelectorAll('iframe')].map(f => {
		let where = '';
		try { const u = new URL(f.src); where = u.host + u.pathname.slice(0, 44); } catch (_) { where = short(f.src, 44); }
		return where + (vis(f) ? '[显]' : '[隐]') + f.offsetWidth + 'x' + f.offsetHeight;
	});
	const ark = [...document.querySelectorAll('[class*="arkose"],[id*="arkose"]')].map(e =>
		e.tagName.toLowerCase() + '.' + short(e.className, 48) + (vis(e) ? '[显]' : '[隐]'));
	const btns = [...document.querySelectorAll('button[type="submit"]')].filter(vis).map(b =>
		'"' + short(b.textContent, 24) + '"' + (b.disabled ? ' disabled' : '') +
		(b.getAttribute('aria-disabled') ? ' aria-disabled=' + b.getAttribute('aria-disabled') : '') +
		(b.querySelector('[role="progressbar"],[class*="oader"],[class*="rogress"]') ? ' 转圈' : ''));
	return JSON.stringify({
		route: location.host + short(location.hash, 60),
		firstname: !!document.querySelector('input[name="firstname"]'),
		frames, ark, btns,
		text: short(document.body ? document.body.innerText : '', 150),
	});
}`

// traceSignupState 把页面与网络的当前状态写到跟踪输出（仅诊断时启用，生产环境为空
// 操作）。只在状态变化时输出一行，便于对着时间线看 Adobe 每一步到底做了什么。
func traceSignupState(page *rod.Page, in Input, w *signupWatch, last *string) {
	if in.Trace == nil {
		return
	}
	p, cancel := withTimeout(page, 6*time.Second)
	res, err := p.Eval(signupStateJS)
	cancel()
	snap := ""
	if err != nil {
		snap = "页面状态读取失败: " + trimText(err.Error(), 80)
	} else {
		snap = res.Value.Str()
	}
	if game := arkoseGameURL(page); game != "" {
		snap += " game=" + trimText(game, 110)
	}
	sessions, suppressed := w.arkoseSession()
	snap += fmt.Sprintf(" | arkose会话=%d 免题=%t 活动中=%t 建号在途=%t 建号返回=%d",
		sessions, suppressed, w.arkoseBusy(arkoseQuiet), w.createInFlight(), w.createCount())
	if snap != *last {
		*last = snap
		in.tracef("dom  %s", snap)
	}
}

// handleEmailVerification 处理 Adobe「验证您的身份」邮箱验证码页面（自动取码填入）。
func handleEmailVerification(ctx context.Context, page *rod.Page, in Input) error {
	for attempt := 0; attempt < 2; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !onEmailVerify(page, pageURL(page)) {
			return nil
		}
		in.logf("检测到 Adobe 邮箱验证码页面，等待验证码（最多 2 分钟）")
		codeCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		code, err := in.WaitCode(codeCtx)
		cancel()
		if err != nil {
			return fmt.Errorf("获取邮箱验证码失败: %w", err)
		}
		if err = fillInput(ctx, page, `input.PinInput-Input`, code, 45*time.Second); err != nil {
			return fmt.Errorf("填写验证码失败: %w", err)
		}
		// 填满后 Adobe 通常自动提交；再点一次主按钮并按回车兜底。
		clickPrimary(page)
		if pin, perr := waitVisible(page, `input.PinInput-Input`, 10*time.Second); perr == nil {
			_ = pin.Type(input.Enter)
		}
		if waitCleared(ctx, page, 25*time.Second, func() bool { return !onEmailVerify(page, pageURL(page)) }) {
			in.logf("邮箱验证码校验通过")
			return nil
		}
		// 记录页面实际提示，区分“码错/过期”与“按钮没点上”。
		if txt, terr := page.Timeout(5 * time.Second).Eval(`document.body ? document.body.innerText : ''`); terr == nil {
			in.logf("验证码未通过，页面提示: %s", trimText(txt.Value.Str(), 200))
		}
		if attempt == 0 {
			clickByText(page, `button,a,span`, `resend code`)
			clickByText(page, `button,a,span`, `resend`)
			clickByText(page, `button,a,span`, `重新发送`)
			if in.ResetCodeBaseline != nil {
				in.ResetCodeBaseline()
			}
			in.logf("已请求重发验证码，等待新邮件后重试一次")
			continue
		}
		return fmt.Errorf("邮箱验证码校验未通过")
	}
	return fmt.Errorf("邮箱验证码校验未通过")
}

func waitFireflyReady(ctx context.Context, page *rod.Page, in Input, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		u := pageURL(page)
		if onEmailVerify(page, u) {
			time.Sleep(1 * time.Second)
			continue
		}
		if strings.Contains(u, "firefly.adobe.com") {
			ready, err := page.Timeout(3 * time.Second).Eval(`() => {
				try {
					return !!sessionStorage.getItem('riskSessionId') &&
						!!(window.SherlockSdk && typeof window.SherlockSdk.Sherlock === 'function');
				} catch (_) { return false; }
			}`)
			if err == nil && ready.Value.Bool() {
				in.logf("Firefly 编辑器已就绪")
				return nil
			}
		}
		time.Sleep(300 * time.Millisecond)
	}
	return fmt.Errorf("等待 Firefly 编辑器与 ARP SDK 就绪超时，当前页面: %s", trimText(pageURL(page), 160))
}

// captureArpSessionToken 取 Firefly 的 x-arp-session-id。
// ArpJS（Sherlock）用 sessionStorage.riskSessionId 生成加密 token，再通过
// tokenCallback 交给 Firefly；这里按同样方式主动实例化一次 Sherlock，
// 把回调值捕获下来，不需要真的发起一次生图请求。
func captureArpSessionToken(page *rod.Page, in Input) string {
	readStr := func(expr string) string {
		res, err := page.Timeout(8 * time.Second).Eval(expr)
		if err != nil {
			return ""
		}
		return strings.TrimSpace(res.Value.Str())
	}
	// ArpJS 往往要等 Firefly 页面交互后才加载；缺 riskSessionId 时轻触一下提示框。
	// Firefly 落地页不会加载 ArpJS；先进入编辑器视图再采集。
	if !strings.Contains(pageURL(page), "view=generate") {
		if err := gotoStable(context.Background(), page, "https://firefly.adobe.com/generate/images?view=generate", in, 60*time.Second); err != nil {
			in.logf("打开 Firefly 编辑器失败: %v", err)
		}
	}
	for i := 0; i < 45; i++ {
		if readStr(`sessionStorage.getItem('riskSessionId')||''`) != "" &&
			readStr(`(window.SherlockSdk && typeof window.SherlockSdk.Sherlock) ? '1' : ''`) != "" {
			break
		}
		switch i {
		case 2, 7, 12, 17, 22, 27, 32:
			_, _ = page.Timeout(5 * time.Second).Eval(`() => {
				const visible = e => !!(e.offsetWidth || e.offsetHeight || e.getClientRects().length);
				const t = [...document.querySelectorAll('textarea, [contenteditable="true"]')].find(visible) || document.querySelector('textarea');
				if (!t) return false;
				t.focus();
				t.value = 'a';
				t.dispatchEvent(new Event('input', { bubbles: true }));
				t.dispatchEvent(new Event('change', { bubbles: true }));
				return true;
			}`)
		}
		time.Sleep(1 * time.Second)
	}
	res, err := page.Timeout(60 * time.Second).Eval(`() => new Promise((resolve) => {
		let done = false;
		const diag = {};
		const finish = (v) => { if (!done) { done = true; resolve(String(v || '')); } };
		try {
			const sid = sessionStorage.getItem('riskSessionId') || '';
			diag.sid = !!sid;
			diag.sdk = !!(window.SherlockSdk && window.SherlockSdk.Sherlock);
			if (!sid || !window.SherlockSdk || !window.SherlockSdk.Sherlock) return finish('DIAG:' + JSON.stringify(diag));
			const cfg = {
				clientId: 'clio-playground-web',
				sessionId: sid,
				prodEnv: true,
				logging: false,
				vendors: ['forter', 'arkose', 'bfp'],
				tokenCallback: function (token) { finish(token); }
			};
			const inst = new window.SherlockSdk.Sherlock(cfg);
			diag.inst = !!inst;
			diag.build = typeof (inst && inst._buildAndSendSessionToken);
			setTimeout(function () {
				try { inst._buildAndSendSessionToken(); diag.called = true; }
				catch (e) { diag.callErr = String(e); }
			}, 2500);
		} catch (e) { diag.err = String(e); }
		setTimeout(function () { finish('DIAG:' + JSON.stringify(diag)); }, 20000);
	})`)
	if err != nil {
		in.logf("ARP token 采集失败: %v", err)
		return ""
	}
	token := strings.TrimSpace(res.Value.Str())
	if strings.HasPrefix(token, "DIAG:") {
		in.logf("ARP token 采集诊断: %s", trimText(strings.TrimPrefix(token, "DIAG:"), 200))
		return ""
	}
	if token == "" {
		in.logf("等待 ARP session token 超时（页面 %s）", trimText(pageURL(page), 120))
		return ""
	}
	in.logf("已捕获 ARP session token")
	return token
}

func captureAuth(page *rod.Page, in Input) (map[string]any, error) {
	if !strings.Contains(pageURL(page), "adobe.com") {
		_ = gotoStable(context.Background(), page, "https://firefly.adobe.com/", in, 60*time.Second)
	}

	all, err := proto.NetworkGetAllCookies{}.Call(page)
	if err != nil {
		return nil, fmt.Errorf("读取 Cookie 失败: %w", err)
	}
	cookieList := make([]map[string]any, 0, len(all.Cookies))
	for _, c := range all.Cookies {
		cookieList = append(cookieList, map[string]any{
			"name":     c.Name,
			"value":    c.Value,
			"domain":   c.Domain,
			"path":     c.Path,
			"expires":  c.Expires,
			"httpOnly": c.HTTPOnly,
			"secure":   c.Secure,
			"sameSite": c.SameSite,
		})
	}

	// 登录靠的是上面的 Cookie；storage 只是附带信息。页面正在跳转时这次读取可能失败，
	// 失败就留空，不能因为它把已经拿到的 Cookie 一起丢掉（以前这里用 MustEval，一 panic
	// 整次注册就判失败了）。
	storage := map[string]any{}
	if res, serr := page.Timeout(10 * time.Second).Eval(`() => {
		const read = (storage) => { try { return Object.fromEntries(Object.entries(storage)); } catch (_) { return {}; } };
		return JSON.stringify({
			localStorage: read(window.localStorage),
			sessionStorage: read(window.sessionStorage),
			location: location.href
		});
	}`); serr == nil {
		_ = json.Unmarshal([]byte(res.Value.Str()), &storage)
	}

	return map[string]any{
		"auth_mode":   "adobe_browser_session",
		"platform":    "adobe",
		"product":     "firefly",
		"email":       in.Email,
		"first_name":  in.FirstName,
		"last_name":   in.LastName,
		"captured_at": time.Now().UTC().Format(time.RFC3339),
		"cookies":     cookieList,
		"storage":     storage,
	}, nil
}

/* ===== 通用小工具 ===== */

// withTimeout 返回一个带独立超时的页面副本和对应的取消函数。轮询里高频调用的查询
// 都走它：页面卡在导航中时 CDP 调用可能迟迟不返回，没有超时的话整个注册任务会一直
// 挂在那一次调用上。用完立刻 cancel，不像 page.Timeout 那样把定时器留到自然到期。
func withTimeout(page *rod.Page, d time.Duration) (*rod.Page, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(page.GetContext(), d)
	return page.Context(ctx), cancel
}

func pageURL(page *rod.Page) string {
	p, cancel := withTimeout(page, 8*time.Second)
	defer cancel()
	info, err := p.Info()
	if err != nil || info == nil {
		return ""
	}
	return info.URL
}

// onEmailVerify 判断当前是否停留在 Adobe 邮箱验证码页面。
func onEmailVerify(page *rod.Page, u string) bool {
	if strings.Contains(u, "email-verification") {
		return true
	}
	return hasSel(page, `input.PinInput-Input`)
}

func hasSel(page *rod.Page, selector string) bool {
	p, cancel := withTimeout(page, 8*time.Second)
	defer cancel()
	has, _, err := p.Has(selector)
	if err != nil {
		return false
	}
	return has
}

// selGone 只有明确查到“选择器已不在页面上”才返回 true。查询失败（页面跳转中、超时）
// 一律算“不确定”——用 !hasSel 判断的话，一次 CDP 抖动就会被当成“表单已提交、页面
// 已推进”。
func selGone(page *rod.Page, selector string) bool {
	p, cancel := withTimeout(page, 8*time.Second)
	defer cancel()
	has, _, err := p.Has(selector)
	return err == nil && !has
}

// fillInput 往输入框写入文本：优先逐字符人工输入（有真实按键节奏，降低被
// Adobe 行为风控判为机器人、进而触发 ride 身份核验的概率），人工输入未生效
// 时再退回原生 setter 兜底。每步都有独立超时并在总预算内重试。
func fillInput(ctx context.Context, page *rod.Page, selector, value string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		lastErr = func() error {
			// 先确认输入框已出现（有独立超时，不会拖到几分钟）。
			el, err := waitVisible(page, selector, 12*time.Second)
			if err != nil {
				return err
			}
			// 优先逐字符人工输入（真实按键事件+节奏，最像真人）。
			if err := typeHuman(el, value); err != nil {
				return err
			}
			if inputValue(page, selector) == value {
				return nil
			}
			// 人工输入未生效（React 重渲染替换了节点等），退回原生 setter 兜底。
			if err := setInputValue(page, selector, value); err != nil {
				return err
			}
			if got := inputValue(page, selector); got != value {
				return fmt.Errorf("写入后内容不符(实际长度 %d)", len(got))
			}
			return nil
		}()
		if lastErr == nil {
			return nil
		}
		time.Sleep(400 * time.Millisecond)
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("等待输入框超时")
	}
	return lastErr
}

// setInputValue 聚焦输入框并用原生 setter 赋值、派发 input/change，兼容 React
// 受控组件。带独立超时，避免 CDP 卡顿时单次 eval 阻塞过久。
func setInputValue(page *rod.Page, selector, value string) error {
	ok, err := page.Timeout(10*time.Second).Eval(`(selector, value) => {
		const els = [...document.querySelectorAll(selector)];
		const visible = e => !!(e.offsetWidth || e.offsetHeight || e.getClientRects().length);
		const el = els.find(visible) || els[0];
		if (!el) return false;
		el.focus();
		const setter = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value').set;
		setter.call(el, value);
		el.dispatchEvent(new Event('input', { bubbles: true }));
		el.dispatchEvent(new Event('change', { bubbles: true }));
		return true;
	}`, selector, value)
	if err != nil {
		return err
	}
	if !ok.Value.Bool() {
		return fmt.Errorf("未找到输入框 %s", selector)
	}
	return nil
}

func inputValue(page *rod.Page, selector string) string {
	got, err := page.Timeout(8*time.Second).Eval(`selector => {
		const els = [...document.querySelectorAll(selector)];
		const visible = e => !!(e.offsetWidth || e.offsetHeight || e.getClientRects().length);
		const el = els.find(visible) || els[0];
		return el ? el.value : '';
	}`, selector)
	if err != nil {
		return ""
	}
	return got.Value.Str()
}

// waitVisible 等待选择器命中的「可见」元素：页面可能同时渲染多份表单
// （一份隐藏），首个匹配不一定可见，这里在所有匹配里挑第一个可见的。
func waitVisible(page *rod.Page, selector string, timeout time.Duration) (*rod.Element, error) {
	deadline := time.Now().Add(timeout)
	for {
		els, err := page.Timeout(6 * time.Second).Elements(selector)
		if err == nil {
			for _, el := range els {
				if v, verr := el.Visible(); verr == nil && v {
					return el.CancelTimeout().Timeout(15 * time.Second), nil
				}
			}
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("等待可见元素超时: %s", selector)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func waitCleared(ctx context.Context, page *rod.Page, timeout time.Duration, cleared func() bool) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return false
		}
		if cleared() {
			return true
		}
		_ = page
		time.Sleep(300 * time.Millisecond)
	}
	return cleared()
}

// clickByText 点击选择器命中的、可见且文本匹配（大小写不敏感）的第一个元素。
func clickByText(page *rod.Page, selector, lowerText string) bool {
	p, cancel := withTimeout(page, 8*time.Second)
	defer cancel()
	ok, err := p.Eval(`(selector, needle) => {
		const visible = el => !!(el.offsetWidth || el.offsetHeight || el.getClientRects().length);
		const el = [...document.querySelectorAll(selector)].find(e =>
			visible(e) && (e.textContent || '').trim().toLowerCase().includes(needle));
		if (!el) return false;
		el.click();
		return true;
	}`, selector, lowerText)
	if err != nil {
		return false
	}
	return ok.Value.Bool()
}

func typeHuman(el *rod.Element, text string) error {
	if el == nil {
		return fmt.Errorf("nil element")
	}
	_ = el.ScrollIntoView()
	// 点击聚焦可能因浮层遮挡一直等「可交互」直到超时；限时尝试，失败改用 JS 聚焦
	if err := rod.Try(func() { el.Timeout(5 * time.Second).MustClick() }); err != nil {
		if _, ferr := el.Eval(`() => this.focus()`); ferr != nil {
			return ferr
		}
	}
	_ = el.SelectAllText()
	_ = el.Input("")
	for _, r := range text {
		if err := el.Input(string(r)); err != nil {
			return err
		}
		time.Sleep(25*time.Millisecond + time.Duration(ri(45))*time.Millisecond)
	}
	return nil
}

func mouseClickElement(el *rod.Element) bool {
	if el == nil {
		return false
	}
	_ = el.ScrollIntoView()
	shape, err := el.Shape()
	if err != nil || shape == nil {
		return el.Click(proto.InputMouseButtonLeft, 1) == nil
	}
	pt := shape.OnePointInside()
	if pt == nil {
		if box := shape.Box(); box != nil {
			return mouseClickAt(el.Page(), box.X+box.Width/2, box.Y+box.Height/2)
		}
		return el.Click(proto.InputMouseButtonLeft, 1) == nil
	}
	return mouseClickAt(el.Page(), pt.X, pt.Y)
}

func mouseClickAt(page *rod.Page, x, y float64) bool {
	if x < 0 || y < 0 {
		return false
	}
	mouse := page.Mouse
	if err := mouse.MoveLinear(proto.NewPoint(x, y), 8+ri(8)); err != nil {
		if err2 := mouse.MoveTo(proto.NewPoint(x, y)); err2 != nil {
			return cdpClick(page, x, y)
		}
	}
	time.Sleep(40*time.Millisecond + time.Duration(ri(90))*time.Millisecond)
	if err := mouse.Click(proto.InputMouseButtonLeft, 1); err != nil {
		return cdpClick(page, x, y)
	}
	return true
}

func cdpClick(page *rod.Page, x, y float64) bool {
	_ = (proto.InputDispatchMouseEvent{
		Type: proto.InputDispatchMouseEventTypeMouseMoved,
		X:    x, Y: y,
	}).Call(page)
	time.Sleep(30 * time.Millisecond)
	_ = (proto.InputDispatchMouseEvent{
		Type: proto.InputDispatchMouseEventTypeMousePressed,
		X:    x, Y: y,
		Button:     proto.InputMouseButtonLeft,
		ClickCount: 1,
	}).Call(page)
	time.Sleep(40*time.Millisecond + time.Duration(ri(40))*time.Millisecond)
	err := (proto.InputDispatchMouseEvent{
		Type: proto.InputDispatchMouseEventTypeMouseReleased,
		X:    x, Y: y,
		Button:     proto.InputMouseButtonLeft,
		ClickCount: 1,
	}).Call(page)
	return err == nil
}

// adobeChromiumBin 在 Adobe 专用 rod 目录（browser-adobe）管理 Chromium，
// 与 GPT/Grok 流程各自隔离，彼此不共享浏览器二进制或用户目录。
func adobeChromiumBin() (string, error) {
	b := launcher.NewBrowser()
	b.RootDir = filepath.Join(filepath.Dir(launcher.DefaultBrowserDir), "browser-adobe")
	return b.Get()
}

func availableLoopbackPort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if err = ln.Close(); err != nil {
		return 0, err
	}
	return port, nil
}

func trimText(s string, n int) string {
	s = strings.TrimSpace(strings.Join(strings.Fields(s), " "))
	if len(s) <= n {
		return s
	}
	return s[:n]
}
