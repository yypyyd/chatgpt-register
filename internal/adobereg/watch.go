package adobereg

import (
	"encoding/base64"
	"encoding/json"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
)

// signupWatch 被动监听注册页的网络请求，用接口的真实返回判定“创建账号”这一步到底
// 发生了什么，页面元素只作兜底。
//
// 只看页面元素会误判：Adobe 的 Arkose 人机验证经常“免题放行”（后台校验直接通过，
// 不弹谜题），此时页面上只有一个 enforcement iframe。旧逻辑等不到谜题 iframe 就判
// “打码未通过”，而 Adobe 那边账号其实已经建好了——下次再注册只会得到“账号已存在”，
// 这个邮箱就废了。
//
// 监听是只读的（CDP Network 事件），不拦截也不改写任何请求。
type signupWatch struct {
	trace func(format string, a ...any)

	mu   sync.Mutex
	reqs map[proto.NetworkRequestID]*watchedReq
	seen int // 监听到的相关请求总数；为 0 说明监听没生效，不能据此下结论

	// 创建账号接口（POST /signin/vN/accounts）
	createPending   int       // 已发出、还没返回的建号请求
	createResponses int       // 已经返回的建号请求
	createdAt       time.Time // 非零：接口已返回成功，账号确实建好了
	lastStatus      int
	lastErrorCode   string
	injected        int // 我们往页面注入过几枚打码 token

	// Arkose
	arkoseInflight   int       // 还在途中的 Arkose 请求（脚本/会话/题目资源）
	arkoseLastStart  time.Time // 最近一次“发起”Arkose 请求的时间
	arkoseLastAt     time.Time // 最近一次 Arkose 网络活动（发起或收到响应）
	arkoseSessions   int       // 已建立的 Arkose 会话数（每次校验一个）
	arkoseKnown      bool      // 最近一次会话的免题标记是否已读到
	arkoseSuppressed bool      // 最近一次会话是否免题放行
}

type watchKind int

const (
	watchOther         watchKind = iota
	watchCreate                  // 创建账号
	watchSignin                  // 其它 /signin/ 接口，只用于跟踪输出
	watchArkoseSession           // Arkose 建会话：返回里带是否需要出题
	watchArkoseAsset             // 其它 Arkose 请求：只用来判断校验是否还在进行
)

type watchedReq struct {
	kind   watchKind
	label  string
	status int
}

var createAccountPath = regexp.MustCompile(`^/signin/v\d+/accounts/?$`)

func newSignupWatch(trace func(format string, a ...any)) *signupWatch {
	return &signupWatch{trace: trace, reqs: map[proto.NetworkRequestID]*watchedReq{}}
}

func (w *signupWatch) tracef(format string, a ...any) {
	if w != nil && w.trace != nil {
		w.trace(format, a...)
	}
}

// classifyWatch 判断一个请求是不是我们关心的。注意 /signin/v2/users/accounts 是
// “查号”接口，和建号接口 /signin/v2/accounts 只差一段路径，必须精确匹配。
func classifyWatch(method, rawURL string) (watchKind, string) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return watchOther, ""
	}
	host := strings.ToLower(u.Hostname())
	label := method + " " + host + u.Path
	switch {
	// 只有 POST 才是真正的建会话；同一地址的 OPTIONS 是浏览器的跨域预检，
	// 算进来的话一次校验会被数成两个会话。
	case method == "POST" && strings.Contains(u.Path, "/fc/gt2/public_key/"):
		return watchArkoseSession, method + " " + host + "/fc/gt2/public_key"
	case strings.Contains(host, "arks-client") || strings.Contains(host, "arkoselabs"):
		return watchArkoseAsset, label
	case !strings.HasSuffix(host, "adobe.com"):
		return watchOther, ""
	case method == "POST" && createAccountPath.MatchString(u.Path):
		return watchCreate, label
	// audit 是页面的埋点上报，一次注册几十上百条，对判断流程没有任何帮助。
	case strings.HasPrefix(u.Path, "/signin/v1/audit"):
		return watchOther, ""
	case strings.HasPrefix(u.Path, "/signin/"):
		return watchSignin, label
	}
	return watchOther, ""
}

// start 开始监听，返回停止函数。监听失败不影响注册流程（退回到只看页面元素）。
func (w *signupWatch) start(page *rod.Page) (stop func()) {
	wp, cancel := page.WithCancel()
	var wait func()
	if err := rod.Try(func() {
		wait = wp.EachEvent(
			func(e *proto.NetworkRequestWillBeSent) { w.onRequest(e) },
			func(e *proto.NetworkResponseReceived) { w.onResponse(e) },
			func(e *proto.NetworkLoadingFinished) { w.onFinished(wp, e) },
			func(e *proto.NetworkLoadingFailed) { w.onFailed(e) },
		)
	}); err != nil || wait == nil {
		cancel()
		w.tracef("net  监听启动失败: %v", err)
		return func() {}
	}
	go func() {
		defer func() { _ = recover() }()
		wait()
	}()
	return cancel
}

func (w *signupWatch) onRequest(e *proto.NetworkRequestWillBeSent) {
	if e == nil || e.Request == nil {
		return
	}
	kind, label := classifyWatch(e.Request.Method, e.Request.URL)
	if kind == watchOther {
		return
	}
	w.mu.Lock()
	// 同一个 requestId 重复出现是重定向，不重复计数。
	if _, dup := w.reqs[e.RequestID]; !dup {
		w.reqs[e.RequestID] = &watchedReq{kind: kind, label: label}
		w.seen++
		switch kind {
		case watchCreate:
			w.createPending++
		case watchArkoseSession, watchArkoseAsset:
			w.arkoseInflight++
			w.arkoseLastStart = time.Now()
			w.arkoseLastAt = w.arkoseLastStart
		}
	}
	w.mu.Unlock()
	if kind != watchArkoseAsset {
		w.tracef("net  → %s", label)
	}
}

func (w *signupWatch) onResponse(e *proto.NetworkResponseReceived) {
	if e == nil || e.Response == nil {
		return
	}
	w.mu.Lock()
	r := w.reqs[e.RequestID]
	if r == nil {
		w.mu.Unlock()
		return
	}
	r.status = e.Response.Status
	switch r.kind {
	case watchCreate:
		if w.createPending > 0 {
			w.createPending--
		}
		w.createResponses++
		w.lastStatus = r.status
		w.lastErrorCode = ""
		if r.status >= 200 && r.status < 300 && w.createdAt.IsZero() {
			w.createdAt = time.Now()
		}
	case watchArkoseSession:
		w.arkoseSessions++
		w.arkoseKnown, w.arkoseSuppressed = false, false
		w.arkoseLastAt = time.Now()
	case watchArkoseAsset:
		w.arkoseLastAt = time.Now()
	}
	kind, label, status := r.kind, r.label, r.status
	w.mu.Unlock()
	if kind != watchArkoseAsset {
		w.tracef("net  ← %d %s", status, label)
	}
}

func (w *signupWatch) onFinished(page *rod.Page, e *proto.NetworkLoadingFinished) {
	if e == nil {
		return
	}
	w.mu.Lock()
	r := w.reqs[e.RequestID]
	if r == nil {
		w.mu.Unlock()
		return
	}
	delete(w.reqs, e.RequestID)
	if (r.kind == watchArkoseSession || r.kind == watchArkoseAsset) && w.arkoseInflight > 0 {
		w.arkoseInflight--
	}
	kind, status := r.kind, r.status
	w.mu.Unlock()

	// 读响应体要再发一次 CDP 调用，放到事件循环之外，避免卡住后续事件。
	switch {
	case kind == watchCreate && status >= 400:
		go w.readCreateError(page, e.RequestID, status)
	case kind == watchArkoseSession:
		go w.readArkoseSession(page, e.RequestID)
	}
}

func (w *signupWatch) onFailed(e *proto.NetworkLoadingFailed) {
	if e == nil {
		return
	}
	w.mu.Lock()
	r := w.reqs[e.RequestID]
	if r == nil {
		w.mu.Unlock()
		return
	}
	delete(w.reqs, e.RequestID)
	switch r.kind {
	case watchCreate:
		// 还没拿到响应就断了（代理抖动/页面跳走）。status==0 表示确实没收到任何返回。
		if r.status == 0 && w.createPending > 0 {
			w.createPending--
		}
	case watchArkoseSession, watchArkoseAsset:
		if w.arkoseInflight > 0 {
			w.arkoseInflight--
		}
	}
	kind, label := r.kind, r.label
	w.mu.Unlock()
	if kind != watchArkoseAsset {
		w.tracef("net  ✗ %s (%s)", label, e.ErrorText)
	}
}

func responseBody(page *rod.Page, id proto.NetworkRequestID) string {
	res, err := proto.NetworkGetResponseBody{RequestID: id}.Call(page.Timeout(10 * time.Second))
	if err != nil || res == nil {
		return ""
	}
	if res.Base64Encoded {
		raw, derr := base64.StdEncoding.DecodeString(res.Body)
		if derr != nil {
			return ""
		}
		return string(raw)
	}
	return res.Body
}

func (w *signupWatch) readCreateError(page *rod.Page, id proto.NetworkRequestID, status int) {
	defer func() { _ = recover() }()
	var payload struct {
		ErrorCode string `json:"errorCode"`
		Message   string `json:"errorMessage"`
	}
	_ = json.Unmarshal([]byte(responseBody(page, id)), &payload)
	code := strings.TrimSpace(payload.ErrorCode)
	w.mu.Lock()
	if w.lastStatus == status && w.lastErrorCode == "" {
		w.lastErrorCode = code
	}
	w.mu.Unlock()
	w.tracef("net  建号接口报错 %d code=%q msg=%q", status, code, trimText(payload.Message, 160))
}

func (w *signupWatch) readArkoseSession(page *rod.Page, id proto.NetworkRequestID) {
	defer func() { _ = recover() }()
	var payload struct {
		Token string `json:"token"`
	}
	if json.Unmarshal([]byte(responseBody(page, id)), &payload) != nil || payload.Token == "" {
		return
	}
	suppressed, flags := arkoseTokenFlags(payload.Token)
	w.mu.Lock()
	w.arkoseKnown, w.arkoseSuppressed = true, suppressed
	w.mu.Unlock()
	w.tracef("net  Arkose 会话: 免题=%t %s", suppressed, flags)
}

// arkoseTokenFlags 解析 Arkose 会话 token 里的标记。token 形如
// "<会话id>|r=us-east-1|meta=3|...|sup=1|..."，带 sup=1 表示这次校验免题放行，
// 页面不会出谜题。返回的 flags 只含短标记（不含会话 id 和各种 URL），供跟踪输出。
func arkoseTokenFlags(token string) (suppressed bool, flags string) {
	var keep []string
	for i, part := range strings.Split(token, "|") {
		if i == 0 {
			continue
		}
		if part == "sup=1" {
			suppressed = true
		}
		if key, _, ok := strings.Cut(part, "="); ok {
			switch key {
			case "r", "meta", "at", "sup", "rid", "ag":
				keep = append(keep, part)
			}
		}
	}
	return suppressed, strings.Join(keep, " ")
}

// observed 监听是否真的看到过相关请求。没看到过时，“没有建号返回”不代表没发生。
func (w *signupWatch) observed() bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.seen > 0
}

// created 建号接口是否已返回成功。
func (w *signupWatch) created() bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return !w.createdAt.IsZero()
}

// createdFor 账号建成已经过去多久；还没建成返回 0。
func (w *signupWatch) createdFor() time.Duration {
	if w == nil {
		return 0
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.createdAt.IsZero() {
		return 0
	}
	return time.Since(w.createdAt)
}

// createInFlight 是否有建号请求已发出但还没返回。
func (w *signupWatch) createInFlight() bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.createPending > 0
}

// createCount 已返回的建号请求数，用来判断“在某个时刻之后有没有新的返回”。
func (w *signupWatch) createCount() int {
	if w == nil {
		return 0
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.createResponses
}

// lastCreate 最近一次建号返回的状态码与错误码（成功时 code 为空）。
func (w *signupWatch) lastCreate() (status int, code string) {
	if w == nil {
		return 0, ""
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.lastStatus, w.lastErrorCode
}

// noteTokenInjected 记一次“我们向页面注入了打码 token”。
func (w *signupWatch) noteTokenInjected() {
	if w == nil {
		return
	}
	w.mu.Lock()
	w.injected++
	w.mu.Unlock()
}

// injectedTokens 我们注入过的打码 token 数。为 0 时建号接口的 captcha_required 与打码
// 服务无关——是页面自己的人机校验没拿到结果。
func (w *signupWatch) injectedTokens() int {
	if w == nil {
		return 0
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.injected
}

// arkoseBusy Arkose 是否还在工作：有请求在途，或刚刚还有网络活动。
func (w *signupWatch) arkoseBusy(within time.Duration) bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.arkoseInflight > 0 || (!w.arkoseLastAt.IsZero() && time.Since(w.arkoseLastAt) < within)
}

// arkoseBusySince 自 since 之后 Arkose 是否被触发并仍在工作。
//
// 必须限定“since 之后发起过请求”：注册页一打开就会预加载 Arkose 脚本，那和我们点
// 提交没有关系。把它也算成“校验进行中”的话，流程会一直等、永远不去点提交按钮。
func (w *signupWatch) arkoseBusySince(since time.Time, within time.Duration) bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.arkoseLastStart.IsZero() || !w.arkoseLastStart.After(since) {
		return false
	}
	return w.arkoseInflight > 0 || time.Since(w.arkoseLastAt) < within
}

// arkoseSession 返回已建立的 Arkose 会话数，以及最近一次会话是否确认免题放行。
func (w *signupWatch) arkoseSession() (sessions int, suppressed bool) {
	if w == nil {
		return 0, false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.arkoseSessions, w.arkoseKnown && w.arkoseSuppressed
}
