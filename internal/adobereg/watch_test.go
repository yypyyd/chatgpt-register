package adobereg

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/go-rod/rod/lib/proto"
)

func TestClassifyWatch(t *testing.T) {
	cases := []struct {
		method, url string
		want        watchKind
	}{
		{"POST", "https://auth.services.adobe.com/signin/v2/accounts", watchCreate},
		{"POST", "https://auth.services.adobe.com/signin/v2/accounts/", watchCreate},
		{"POST", "https://auth.services.adobe.com/signin/v3/accounts?x=1", watchCreate},
		// 查号接口和建号接口只差一段路径，认错了会把“查到没号”当成“建号成功”。
		{"POST", "https://auth.services.adobe.com/signin/v2/users/accounts", watchSignin},
		{"GET", "https://auth.services.adobe.com/signin/v2/accounts", watchSignin},
		{"POST", "https://auth.services.adobe.com/signin/v2/authenticationstate?purpose=signUp", watchSignin},
		{"POST", "https://arks-client.adobe.com/fc/gt2/public_key/436DD567-5435-4B14-89A6-2F1188E11334", watchArkoseSession},
		// 同一地址的 OPTIONS 是跨域预检（实测页面每次都会先发一个），不是会话。
		{"OPTIONS", "https://arks-client.adobe.com/fc/gt2/public_key/436DD567-5435-4B14-89A6-2F1188E11334", watchArkoseAsset},
		{"GET", "https://arks-client.adobe.com/v2/436DD567/api.js", watchArkoseAsset},
		{"GET", "https://client-api.arkoselabs.com/fc/assets/x.js", watchArkoseAsset},
		{"POST", "https://auth.services.adobe.com/signin/v1/audit", watchOther}, // 埋点上报，忽略
		{"POST", "https://evil.example.com/signin/v2/accounts", watchOther},
		{"GET", "https://account.adobe.com/", watchOther},
		{"POST", "://bad url", watchOther},
	}
	for _, c := range cases {
		if got, _ := classifyWatch(c.method, c.url); got != c.want {
			t.Errorf("classifyWatch(%s %s) = %d, want %d", c.method, c.url, got, c.want)
		}
	}
}

func watchReqEvent(id, method, url string) *proto.NetworkRequestWillBeSent {
	return &proto.NetworkRequestWillBeSent{
		RequestID: proto.NetworkRequestID(id),
		Request:   &proto.NetworkRequest{Method: method, URL: url},
	}
}

func watchRespEvent(id string, status int) *proto.NetworkResponseReceived {
	return &proto.NetworkResponseReceived{
		RequestID: proto.NetworkRequestID(id),
		Response:  &proto.NetworkResponse{Status: status},
	}
}

const (
	testCreateURL = "https://auth.services.adobe.com/signin/v2/accounts"
	testLookupURL = "https://auth.services.adobe.com/signin/v2/users/accounts"
	testArkoseURL = "https://arks-client.adobe.com/fc/gt2/public_key/436DD567"
)

func TestSignupWatchCreateLifecycle(t *testing.T) {
	w := newSignupWatch(nil)
	if w.observed() || w.created() || w.createInFlight() {
		t.Fatal("新建的监听器不应有任何状态")
	}

	// 查号返回 200 不代表建号成功。
	w.onRequest(watchReqEvent("1", "POST", testLookupURL))
	w.onResponse(watchRespEvent("1", 200))
	if w.created() || w.createCount() != 0 {
		t.Fatal("查号接口被误判成了建号接口")
	}
	if !w.observed() {
		t.Fatal("已经看到请求，observed 应为 true")
	}

	// 建号请求在途。
	w.onRequest(watchReqEvent("2", "POST", testCreateURL))
	if !w.createInFlight() {
		t.Fatal("建号请求已发出，应处于在途状态")
	}
	// 同一个 requestId 再次出现（重定向）不重复计数。
	w.onRequest(watchReqEvent("2", "POST", testCreateURL))

	// 服务端要求重新验证：不算建成。
	w.onResponse(watchRespEvent("2", 400))
	if w.createInFlight() || w.created() || w.createCount() != 1 {
		t.Fatalf("400 返回后状态不对: inflight=%t created=%t count=%d", w.createInFlight(), w.created(), w.createCount())
	}
	if status, code := w.lastCreate(); status != 400 || code != "" {
		t.Fatalf("lastCreate = %d %q", status, code)
	}
	if w.createdFor() != 0 {
		t.Fatal("没建成时 createdFor 应为 0")
	}

	// 第二次提交成功。
	w.onRequest(watchReqEvent("3", "POST", testCreateURL))
	w.onResponse(watchRespEvent("3", 200))
	if !w.created() || w.createCount() != 2 {
		t.Fatalf("200 返回后应判定为已建成: created=%t count=%d", w.created(), w.createCount())
	}
	time.Sleep(5 * time.Millisecond)
	if w.createdFor() <= 0 {
		t.Fatal("建成后 createdFor 应大于 0")
	}

	// 之后再有失败返回也不能把“已建成”翻回去。
	w.onRequest(watchReqEvent("4", "POST", testCreateURL))
	w.onResponse(watchRespEvent("4", 400))
	if !w.created() {
		t.Fatal("账号一旦建成，后续的失败返回不应改变这个事实")
	}
}

func TestSignupWatchCreateNetworkFailure(t *testing.T) {
	w := newSignupWatch(nil)
	w.onRequest(watchReqEvent("1", "POST", testCreateURL))
	w.onFailed(&proto.NetworkLoadingFailed{RequestID: "1", ErrorText: "net::ERR_TUNNEL_CONNECTION_FAILED"})
	if w.createInFlight() || w.created() || w.createCount() != 0 {
		t.Fatal("请求在收到响应前断开：不应在途、不应建成、也不算一次返回")
	}

	// 已经收到 200，之后加载被页面跳转打断：账号仍然是建成的，在途计数不能变成负数。
	w.onRequest(watchReqEvent("2", "POST", testCreateURL))
	w.onResponse(watchRespEvent("2", 200))
	w.onFailed(&proto.NetworkLoadingFailed{RequestID: "2", ErrorText: "net::ERR_ABORTED"})
	if !w.created() || w.createInFlight() {
		t.Fatal("收到成功响应后被跳转打断，仍应判定为已建成")
	}
}

func TestSignupWatchArkoseActivity(t *testing.T) {
	w := newSignupWatch(nil)
	if w.arkoseBusy(time.Hour) {
		t.Fatal("没有任何 Arkose 请求时不应是活动状态")
	}
	w.onRequest(watchReqEvent("a", "GET", "https://arks-client.adobe.com/v2/x/api.js"))
	if !w.arkoseBusy(0) {
		t.Fatal("Arkose 请求在途时应是活动状态")
	}
	w.onResponse(watchRespEvent("a", 200))
	w.onFinished(nil, &proto.NetworkLoadingFinished{RequestID: "a"})
	if w.arkoseBusy(0) {
		t.Fatal("请求结束且不留静默窗口时不应再是活动状态")
	}
	if !w.arkoseBusy(time.Minute) {
		t.Fatal("刚结束的 Arkose 活动应落在静默窗口内")
	}

	w.onRequest(watchReqEvent("s", "POST", testArkoseURL))
	w.onResponse(watchRespEvent("s", 200))
	if n, sup := w.arkoseSession(); n != 1 || sup {
		t.Fatalf("会话已建立但免题标记未读到: n=%d sup=%t", n, sup)
	}
	// 请求失败时在途计数要归零，不能卡在“活动中”。
	w.onRequest(watchReqEvent("f", "GET", "https://arks-client.adobe.com/v2/x/enforcement.html"))
	w.onFailed(&proto.NetworkLoadingFailed{RequestID: "f", ErrorText: "net::ERR_TIMED_OUT"})
	w.onFinished(nil, &proto.NetworkLoadingFinished{RequestID: "s"})
	// 上面 s 结束会去读响应体（这里没有页面，读取会失败并被吞掉），等它跑完。
	time.Sleep(20 * time.Millisecond)
	if w.arkoseBusy(0) {
		t.Fatal("所有 Arkose 请求都已结束/失败，不应仍处于活动状态")
	}
}

// 注册页一打开就会预加载 Arkose 脚本。这些“点提交之前”的活动不能算成“校验进行中”，
// 否则流程会一直等待、永远不去点提交按钮。
func TestSignupWatchArkoseBusySinceIgnoresPreload(t *testing.T) {
	w := newSignupWatch(nil)
	// 页面加载阶段：预加载 api.js，并且这个请求一直没结束（仍在途）。
	w.onRequest(watchReqEvent("preload", "GET", "https://arks-client.adobe.com/v2/x/api.js"))
	if !w.arkoseBusy(time.Minute) {
		t.Fatal("前置条件：按“任意活动”算此时应为活动状态")
	}

	time.Sleep(5 * time.Millisecond)
	clickedAt := time.Now()
	time.Sleep(5 * time.Millisecond)
	if w.arkoseBusySince(clickedAt, time.Minute) {
		t.Fatal("点击之前的 Arkose 预加载不应算作“点击后触发的校验”")
	}

	// 点击之后 Arkose 才真正开始校验。
	w.onRequest(watchReqEvent("session", "POST", testArkoseURL))
	if !w.arkoseBusySince(clickedAt, time.Minute) {
		t.Fatal("点击之后发起的 Arkose 会话应算作校验进行中")
	}
	// 尚未点击（零值时间）时由调用方自行跳过；这里确认零窗口也按在途判断。
	w.onResponse(watchRespEvent("session", 200))
	w.onFinished(nil, &proto.NetworkLoadingFinished{RequestID: "session"})
	w.onFinished(nil, &proto.NetworkLoadingFinished{RequestID: "preload"})
	time.Sleep(20 * time.Millisecond)
	if w.arkoseBusySince(clickedAt, 0) {
		t.Fatal("请求全部结束且不留静默窗口时不应再算进行中")
	}
	if !w.arkoseBusySince(clickedAt, time.Minute) {
		t.Fatal("刚结束的校验应落在静默窗口内")
	}
}

func TestSignupWatchNilSafe(t *testing.T) {
	var w *signupWatch
	if w.arkoseBusySince(time.Time{}, time.Hour) {
		t.Fatal("nil 监听器 arkoseBusySince 应为 false")
	}
	if w.created() || w.createInFlight() || w.observed() || w.arkoseBusy(time.Hour) || w.createCount() != 0 || w.createdFor() != 0 {
		t.Fatal("nil 监听器的查询都应返回零值")
	}
	if status, code := w.lastCreate(); status != 0 || code != "" {
		t.Fatal("nil 监听器 lastCreate 应为零值")
	}
	if n, sup := w.arkoseSession(); n != 0 || sup {
		t.Fatal("nil 监听器 arkoseSession 应为零值")
	}
	w.tracef("不应 panic %d", 1)
}

func TestArkoseTokenFlags(t *testing.T) {
	token := "11718e591a65eb093.4|r=us-east-1|meta=3|meta_width=558|pk=436DD567|at=40|sup=1|rid=92|ag=101|cdn_url=https%3A%2F%2Farks-client.adobe.com%2Fcdn%2Ffc|surl=https%3A%2F%2Farks-client.adobe.com"
	sup, flags := arkoseTokenFlags(token)
	if !sup {
		t.Fatal("带 sup=1 的 token 应判定为免题放行")
	}
	if want := "r=us-east-1 meta=3 at=40 sup=1 rid=92 ag=101"; flags != want {
		t.Fatalf("flags = %q, want %q", flags, want)
	}
	if sup, _ := arkoseTokenFlags("abc.1|r=us-east-1|at=40|rid=3|ag=101"); sup {
		t.Fatal("不带 sup=1 的 token 不应判定为免题")
	}
	// sup=10 之类不是 sup=1。
	if sup, _ := arkoseTokenFlags("abc.1|sup=10"); sup {
		t.Fatal("sup=10 不应被当成 sup=1")
	}
}

func TestSignupURLHelpers(t *testing.T) {
	const signup = "https://auth.services.adobe.com/en_US/deeplink.html?deeplink=ssofirst&callback=https%3A%2F%2Fims-na1.adobelogin.com%2Fims&client_id=SunbreakWebUI1#/signup"
	if isSignupDoneURL(signup) || isSignupErrorURL(signup) {
		t.Fatal("注册表单页既不是完成页也不是错误页")
	}
	if got, want := urlRoute(signup), "auth.services.adobe.com/en_US/deeplink.html#/signup"; got != want {
		t.Fatalf("urlRoute = %q, want %q", got, want)
	}
	if !isSignupDoneURL("https://account.adobe.com/#old_hash=&from_ims=true") {
		t.Fatal("跳到 account.adobe.com 应视为注册表单已完成")
	}
	// adobelogin.com 是跳转途中的域名，还没落地。
	if isSignupDoneURL("https://ims-na1.adobelogin.com/ims/adobeid/SunbreakWebUI1/AdobeID/token") {
		t.Fatal("IMS 跳转途中不应视为完成")
	}
	if isSignupDoneURL("") {
		t.Fatal("空 URL（跳转中）不应视为完成")
	}
	if got := urlRoute("not a url"); got != "not a url" {
		t.Fatalf("无法解析的地址应原样返回，got %q", got)
	}
}

func TestSignupErrorPageMessage(t *testing.T) {
	const u = "https://auth.services.adobe.com/en_US/deeplink.html?x=1#/error"

	// 监听没看到任何请求：不下结论。
	blind := signupErrorPage(u, newSignupWatch(nil)).Error()
	if blind != "注册落到错误页: auth.services.adobe.com/en_US/deeplink.html#/error" {
		t.Fatalf("监听无数据时的错误信息不对: %q", blind)
	}

	// 看到了请求但建号接口没有返回：人机校验没跑完。
	w := newSignupWatch(nil)
	w.onRequest(watchReqEvent("1", "POST", testLookupURL))
	if msg := signupErrorPage(u, w).Error(); !contains(msg, "未收到建号接口返回") {
		t.Fatalf("应指出没收到建号接口返回: %q", msg)
	}

	// 建号接口明确报错：把状态码带出来。
	w.onRequest(watchReqEvent("2", "POST", testCreateURL))
	w.onResponse(watchRespEvent("2", 403))
	if msg := signupErrorPage(u, w).Error(); !contains(msg, "建号接口返回 403") {
		t.Fatalf("应带上建号接口状态码: %q", msg)
	}

	// 建号接口一直回 captcha_required，而我们一枚 token 都没提交过：是这条出口加载不动
	// Arkose，页面没拿到校验结果就硬提交了（线上实测：会话请求一次都没发出，连续 7 次
	// captcha_required 后跳错误页）。这属于“换条代理重来”，不是这个邮箱注册失败。
	w.onRequest(watchReqEvent("3", "POST", testCreateURL))
	w.onResponse(watchRespEvent("3", 400))
	w.mu.Lock()
	w.lastErrorCode = "captcha_required"
	w.mu.Unlock()
	err := signupErrorPage(u, w)
	if !errors.Is(err, ErrProxyUnusable) {
		t.Fatalf("没提交过 token 却被要求验证，应归为代理不可用以便换代理重试: %v", err)
	}
	if !contains(err.Error(), "400 captcha_required") || !contains(err.Error(), "Arkose 会话 0 次") {
		t.Fatalf("应带上接口返回和 Arkose 会话次数便于排查: %q", err.Error())
	}

	// 提交过打码 token 之后仍然如此：那是打码/风控的问题，换代理重试解决不了，如实报失败。
	w.noteTokenInjected()
	err = signupErrorPage(u, w)
	if errors.Is(err, ErrProxyUnusable) {
		t.Fatalf("已经提交过打码 token 的情况不应归为代理不可用: %v", err)
	}
	if !contains(err.Error(), "图形验证未通过") || !contains(err.Error(), "400 captcha_required") {
		t.Fatalf("应点明图形验证未通过并带上接口返回: %q", err.Error())
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

func TestHasIMSSession(t *testing.T) {
	cookie := func(name, value string) map[string]any { return map[string]any{"name": name, "value": value} }
	cases := []struct {
		name string
		auth map[string]any
		want bool
	}{
		{"已登录", map[string]any{"cookies": []map[string]any{cookie("relay", "x"), cookie("ims_sid", "abc")}}, true},
		// 从库里读回来的会话是 []any，两种形态都要认。
		{"已登录(反序列化形态)", map[string]any{"cookies": []any{cookie("ims_sid", "abc")}}, true},
		{"只有游客 Cookie", map[string]any{"cookies": []map[string]any{cookie("relay", "x"), cookie("fg", "y")}}, false},
		{"ims_sid 为空", map[string]any{"cookies": []map[string]any{cookie("ims_sid", "  ")}}, false},
		{"没有 Cookie", map[string]any{}, false},
		{"空会话", nil, false},
	}
	for _, c := range cases {
		if got := hasIMSSession(c.auth); got != c.want {
			t.Errorf("%s: hasIMSSession = %t, want %t", c.name, got, c.want)
		}
	}
}

func TestPlatformForUA(t *testing.T) {
	cases := map[string]string{
		"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 Chrome/128.0.0.0 Safari/537.36":       "Win32",
		"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 Chrome/128.0.0.0 Safari/537.36": "MacIntel",
		"Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 Chrome/128.0.0.0 Safari/537.36":                 "Linux x86_64",
	}
	for ua, want := range cases {
		if got := platformForUA(ua); got != want {
			t.Errorf("platformForUA(%q) = %q, want %q", ua, got, want)
		}
	}
}

func TestIsProxyNetError(t *testing.T) {
	for _, s := range []string{
		"navigation failed: net::ERR_TIMED_OUT",
		"navigation failed: net::ERR_TUNNEL_CONNECTION_FAILED",
		"navigation failed: net::ERR_PROXY_CONNECTION_FAILED",
	} {
		if !isProxyNetError(errors.New(s)) {
			t.Errorf("%q 应判定为代理网络错误", s)
		}
	}
	for _, s := range []string{
		"navigation failed: net::ERR_ABORTED", // 跳转中被新导航取代，正常
		"context deadline exceeded",
		"some other failure",
	} {
		if isProxyNetError(errors.New(s)) {
			t.Errorf("%q 不应判定为代理网络错误", s)
		}
	}
	if isProxyNetError(nil) {
		t.Error("nil 不是错误")
	}
}

func TestNormalizeCtxError(t *testing.T) {
	if err := normalizeCtxError(context.Canceled); !errors.Is(err, context.Canceled) || !contains(err.Error(), "已取消") {
		t.Fatalf("取消应显示为“已取消”且保留原错误: %v", err)
	}
	wrapped := fmt.Errorf("打开页面: %w", context.DeadlineExceeded)
	if err := normalizeCtxError(wrapped); !errors.Is(err, context.DeadlineExceeded) || !contains(err.Error(), "超时") {
		t.Fatalf("超时应点明是超时且保留原错误: %v", err)
	}
	plain := errors.New("别的错误")
	if err := normalizeCtxError(plain); err != plain {
		t.Fatalf("其它错误应原样返回: %v", err)
	}
}

func TestFlowPanicError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	if err := flowPanicError(ctx, "Adobe 注册流程异常", "boom"); err == nil || !contains(err.Error(), "boom") {
		t.Fatalf("ctx 未结束时应保留 panic 内容: %v", err)
	}
	cancel()
	if err := flowPanicError(ctx, "Adobe 注册流程异常", "boom"); !errors.Is(err, context.Canceled) {
		t.Fatalf("ctx 已取消时 panic 应还原成取消错误: %v", err)
	}
}
