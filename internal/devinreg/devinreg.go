// Package devinreg 用 HTTP 协议完成 app.devin.ai 的邮箱验证码注册。
// Devin 的 auth1 邮箱注册没有密码：首次邮箱验证码登录即创建账号。
//
//	GET  /                                  预热、拿 Cookie
//	POST /api/auth1/connections             {product:"devin",email} 检查注册方式/同意版本
//	POST /api/auth1/email/start             {email,mode:"signup"} 发送 6 位验证码
//	POST /api/auth1/email/complete          {email_verification_token,code,mode:"signup",signup_consent_version}
//	GET  /api/users/ui-language             Bearer token 会话探针
package devinreg

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strings"
	"time"

	http "github.com/bogdanfinn/fhttp"
	tls_client "github.com/bogdanfinn/tls-client"
	"github.com/bogdanfinn/tls-client/profiles"

	"chatgpt-register/internal/proxyutil"
)

const (
	origin              = "https://app.devin.ai"
	apiOrigin           = "https://api.devin.ai"
	protocolChromeMajor = "146"
	// protocolTimeout 是单次 HTTP 请求的上限。代理节点经常出现「TCP 已连、
	// 上游不回」的假活状态，过长只会把整个任务卡死在第一步，所以收紧到 25s
	// 并靠 doRetry 重试换连接。
	protocolTimeout = 25 * time.Second
	// requestAttempts 是单个协议步骤的总尝试次数（含首次）。
	requestAttempts = 3
	// retryBackoff 是重试前的等待基数，按次数线性递增。
	retryBackoff = 800 * time.Millisecond

	// sessionTokenPrefix 是 CLIProxyAPI / Devin CLI 约定的 token 前缀，
	// /v3/self 这类上游接口只认带前缀的鉴权头。
	sessionTokenPrefix = "devin-session-token$"

	pathConnections  = "/api/auth1/connections"
	pathEmailStart   = "/api/auth1/email/start"
	pathEmailDone    = "/api/auth1/email/complete"
	pathWhoami       = "/api/users/ui-language"
	pathPostAuth     = "/api/users/post-auth"
	pathCLIAuthorize = "/api/auth/cli/authorize"
	pathCLIToken     = "/auth/cli/token"
	pathSelf         = "/v3/self"
)

// Input 是一次 Devin 协议注册的输入。WaitCode 由 producer 注入：有邮箱凭据时
// 自动读邮件，否则等页面手工提交。since 表示只接受该时间之后收到的验证码。
type Input struct {
	Email string
	Proxy string

	WaitCode func(ctx context.Context, since time.Time) (string, error)
	Log      func(format string, a ...any)
}

type Result struct {
	AuthJSON map[string]any `json:"auth_json"`
}

func (in Input) logf(format string, a ...any) {
	if in.Log != nil {
		in.Log(format, a...)
	}
}

func (in Input) waitCode(ctx context.Context, since time.Time) (string, error) {
	if in.WaitCode == nil {
		return "", fmt.Errorf("缺少验证码回调")
	}
	return in.WaitCode(ctx, since)
}

// Register 完成 Devin 邮箱验证码注册并返回可导出的登录凭据（auth1 Bearer token）。
func Register(ctx context.Context, in Input) (*Result, error) {
	if strings.TrimSpace(in.Email) == "" {
		return nil, fmt.Errorf("缺少邮箱")
	}

	c, err := newClient(in)
	if err != nil {
		return nil, err
	}

	in.logf("Devin 协议注册启动")

	if err := c.warmup(ctx); err != nil {
		in.logf("Devin 首页预热失败（继续）: %v", err)
	}

	consent, err := c.checkEmail(ctx, in.Email)
	if err != nil {
		return nil, err
	}
	if consent == "" {
		in.logf("Devin 未返回 signup_consent 版本，注册时不带同意字段")
	}

	verToken, err := c.emailStart(ctx, in.Email)
	if err != nil {
		return nil, err
	}
	in.logf("Devin 验证码已发送，等待邮箱收码")

	code, err := in.waitCode(ctx, time.Now().Add(-30*time.Second))
	if err != nil {
		return nil, err
	}
	in.logf("已获取 Devin 邮箱验证码")

	token, userID, err := c.emailComplete(ctx, verToken, code, consent)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(token) == "" {
		return nil, fmt.Errorf("Devin 注册未返回登录 token")
	}

	// 探针确认 token 真的能用，避免把无效凭据当成功入库。
	if err := c.whoami(ctx, token); err != nil {
		return nil, fmt.Errorf("Devin 会话探针失败: %w", err)
	}

	// 再换一份 CLI 会话 token：注册拿到的 auth1 token 只能开网页，
	// CLIProxyAPI / sub2api 这些客户端要的是 PKCE 授权换来的 JWT。
	// 这步失败不影响注册成功，只是导出的 CPA 凭据不可用，所以记日志继续。
	var cliSess *CLISession
	if s, cerr := c.cliSession(ctx, token); cerr != nil {
		in.logf("Devin CLI 会话获取失败（CPA 导出将不可用）: %v", cerr)
	} else {
		cliSess = s
		in.logf("Devin CLI 会话已获取（组织 %s）", s.OrgID)
	}

	cookies := c.exportCookies()
	auth := map[string]any{
		"platform":       "devin",
		"email":          in.Email,
		"token":          token,
		"user_id":        userID,
		"cookies":        cookies,
		"signup_consent": consent,
		"captured_at":    time.Now().UTC().Format(time.RFC3339),
	}
	if in.Proxy != "" {
		auth["proxy"] = in.Proxy
	}
	if cliSess != nil {
		// session_token 直接写成带前缀形态：CLIProxyAPI 的 auth 文件就是这个值，
		// 下游原样读取即可使用；cli_token 保留原始 JWT 方便其他工具取用。
		auth["session_token"] = cliSess.Prefixed
		auth["cli_token"] = cliSess.Token
		auth["org_id"] = cliSess.OrgID
		if cliSess.OrgName != "" {
			auth["org_name"] = cliSess.OrgName
		}
		if cliSess.UserName != "" {
			auth["user_name"] = cliSess.UserName
		}
		if cliSess.WebappHost != "" {
			auth["webapp_host"] = cliSess.WebappHost
		}
	}
	return &Result{AuthJSON: auth}, nil
}

// CheckToken 用 Bearer token 探一次会话，供注册自检与批量测活复用。
func CheckToken(ctx context.Context, token, proxy string) error {
	in := Input{Proxy: proxy}
	c, err := newClient(in)
	if err != nil {
		return err
	}
	return c.whoami(ctx, strings.TrimSpace(token))
}

// ProbeProxy 预检一个代理节点能否真正打到 app.devin.ai。
//
// 粘性 socks5 池里常见的坏节点是「TCP 握手成功、上游不回包」：不预检就会在
// 发验证码之后卡在 complete 上，白白耗掉一个邮箱和一条验证码。这里用一个
// 不产生任何副作用的小请求探通，超时即判坏节点。
func ProbeProxy(ctx context.Context, proxy string, timeout time.Duration) error {
	if strings.TrimSpace(proxy) == "" {
		return nil
	}
	if timeout <= 0 {
		timeout = 12 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	c, err := newClient(Input{Proxy: proxy})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin+"/api/auth1/email/start", nil)
	if err != nil {
		return err
	}
	// 用 GET 打 POST 接口：服务端回 405/404 说明链路完全打通，且不会发信。
	resp, _, err := c.do(ctx, req)
	if err != nil {
		return fmt.Errorf("代理不可用: %w", err)
	}
	if resp.StatusCode >= 500 {
		return fmt.Errorf("代理链路返回 HTTP %d", resp.StatusCode)
	}
	return nil
}

type protocolClient struct {
	cli tls_client.HttpClient
	in  Input
	ua  string
}

func newClient(in Input) (*protocolClient, error) {
	prof := profiles.Chrome_146
	opts := []tls_client.HttpClientOption{
		tls_client.WithTimeoutSeconds(int(protocolTimeout / time.Second)),
		tls_client.WithClientProfile(prof),
		tls_client.WithCookieJar(tls_client.NewCookieJar()),
		tls_client.WithNotFollowRedirects(),
	}
	if p := strings.TrimSpace(in.Proxy); p != "" {
		opts = append(opts, tls_client.WithProxyUrl(proxyutil.Normalize(p)))
	}
	cli, err := tls_client.NewHttpClient(tls_client.NewNoopLogger(), opts...)
	if err != nil {
		return nil, fmt.Errorf("创建 Devin TLS 客户端失败: %w", err)
	}
	return &protocolClient{
		cli: cli,
		in:  in,
		ua:  "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/" + protocolChromeMajor + ".0.0.0 Safari/537.36",
	}, nil
}

func (c *protocolClient) baseHeaders(req *http.Request) {
	h := req.Header
	setIfEmpty := func(key, value string) {
		if h.Get(key) == "" {
			h.Set(key, value)
		}
	}
	setIfEmpty("user-agent", c.ua)
	setIfEmpty("accept-language", "en-US,en;q=0.9")
	setIfEmpty("sec-ch-ua", `"Chromium";v="146", "Not-A.Brand";v="24", "Google Chrome";v="146"`)
	setIfEmpty("sec-ch-ua-mobile", "?0")
	setIfEmpty("sec-ch-ua-platform", `"Windows"`)
	setIfEmpty("origin", origin)
	setIfEmpty("referer", origin+"/")
	setIfEmpty("sec-fetch-site", "same-origin")
	setIfEmpty("sec-fetch-mode", "cors")
	setIfEmpty("sec-fetch-dest", "empty")
}

func (c *protocolClient) do(ctx context.Context, req *http.Request) (*http.Response, []byte, error) {
	req = req.WithContext(ctx)
	c.baseHeaders(req)
	resp, err := c.cli.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, nil, err
	}
	return resp, body, nil
}

// retryableTransportErr 判断错误是否值得重试：只认传输层问题（连接被重置、
// 半开连接等不到响应头、读超时、EOF）。业务层的 4xx 不重试，避免把验证码
// 这类一次性凭据白白消耗掉。
func retryableTransportErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		// 任务被取消或代理租约到期时不该重试；但「单请求超时」也是
		// DeadlineExceeded，交给下面的超时判断处理。
		if errors.Is(err, context.Canceled) {
			return false
		}
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, kw := range []string{
		"timeout", "deadline exceeded", "eof", "connection reset",
		"wsarecv", "wsasend", "broken pipe", "no such host",
		"tls handshake", "refused", "refuse", "connectex", "proxyconnect",
		"server closed", "unexpected eof", "http2: ", "no route to host",
		"network is unreachable", "connection aborted",
	} {
		if strings.Contains(msg, kw) {
			return true
		}
	}
	return false
}

// doRetry 按 build 重新构造请求并重试，用于绕过代理节点「TCP 已连、上游不回」
// 的假活状态。build 每次都要返回全新的请求（body 不可复用）。
func (c *protocolClient) doRetry(ctx context.Context, label string, build func() (*http.Request, error)) (*http.Response, []byte, error) {
	var lastErr error
	for attempt := 1; attempt <= requestAttempts; attempt++ {
		req, err := build()
		if err != nil {
			return nil, nil, err
		}
		resp, body, err := c.do(ctx, req)
		if err == nil {
			return resp, body, nil
		}
		lastErr = err
		if !retryableTransportErr(err) || attempt == requestAttempts {
			break
		}
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		c.in.logf("Devin %s 网络异常（第 %d/%d 次）: %v，重试", label, attempt, requestAttempts, err)
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-time.After(time.Duration(attempt) * retryBackoff):
		}
	}
	return nil, nil, fmt.Errorf("%s 网络失败（已重试）: %w", label, lastErr)
}

func (c *protocolClient) warmup(ctx context.Context) error {
	resp, body, err := c.doRetry(ctx, "首页预热", func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin+"/", nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("accept", "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,*/*;q=0.8")
		req.Header.Set("upgrade-insecure-requests", "1")
		req.Header.Set("sec-fetch-site", "none")
		req.Header.Set("sec-fetch-mode", "navigate")
		req.Header.Set("sec-fetch-dest", "document")
		req.Header.Set("sec-fetch-user", "?1")
		return req, nil
	})
	if err != nil {
		return err
	}
	if resp.StatusCode >= 400 {
		return fmt.Errorf("HTTP %d %s", resp.StatusCode, snippet(body))
	}
	return nil
}

// apiError 尝试从 FastAPI 风格的 {"detail": "..."} 提取错误文本。
func apiError(body []byte, fallback string) error {
	var payload struct {
		Detail json.RawMessage `json:"detail"`
	}
	if err := json.Unmarshal(body, &payload); err == nil && len(payload.Detail) > 0 {
		var s string
		if json.Unmarshal(payload.Detail, &s) == nil && strings.TrimSpace(s) != "" {
			return fmt.Errorf("%s: %s", fallback, s)
		}
		var m map[string]any
		if json.Unmarshal(payload.Detail, &m) == nil {
			if code, ok := m["code"].(string); ok && code != "" {
				return fmt.Errorf("%s: %s", fallback, code)
			}
		}
		return fmt.Errorf("%s: %s", fallback, snippet(payload.Detail))
	}
	return fmt.Errorf("%s: %s", fallback, snippet(body))
}

// postTo 与 postJSON 相同，但可以指定 host（CLI token 在 api.devin.ai）。
func (c *protocolClient) postTo(ctx context.Context, host, path string, payload any, bearer string) (*http.Response, []byte, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, nil, err
	}
	return c.doRetry(ctx, path, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, host+path, bytes.NewReader(raw))
		if err != nil {
			return nil, err
		}
		req.Header.Set("accept", "application/json")
		req.Header.Set("content-type", "application/json")
		if bearer != "" {
			req.Header.Set("authorization", "Bearer "+bearer)
		}
		return req, nil
	})
}

func (c *protocolClient) get(ctx context.Context, host, path, bearer string) (*http.Response, []byte, error) {
	return c.doRetry(ctx, path, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, host+path, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("accept", "application/json")
		if bearer != "" {
			req.Header.Set("authorization", "Bearer "+bearer)
		}
		return req, nil
	})
}

func (c *protocolClient) postJSON(ctx context.Context, path string, payload any, bearer string) (*http.Response, []byte, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, nil, err
	}
	return c.doRetry(ctx, path, func() (*http.Request, error) {
		// 每次重试都重新建 body，读过的 Reader 不能复用。
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, origin+path, bytes.NewReader(raw))
		if err != nil {
			return nil, err
		}
		req.Header.Set("accept", "application/json")
		req.Header.Set("content-type", "application/json")
		if bearer != "" {
			req.Header.Set("authorization", "Bearer "+bearer)
		}
		return req, nil
	})
}

type connectionsResp struct {
	Connections []struct {
		ID      string `json:"id"`
		Type    string `json:"type"`
		Enabled bool   `json:"enabled"`
	} `json:"connections"`
	SSOConnections []json.RawMessage `json:"sso_connections"`
	AuthMethod     *struct {
		Method              string `json:"method"`
		HasPassword         bool   `json:"has_password"`
		EnterpriseSSODomain bool   `json:"enterprise_sso_domain"`
	} `json:"auth_method"`
	BlockedEnterpriseSignup bool `json:"blocked_enterprise_signup"`
	EnterpriseRedirects     []struct {
		Name       string `json:"name"`
		WebappHost string `json:"webapp_host"`
	} `json:"enterprise_redirects"`
	ExafunctionUser *struct {
		UserExists bool `json:"user_exists"`
	} `json:"exafunction_user"`
	SignupConsent *struct {
		Region      string `json:"region"`
		CopyVersion string `json:"copy_version"`
	} `json:"signup_consent"`
}

// checkEmail 调 /api/auth1/connections 带 email 做注册前检查，返回 signup_consent 版本号。
func (c *protocolClient) checkEmail(ctx context.Context, email string) (string, error) {
	resp, body, err := c.postJSON(ctx, pathConnections, map[string]any{
		"product": "devin",
		"email":   email,
	}, "")
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", apiError(body, fmt.Sprintf("Devin 检查注册方式失败（HTTP %d）", resp.StatusCode))
	}
	var data connectionsResp
	if err := json.Unmarshal(body, &data); err != nil {
		return "", fmt.Errorf("解析 Devin connections 响应失败: %w", err)
	}

	emailEnabled := false
	for _, cn := range data.Connections {
		if cn.Type == "email" {
			emailEnabled = cn.Enabled
		}
	}
	if !emailEnabled {
		return "", fmt.Errorf("Devin 当前未开放邮箱注册")
	}
	if len(data.SSOConnections) > 0 {
		return "", fmt.Errorf("该邮箱命中企业 SSO，无法用邮箱验证码注册")
	}
	if data.BlockedEnterpriseSignup {
		return "", fmt.Errorf("该邮箱域名被 Devin 企业注册策略拦截")
	}
	if len(data.EnterpriseRedirects) > 0 {
		return "", fmt.Errorf("该邮箱需要走企业注册入口，无法直接注册")
	}
	if data.AuthMethod != nil {
		switch data.AuthMethod.Method {
		case "not_found", "":
			// 新邮箱，继续
		default:
			if data.AuthMethod.HasPassword || data.AuthMethod.Method == "password" {
				return "", fmt.Errorf("该邮箱已注册 Devin 账号（%s），不能重复注册", data.AuthMethod.Method)
			}
			return "", fmt.Errorf("该邮箱已存在 Devin 账号（%s）", data.AuthMethod.Method)
		}
	}
	if data.ExafunctionUser != nil && data.ExafunctionUser.UserExists {
		return "", fmt.Errorf("该邮箱已有关联的 Windsurf/Devin 账号，不能重复注册")
	}
	if data.SignupConsent != nil {
		return data.SignupConsent.CopyVersion, nil
	}
	return "", nil
}

// emailStart 发送邮箱验证码，返回 email_verification_token（JWT）。
func (c *protocolClient) emailStart(ctx context.Context, email string) (string, error) {
	resp, body, err := c.postJSON(ctx, pathEmailStart, map[string]any{
		"email": email,
		"mode":  "signup",
	}, "")
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", apiError(body, fmt.Sprintf("Devin 发送验证码失败（HTTP %d）", resp.StatusCode))
	}
	var data struct {
		OK                     bool   `json:"ok"`
		EmailVerificationToken string `json:"email_verification_token"`
	}
	if err := json.Unmarshal(body, &data); err != nil {
		return "", fmt.Errorf("解析 Devin email/start 响应失败: %w", err)
	}
	if strings.TrimSpace(data.EmailVerificationToken) == "" {
		return "", fmt.Errorf("Devin 未返回 email_verification_token: %s", snippet(body))
	}
	return data.EmailVerificationToken, nil
}

// emailComplete 提交验证码完成注册，返回 auth1 token 与 user_id。
func (c *protocolClient) emailComplete(ctx context.Context, verToken, code, consent string) (string, string, error) {
	payload := map[string]any{
		"email_verification_token": verToken,
		"code":                     code,
		"mode":                     "signup",
	}
	if consent != "" {
		payload["signup_consent_version"] = consent
	}
	resp, body, err := c.postJSON(ctx, pathEmailDone, payload, "")
	if err != nil {
		return "", "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", "", apiError(body, fmt.Sprintf("Devin 验证码注册失败（HTTP %d）", resp.StatusCode))
	}
	var data struct {
		Status              string          `json:"status"`
		Token               string          `json:"token"`
		UserID              json.RawMessage `json:"user_id"`
		EnterpriseRedirects json.RawMessage `json:"enterprise_redirects"`
	}
	if err := json.Unmarshal(body, &data); err != nil {
		return "", "", fmt.Errorf("解析 Devin email/complete 响应失败: %w", err)
	}
	if data.Status == "enterprise_redirect" {
		return "", "", fmt.Errorf("Devin 注册完成但要求企业重定向，邮箱协议无法继续")
	}
	userID := strings.Trim(string(data.UserID), `"`)
	return strings.TrimSpace(data.Token), userID, nil
}

// CLISession 是交换得到的命令行会话凭据。
//
// CLIProxyAPI 和 sub2api 的 Devin 适配都不接受注册时拿到的 auth1 token，
// 它们要的是 PKCE 授权换来的 JWT，并在使用时加 devin-session-token$ 前缀。
type CLISession struct {
	Token      string `json:"token"`     // 原始 JWT
	Prefixed   string `json:"prefixed"`  // devin-session-token$ + JWT
	OrgID      string `json:"org_id"`    //
	OrgName    string `json:"org_name"`  //
	UserName   string `json:"user_name"` //
	WebappHost string `json:"webapp_host"`
}

// FormatSessionToken 给 JWT 补上 devin-session-token$ 前缀，已带前缀则原样返回。
func FormatSessionToken(raw string) string {
	t := strings.TrimSpace(raw)
	if t == "" || strings.HasPrefix(t, sessionTokenPrefix) {
		return t
	}
	return sessionTokenPrefix + t
}

// CLISession 用 auth1 token 换 CLI 会话：post-auth 建组织 → PKCE 授权码 →
// 换 JWT → /v3/self 校验。
//
// 新注册账号在第一次「网页登录」前没有任何 organization，而所有 /api/* 都
// 会先校验组织上下文。组织由 POST /api/users/post-auth 懒创建，之后必须带
// x-cog-org-id 头才能通过校验——这是纯协议链路能走通的关键。
// FetchCLISession 是包级入口：用已有的 auth1 token 补一份 CLI 会话凭据，
// 供「老账号补会话」这类不需要重新注册的场景复用。
func FetchCLISession(ctx context.Context, authToken, proxy string, log func(string, ...any)) (*CLISession, error) {
	c, err := newClient(Input{Proxy: proxy, Log: log})
	if err != nil {
		return nil, err
	}
	return c.cliSession(ctx, strings.TrimSpace(authToken))
}

func (c *protocolClient) cliSession(ctx context.Context, authToken string) (*CLISession, error) {
	if strings.TrimSpace(authToken) == "" {
		return nil, fmt.Errorf("缺少 auth1 token")
	}

	// 1) 建/取组织
	orgID, orgName, err := c.postAuth(ctx, authToken)
	if err != nil {
		return nil, err
	}
	c.in.logf("Devin 组织就绪: %s（%s）", orgName, orgID)

	// 2) PKCE 授权码
	verifier, challenge, err := newPKCE()
	if err != nil {
		return nil, err
	}
	code, err := c.cliAuthorize(ctx, authToken, orgID, challenge)
	if err != nil {
		return nil, err
	}

	// 3) 换 session token
	sess, err := c.cliToken(ctx, code, verifier)
	if err != nil {
		return nil, err
	}
	sess.OrgID, sess.OrgName = orgID, orgName

	// 4) /v3/self 校验，顺便补齐 user_name / org_id
	userName, selfOrg, err := c.self(ctx, sess.Prefixed)
	if err != nil {
		// 校验失败不算致命：token 已到手，先记下来供人工复核。
		c.in.logf("Devin CLI token 自检失败（仍保留凭据）: %v", err)
	} else {
		sess.UserName = userName
		if selfOrg != "" {
			sess.OrgID = selfOrg
		}
	}
	return sess, nil
}

func (c *protocolClient) postAuth(ctx context.Context, authToken string) (string, string, error) {
	resp, body, err := c.postJSON(ctx, pathPostAuth, map[string]any{}, authToken)
	if err != nil {
		return "", "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", "", apiError(body, fmt.Sprintf("Devin 建组织失败（HTTP %d）", resp.StatusCode))
	}
	var data struct {
		OrgID   string `json:"org_id"`
		OrgName string `json:"org_name"`
	}
	if err := json.Unmarshal(body, &data); err != nil {
		return "", "", fmt.Errorf("解析 Devin post-auth 响应失败: %w", err)
	}
	if strings.TrimSpace(data.OrgID) == "" {
		return "", "", fmt.Errorf("Devin 未返回 org_id: %s", snippet(body))
	}
	return data.OrgID, data.OrgName, nil
}

func (c *protocolClient) cliAuthorize(ctx context.Context, authToken, orgID, challenge string) (string, error) {
	raw, err := json.Marshal(map[string]any{
		"code_challenge":        challenge,
		"code_challenge_method": "S256",
	})
	if err != nil {
		return "", err
	}
	resp, body, err := c.doRetry(ctx, "CLI 授权", func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, origin+pathCLIAuthorize, bytes.NewReader(raw))
		if err != nil {
			return nil, err
		}
		req.Header.Set("accept", "application/json")
		req.Header.Set("content-type", "application/json")
		req.Header.Set("authorization", "Bearer "+authToken)
		// 组织上下文全靠这个头，缺了会一直报 No organizations found。
		req.Header.Set("x-cog-org-id", orgID)
		req.Header.Set("x-cog-client", "web")
		return req, nil
	})
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", apiError(body, fmt.Sprintf("Devin CLI 授权失败（HTTP %d）", resp.StatusCode))
	}
	var data struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(body, &data); err != nil {
		return "", fmt.Errorf("解析 Devin 授权响应失败: %w", err)
	}
	if strings.TrimSpace(data.Code) == "" {
		return "", fmt.Errorf("Devin 授权未返回 code: %s", snippet(body))
	}
	return data.Code, nil
}

func (c *protocolClient) cliToken(ctx context.Context, code, verifier string) (*CLISession, error) {
	resp, body, err := c.postTo(ctx, apiOrigin, pathCLIToken, map[string]any{
		"code":          code,
		"code_verifier": verifier,
	}, "")
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, apiError(body, fmt.Sprintf("Devin CLI token 交换失败（HTTP %d）", resp.StatusCode))
	}
	var data struct {
		Token      string `json:"token"`
		WebappHost string `json:"webapp_host"`
	}
	if err := json.Unmarshal(body, &data); err != nil {
		return nil, fmt.Errorf("解析 Devin CLI token 响应失败: %w", err)
	}
	token := strings.TrimSpace(data.Token)
	if token == "" {
		return nil, fmt.Errorf("Devin CLI token 为空: %s", snippet(body))
	}
	return &CLISession{
		Token:      token,
		Prefixed:   FormatSessionToken(token),
		WebappHost: data.WebappHost,
	}, nil
}

func (c *protocolClient) self(ctx context.Context, prefixed string) (string, string, error) {
	resp, body, err := c.get(ctx, apiOrigin, pathSelf, prefixed)
	if err != nil {
		return "", "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", "", apiError(body, fmt.Sprintf("/v3/self HTTP %d", resp.StatusCode))
	}
	var data struct {
		UserName string `json:"user_name"`
		OrgID    string `json:"org_id"`
	}
	_ = json.Unmarshal(body, &data)
	return data.UserName, data.OrgID, nil
}

// newPKCE 生成 RFC 7636 的 verifier / S256 challenge。
func newPKCE() (string, string, error) {
	buf := make([]byte, 48)
	if _, err := rand.Read(buf); err != nil {
		return "", "", err
	}
	verifier := base64.RawURLEncoding.EncodeToString(buf)
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:]), nil
}

// 注意 Devin 的两段式账号模型：邮箱验证码注册只创建 auth1 用户，web 侧的
// organization 是在用户首次用网页登录（浏览器会话）时自动创建的，组织名取
// 邮箱前缀。因此在组织创建前，所有 /api/* 都返回
//
//	401 {"detail":"No organizations found for auth1 user"}
//
// 这不是 token 无效（真失效返回 401 {"detail":"Unauthenticated"}），不能据此
// 判定注册失败，否则每个新账号都会被当成坏号丢掉。
func (c *protocolClient) whoami(ctx context.Context, token string) error {
	resp, body, err := c.doRetry(ctx, "会话探针", func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin+pathWhoami, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("accept", "application/json")
		req.Header.Set("authorization", "Bearer "+token)
		return req, nil
	})
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusOK {
		return nil
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		if isNoOrganization(body) {
			c.in.logf("Devin 账号已建，web 组织尚未生成（首次网页登录时自动创建）")
			return nil
		}
		return fmt.Errorf("token 无效（HTTP %d）: %s", resp.StatusCode, snippet(body))
	}
	return fmt.Errorf("会话探针返回 HTTP %d: %s", resp.StatusCode, snippet(body))
}

// isNoOrganization 判断 401 响应体是否为"auth1 用户还没有 organization"。
func isNoOrganization(body []byte) bool {
	s := strings.ToLower(string(body))
	return strings.Contains(s, "no organizations found")
}

func (c *protocolClient) exportCookies() []map[string]any {
	u, _ := url.Parse(origin)
	out := []map[string]any{}
	for _, ck := range c.cli.GetCookies(u) {
		if ck == nil || strings.TrimSpace(ck.Name) == "" {
			continue
		}
		exp := int64(0)
		if !ck.Expires.IsZero() {
			exp = ck.Expires.UnixMilli()
		}
		out = append(out, map[string]any{
			"name":      ck.Name,
			"value":     ck.Value,
			"domain":    "app.devin.ai",
			"path":      ck.Path,
			"expires":   exp,
			"http_only": ck.HttpOnly,
			"secure":    ck.Secure,
			"same_site": "Lax",
		})
	}
	return out
}

func snippet(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 240 {
		s = s[:240] + "…"
	}
	return s
}
