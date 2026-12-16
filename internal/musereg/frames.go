package musereg

import (
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
	"github.com/ysmood/gson"
)

// frameRef 是一个已定位到隔离世界的 frame：所有 JS 探针都在这个世界里求值。
type frameRef struct {
	ID    proto.PageFrameID
	URL   string
	world proto.RuntimeExecutionContextID
	page  *rod.Page
}

// screenshotPng 是所有截图共用的参数。
var screenshotPng = proto.PageCaptureScreenshot{
	Format: proto.PageCaptureScreenshotFormatPng,
}

// museFrames 遍历顶层页帧树，返回「目标站点确实是 muse.ai」的 frame。
// Shifter 把被代理站点塞进 /service/<urlencoded>，因此必须解码后取 host 判断，
// 否则 x-marketing.fbthirdpartypixel.com 之类带 muse.ai 字样的追踪帧会被误判。
func museFrames(page *rod.Page) []frameRef {
	tree, err := (&proto.PageGetFrameTree{}).Call(page)
	if err != nil || tree == nil || tree.FrameTree == nil {
		return nil
	}
	var out []frameRef
	var walk func(*proto.PageFrameTree)
	walk = func(t *proto.PageFrameTree) {
		if t == nil || t.Frame == nil {
			return
		}
		if isMuseFrameURL(t.Frame.URL) {
			out = append(out, frameRef{ID: t.Frame.ID, URL: t.Frame.URL, page: page})
		}
		for _, child := range t.ChildFrames {
			walk(child)
		}
	}
	walk(tree.FrameTree)
	// 业务帧（/service/https://muse.ai/... 且 host 为 muse.ai）排前面。
	sort.SliceStable(out, func(i, j int) bool {
		return frameHost(out[i].URL) == "muse.ai" && frameHost(out[j].URL) != "muse.ai"
	})
	return out
}

// isMuseFrameURL 判断 frame 是否承载 muse.ai 站点本身。
func isMuseFrameURL(raw string) bool {
	host := frameHost(raw)
	return host == "muse.ai" || strings.HasSuffix(host, ".muse.ai")
}

// frameHost 取 frame 实际承载站点的 host：Shifter 的 /service/<encoded> 先解码，
// 其余情况直接用 frame URL。
func frameHost(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	// /service/https%3A%2F%2Fmuse.ai%2F → 解出内层地址
	if idx := strings.Index(u.Path, "/service/"); idx >= 0 {
		inner := strings.TrimPrefix(u.Path[idx:], "/service/")
		if dec, derr := url.QueryUnescape(inner); derr == nil {
			if iu, ierr := url.Parse(dec); ierr == nil && iu.Host != "" {
				return strings.ToLower(iu.Hostname())
			}
		}
	}
	return strings.ToLower(u.Hostname())
}

// museFrame 返回最合适的 muse frame；没有则 nil。
func museFrame(page *rod.Page) *frameRef {
	frames := museFrames(page)
	if len(frames) == 0 {
		return nil
	}
	return &frames[0]
}

// findFrameByURL 返回 unquote 后 URL 含 needle 的 frame（如 auth.meta.com 回调页）。
func findFrameByURL(page *rod.Page, needle string) *frameRef {
	tree, err := (&proto.PageGetFrameTree{}).Call(page)
	if err != nil || tree == nil || tree.FrameTree == nil {
		return nil
	}
	var found *frameRef
	var walk func(*proto.PageFrameTree)
	walk = func(t *proto.PageFrameTree) {
		if t == nil || t.Frame == nil || found != nil {
			return
		}
		u, _ := url.QueryUnescape(t.Frame.URL)
		if strings.Contains(u, needle) {
			found = &frameRef{ID: t.Frame.ID, URL: t.Frame.URL, page: page}
			return
		}
		for _, child := range t.ChildFrames {
			walk(child)
		}
	}
	walk(tree.FrameTree)
	return found
}

// allFrames 返回页面上所有 frame（含顶层、含跨域），用于兜底扫弹窗。
func allFrames(page *rod.Page) []frameRef {
	tree, err := (&proto.PageGetFrameTree{}).Call(page)
	if err != nil || tree == nil || tree.FrameTree == nil {
		return nil
	}
	var out []frameRef
	var walk func(*proto.PageFrameTree)
	walk = func(t *proto.PageFrameTree) {
		if t == nil || t.Frame == nil {
			return
		}
		out = append(out, frameRef{ID: t.Frame.ID, URL: t.Frame.URL, page: page})
		for _, child := range t.ChildFrames {
			walk(child)
		}
	}
	walk(tree.FrameTree)
	return out
}

// eval 在该 frame 的隔离世界里求值一段 JS 表达式（返回 gson 值）。
// 失败时重建隔离世界重试一次（frame 导航后 context 会失效）。
func (f *frameRef) eval(expression string) (gson.JSON, error) {
	if f == nil || f.page == nil {
		return gson.JSON{}, fmt.Errorf("frame 为空")
	}
	res, err := f.evalOnce(expression)
	if err != nil {
		f.world = 0
		res, err = f.evalOnce(expression)
	}
	return res, err
}

func (f *frameRef) evalOnce(expression string) (gson.JSON, error) {
	// RuntimeEvaluate 求的是「表达式」而不是函数声明：传 `() => ...` 只会得到
	// 一个函数对象（ReturnByValue 序列化成 {}）。这里统一包成 IIFE 调用。
	expression = asCall(expression)
	if f.world == 0 {
		world, err := (&proto.PageCreateIsolatedWorld{
			FrameID:             f.ID,
			WorldName:           "muse",
			GrantUniveralAccess: true,
		}).Call(f.page)
		if err != nil {
			return gson.JSON{}, fmt.Errorf("创建隔离世界失败: %w", err)
		}
		f.world = world.ExecutionContextID
	}
	res, err := (&proto.RuntimeEvaluate{
		Expression:    expression,
		ContextID:     f.world,
		ReturnByValue: true,
		AwaitPromise:  true,
	}).Call(f.page)
	if err != nil {
		return gson.JSON{}, err
	}
	if res.ExceptionDetails != nil {
		return gson.JSON{}, fmt.Errorf("JS 异常: %s", res.ExceptionDetails.Text)
	}
	if res.Result == nil {
		return gson.JSON{}, fmt.Errorf("JS 无结果")
	}
	return res.Result.Value, nil
}

// evalBool 求值一个返回布尔的表达式。
func (f *frameRef) evalBool(expression string) bool {
	v, err := f.eval(expression)
	if err != nil {
		return false
	}
	return v.Bool()
}

// evalMain 在目标 frame 的「主世界」里求值（而不是隔离世界）。
//
// 为什么需要它：Shifter 网页代理是在主世界里改写了 fetch（隔离世界看到的是浏览器原生
// fetch）。实测同一个 muse frame 里：主世界 fetch ipinfo 返回 Shifter 的香港出口，
// 隔离世界 fetch 返回本机出口。因此「目标站点看到的出口 IP」只能在主世界测——
// 用隔离世界去测，Shifter 模式下会把所有账号都测成本机同一个 IP，误判成 IP 复用。
func (f *frameRef) evalMain(expression string) (gson.JSON, error) {
	if f == nil || f.page == nil {
		return gson.JSON{}, fmt.Errorf("frame 为空")
	}
	expression = asCall(expression)
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		ctxID, err := f.mainWorldContext(5 * time.Second)
		if err != nil {
			lastErr = err
			continue
		}
		res, err := (&proto.RuntimeEvaluate{
			Expression:    expression,
			ContextID:     ctxID,
			ReturnByValue: true,
			AwaitPromise:  true,
		}).Call(f.page)
		if err != nil {
			lastErr = err
			continue // 上下文可能刚失效（frame 导航），重试一次
		}
		if res.ExceptionDetails != nil {
			return gson.JSON{}, fmt.Errorf("JS 异常: %s", res.ExceptionDetails.Text)
		}
		if res.Result == nil {
			return gson.JSON{}, fmt.Errorf("JS 无结果")
		}
		return res.Result.Value, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("未知错误")
	}
	return gson.JSON{}, lastErr
}

// contextWatcher 收集各 frame 的默认执行上下文（主世界）ID。
// 必须在导航之前开始订阅：Rod 的 EachEvent 是「先 enable 再订阅」，已经存在的上下文
// 补发时可能丢事件；提前订阅后，导航时新建的上下文都会按事件到达被记录下来。
type contextWatcher struct {
	mu   sync.RWMutex
	ctxs map[proto.PageFrameID]proto.RuntimeExecutionContextID
}

func (w *contextWatcher) set(fid proto.PageFrameID, id proto.RuntimeExecutionContextID) {
	w.mu.Lock()
	w.ctxs[fid] = id
	w.mu.Unlock()
}

func (w *contextWatcher) get(fid proto.PageFrameID) (proto.RuntimeExecutionContextID, bool) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	id, ok := w.ctxs[fid]
	return id, ok
}

var mainWorldWatch sync.Map // *rod.Page -> *contextWatcher

// watchMainWorlds 启动主世界上下文收集（导航前调用），并登记到全局表。
func watchMainWorlds(page *rod.Page) *contextWatcher {
	w := &contextWatcher{ctxs: map[proto.PageFrameID]proto.RuntimeExecutionContextID{}}
	wait := page.EachEvent(func(e *proto.RuntimeExecutionContextCreated) bool {
		if e.Context == nil || e.Context.AuxData == nil {
			return false
		}
		// rod 生成的 proto 里 AuxData 是 map[string]gson.JSON（CDP 原始字段名）
		fid, ok := e.Context.AuxData["frameId"]
		if !ok {
			return false
		}
		isd, ok := e.Context.AuxData["isDefault"]
		if !ok || !isd.Bool() {
			return false
		}
		w.set(proto.PageFrameID(fid.Str()), e.Context.ID)
		return false
	})
	go wait()
	mainWorldWatch.Store(page, w)
	return w
}

func lookupMainWorlds(page *rod.Page) *contextWatcher {
	if v, ok := mainWorldWatch.Load(page); ok {
		if w, ok2 := v.(*contextWatcher); ok2 {
			return w
		}
	}
	return nil
}

// unregisterMainWorlds 页面关闭后清理登记。
func unregisterMainWorlds(page *rod.Page) {
	mainWorldWatch.Delete(page)
}

// trackerPatterns 广告/统计域名：经住宅代理时这些并发请求会把代理网关打满，
// 主文档（如 auth.meta.com）的 SOCKS 连接就容易失败。只屏蔽广告统计，不碰 Meta 登录域名。
var trackerPatterns = []string{
	"*doubleclick.net*", "*googlesyndication.com*", "*googleadservices.com*",
	"*google-analytics.com*", "*googletagmanager.com*", "*clarity.ms*",
	"*hotjar.com*", "*fbthirdpartypixel.com*", "*facebook.com/tr*",
	"*bat.bing.com*", "*analytics.tiktok.com*", "*sc-static.net*",
}

// blockTrackers 在导航前屏蔽广告/统计请求，减少通过住宅代理的并发连接数。
func blockTrackers(page *rod.Page) {
	_ = (&proto.NetworkEnable{}).Call(page)
	_ = (&proto.NetworkSetBlockedURLs{Urls: trackerPatterns}).Call(page)
}

// mainWorldContext 等该 frame 的默认执行上下文出现（页面导航后事件到达有延迟）。
func (f *frameRef) mainWorldContext(timeout time.Duration) (proto.RuntimeExecutionContextID, error) {
	w := lookupMainWorlds(f.page)
	if w == nil {
		w = watchMainWorlds(f.page)
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if id, ok := w.get(f.ID); ok {
			return id, nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return 0, fmt.Errorf("frame %s 在 %v 内没有默认执行上下文", f.ID, timeout)
}

// bodyText 取顶层页的 body 文本（Shifter 自己的页面文案）。
func bodyText(page *rod.Page) string {
	res, err := page.Eval(`() => (document.body && document.body.innerText) || ''`)
	if err != nil {
		return ""
	}
	return res.Value.Str()
}

// frameBodyText 取某 frame 的 body 文本。
func frameBodyText(f *frameRef) string {
	v, err := f.eval(`() => (document.body && document.body.innerText) || ''`)
	if err != nil {
		return ""
	}
	return v.Str()
}

// jsArg 把 Go 值编成可安全内联进 JS 表达式的字面量。
func jsArg(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "null"
	}
	return string(b)
}

// asCall 兼容两种写法：`() => expr` 这类「函数字面量」（RuntimeEvaluate 只会
// 得到函数对象，不会执行）与 `((sel) => {...})(arg)` 这类已经调用过的表达式。
// 用 typeof 探测：是函数就调一次，否则原样返回。
func asCall(expression string) string {
	return `(() => { const __v = (` + expression + `); return typeof __v === "function" ? __v() : __v; })()`
}
