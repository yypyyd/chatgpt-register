// Package captcha 封装第三方打码服务，目前支持 2Captcha 解 hCaptcha、Cloudflare Turnstile
// 与 Adobe 使用的 Arkose FunCaptcha。
package captcha

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	twoCaptchaIn  = "https://2captcha.com/in.php"
	twoCaptchaRes = "https://2captcha.com/res.php"

	// 打码一般 15~60 秒返回，超过 3 分钟按失败处理。
	solveTimeout = 3 * time.Minute

	// submitTries 提交任务这一步遇到网络错误时最多发几次。
	submitTries = 3
)

// 轮询节奏。声明成变量只是为了让测试能调小，运行时不会改动。
var (
	pollInterval  = 5 * time.Second
	firstPollWait = 12 * time.Second
	submitRetryIn = 2 * time.Second
)

// errTransport 标记“请求没发出去 / 没收到有效响应”这类网络层错误（超时、连接被重置、
// 网关 5xx），用来和打码服务明确返回的业务错误区分开：
//
//   - 业务错误（如 ERROR_CAPTCHA_UNSOLVABLE）说明这道题确实没解出来；
//   - 网络错误只说明这一次 HTTP 没通。取结果时遇到它，题目其实还在打码方那边解着，
//     钱也已经花了——接着轮询就行。以前一次轮询超时就整个放弃，连带整次注册作废。
var errTransport = errors.New("打码服务网络异常")

// TwoCaptcha 用 2Captcha 的 in.php/res.php 接口解验证码。
type TwoCaptcha struct {
	Key    string
	Client *http.Client
	Log    func(format string, a ...any)
	// Proxy 可选，格式 user:pass@host:port。Turnstile 站点校验会核对出口 IP 时，
	// 让打码工人走与注册相同的代理，token 才过得了 siteverify。
	Proxy     string
	ProxyType string
	UserAgent string
}

func (t *TwoCaptcha) logf(format string, a ...any) {
	if t.Log != nil {
		t.Log(format, a...)
	}
}

func (t *TwoCaptcha) client() *http.Client {
	if t.Client != nil {
		return t.Client
	}
	return &http.Client{Timeout: 30 * time.Second}
}

// SolveHCaptcha 提交 hCaptcha 任务并轮询取回 token。rqdata 为 enterprise 版的
// 附加数据（页面上没有则传空）。
func (t *TwoCaptcha) SolveHCaptcha(ctx context.Context, sitekey, pageURL, rqdata, userAgent string) (string, error) {
	if strings.TrimSpace(t.Key) == "" {
		return "", fmt.Errorf("未配置 2Captcha key")
	}
	if sitekey == "" || pageURL == "" {
		return "", fmt.Errorf("缺少 sitekey 或页面地址")
	}
	form := url.Values{
		"key":     {t.Key},
		"method":  {"hcaptcha"},
		"sitekey": {sitekey},
		"pageurl": {pageURL},
		"json":    {"1"},
	}
	if rqdata != "" {
		form.Set("data", rqdata)
	}
	if userAgent != "" {
		form.Set("userAgent", userAgent)
	}
	id, err := t.submit(ctx, form)
	if err != nil {
		return "", err
	}
	t.logf("2Captcha 已提交 hCaptcha 任务，等待结果")
	return t.poll(ctx, id)
}

// SolveFunCaptcha 提交 Arkose FunCaptcha 任务并轮询取回 token。
// publicKey/surl/sessionID 从 Arkose enforcement iframe 的 URL 中解析；
// 实测 Adobe 的 Arkose 令牌不绑定打码出口 IP，传注册代理反而会让工人连不上，
// 因此这里不向 2Captcha 传 proxy。
func (t *TwoCaptcha) SolveFunCaptcha(ctx context.Context, publicKey, pageURL, surl, blob, userAgent string) (string, error) {
	if strings.TrimSpace(t.Key) == "" {
		return "", fmt.Errorf("未配置 2Captcha key")
	}
	if publicKey == "" || pageURL == "" {
		return "", fmt.Errorf("缺少 Arkose publickey 或页面地址")
	}
	form := url.Values{
		"key":       {t.Key},
		"method":    {"funcaptcha"},
		"publickey": {publicKey},
		"pageurl":   {pageURL},
		"json":      {"1"},
	}
	if surl != "" {
		form.Set("surl", surl)
	}
	if blob != "" {
		// Arkose 会话 blob（Adobe 的 x-ims-captcha-encrypted）用 data[blob] 传入；
		// 缺它工人解的是无关会话的题，几乎必然 UNSOLVABLE 或 token 被站点拒。
		form.Set("data[blob]", blob)
	}
	if userAgent != "" {
		form.Set("userAgent", userAgent)
	}
	// Adobe 的 Arkose 必须给打码工人一条能连出去的代理：直接用浏览器那条
	// sticky 住宅代理时，2Captcha 工人往往连不上（UNSOLVABLE）。这里使用
	// 设置里的 captcha_2captcha_proxy（公网可访问的 HTTP 代理）。
	if proxy := strings.TrimSpace(t.Proxy); proxy != "" {
		addr, ptype := twoCaptchaProxyParts(proxy, t.ProxyType)
		form.Set("proxy", addr)
		form.Set("proxytype", ptype)
	}
	// Adobe 的 Arkose 挑战带有较强的风控随机性：同一组参数偶尔会被工人判为
	// UNSOLVABLE，隔几秒重新提交通常就能解出来。这里最多重试 3 次，
	// token 被页面拒绝的情况由调用方通过重新触发挑战处理。
	const attempts = 6
	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		id, err := t.submit(ctx, form)
		if err != nil {
			lastErr = err
			if isUnsovable(err) && attempt < attempts {
				t.logf("2Captcha Arkose 第 %d 次判定 UNSOLVABLE，重新提交", attempt)
				if !sleepCtx(ctx, 3*time.Second) {
					return "", ctx.Err()
				}
				continue
			}
			return "", err
		}
		t.logf("2Captcha 已提交 Arkose 任务（第 %d/%d 次），等待结果", attempt, attempts)
		token, err := t.poll(ctx, id)
		if err == nil {
			return token, nil
		}
		lastErr = err
		if !isUnsovable(err) || attempt == attempts {
			return "", err
		}
		t.logf("2Captcha Arkose 第 %d 次判定 UNSOLVABLE，重新提交", attempt)
		if !sleepCtx(ctx, 3*time.Second) {
			return "", ctx.Err()
		}
	}
	return "", lastErr
}

func isUnsovable(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNSOLVABLE")
}

// submit 提交打码任务，网络错误时重发。极少数情况下（请求已到达、只是响应丢了）会
// 多建一个任务，但这点代价远小于让整次注册因为一次网络抖动而作废。
func (t *TwoCaptcha) submit(ctx context.Context, form url.Values) (string, error) {
	var err error
	for try := 1; try <= submitTries; try++ {
		var id string
		if id, err = t.post(ctx, twoCaptchaIn, form); err == nil || !errors.Is(err, errTransport) {
			return id, err
		}
		if try < submitTries && !sleepCtx(ctx, submitRetryIn) {
			return "", ctx.Err()
		}
	}
	return "", err
}

// poll 轮询取回打码结果，直到拿到 token、打码方明确报错或超时。
func (t *TwoCaptcha) poll(ctx context.Context, id string) (string, error) {
	deadline := time.Now().Add(solveTimeout)
	if !sleepCtx(ctx, firstPollWait) {
		return "", ctx.Err()
	}
	warned := false
	for time.Now().Before(deadline) {
		token, err := t.post(ctx, twoCaptchaRes, url.Values{
			"key":    {t.Key},
			"action": {"get"},
			"id":     {id},
			"json":   {"1"},
		})
		if err == nil {
			return token, nil
		}
		switch {
		case ctx.Err() != nil:
			return "", ctx.Err()
		case errors.Is(err, errTransport):
			// 取结果时网络抖动：题目还在打码方那边解着，接着轮询，别把已付费的任务扔掉。
			if !warned {
				warned = true
				t.logf("2Captcha 取结果时网络异常，继续等待: %v", err)
			}
		case !strings.Contains(err.Error(), "CAPCHA_NOT_READY"):
			return "", err
		}
		if !sleepCtx(ctx, pollInterval) {
			return "", ctx.Err()
		}
	}
	return "", fmt.Errorf("2Captcha 打码超时")
}

// Report 把结果反馈给 2Captcha（好评退款/坏评），失败忽略。
func (t *TwoCaptcha) Report(ctx context.Context, id string, good bool) {
	action := "reportbad"
	if good {
		action = "reportgood"
	}
	_, _ = t.post(ctx, twoCaptchaRes, url.Values{
		"key":    {t.Key},
		"action": {action},
		"id":     {id},
		"json":   {"1"},
	})
}

// post 发一次表单请求，返回 request 字段；status != 1 时把 request 当错误码返回。
func (t *TwoCaptcha) post(ctx context.Context, endpoint string, form url.Values) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := t.client().Do(req)
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return "", cerr // 任务被取消/超时，不是网络抖动
		}
		return "", fmt.Errorf("%w: %v", errTransport, err)
	}
	defer resp.Body.Close()
	raw, rerr := io.ReadAll(resp.Body)
	body := strings.TrimSpace(string(raw))
	// 响应没读完、网关 5xx、空响应体：都是这一次 HTTP 没通，不是打码方的业务结论。
	if rerr != nil || resp.StatusCode >= 500 || body == "" {
		if cerr := ctx.Err(); cerr != nil {
			return "", cerr
		}
		return "", fmt.Errorf("%w: HTTP %d", errTransport, resp.StatusCode)
	}
	// 2Captcha 即便带 json=1 偶尔仍回纯文本（CAPCHA_NOT_READY / OK|xxx / ERROR_xxx），
	// JSON 与纯文本两种格式都兼容，避免直接 JSON 解析报错中断打码。
	if strings.HasPrefix(body, "{") {
		var out struct {
			Status  int    `json:"status"`
			Request string `json:"request"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			return "", fmt.Errorf("解析 2Captcha 响应失败: %w", err)
		}
		if out.Status != 1 {
			return "", fmt.Errorf("2Captcha 返回错误: %s", out.Request)
		}
		return out.Request, nil
	}
	if strings.HasPrefix(body, "OK|") {
		return strings.TrimPrefix(body, "OK|"), nil
	}
	return "", fmt.Errorf("2Captcha 返回错误: %s", body)
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// twoCaptchaProxyParts 把代理串拆成 2Captcha 需要的 "login:pass@host:port" 地址，
// 并按 URL scheme 推断 proxytype（HTTP/HTTPS/SOCKS4/SOCKS5）；override 非空时优先用它。
// 2Captcha 的 proxy 字段不能带 scheme 前缀，否则返回 ERROR_PROXY_FORMAT。
func twoCaptchaProxyParts(proxy, override string) (addr, ptype string) {
	proxy = strings.TrimSpace(proxy)
	scheme := "http"
	addr = proxy
	if i := strings.Index(proxy, "://"); i >= 0 {
		scheme = strings.ToLower(proxy[:i])
		addr = proxy[i+3:]
	}
	addr = strings.TrimRight(addr, "/")
	if ptype = strings.ToUpper(strings.TrimSpace(override)); ptype == "" {
		switch scheme {
		case "socks5", "socks5h":
			ptype = "SOCKS5"
		case "socks4", "socks4a":
			ptype = "SOCKS4"
		case "https":
			ptype = "HTTPS"
		default:
			ptype = "HTTP"
		}
	}
	return addr, ptype
}
