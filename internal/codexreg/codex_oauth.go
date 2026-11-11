package codexreg

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	http "github.com/bogdanfinn/fhttp"
)

// codexOAuthAttemptTimeout 单次 Codex OAuth 子流程（authorize→选账号→换 code→换 token）的墙钟上限。
// 代理一旦中途掉线，sentinel 的页面快照 GET 会拖很久；用它兜底，让这一步快速失败而不是干等五分钟。
const codexOAuthAttemptTimeout = 90 * time.Second

// Codex CLI 的 OAuth 参数（与官方 codex CLI / CLIProxyAPI 对齐）。
// 用已登录的网页会话 Cookie 去 authorize,first-party 应用会直接自动授权返回 code,
// 再用 PKCE code_verifier 换 access_token + refresh_token + id_token。
const (
	codexClientID    = "app_EMoamEEZ73f0CkXaXp7hrann"
	codexRedirectURI = "http://localhost:1455/auth/callback"
	// 实测：OpenAI 对新账号的 Codex CLI 授权一律强制手机验证（add-phone / Phone number
	// required），无论是否带 offline_access。因此走 OAuth 拿令牌必须接码；接码时用这个带
	// offline_access 的范围，可一并拿到 refresh_token（长期可用）。
	codexScope        = "openid profile email offline_access"
	codexAuthorizeURL = "https://auth.openai.com/oauth/authorize"
	codexTokenURL     = "https://auth.openai.com/oauth/token"
	// 选账号（CHOOSE_AN_ACCOUNT）子流程用到的接口。
	codexSessionSelectURL = "https://auth.openai.com/api/accounts/session/select"
)

// codexTokens 是 Codex OAuth 换到的三件套。
type codexTokens struct {
	AccessToken  string
	RefreshToken string
	IDToken      string
	AccountID    string
}

// genPKCE 生成 PKCE 的 code_verifier 与对应 S256 challenge。
func genPKCE() (verifier, challenge string, err error) {
	b := make([]byte, 32)
	if _, err = rand.Read(b); err != nil {
		return "", "", err
	}
	verifier = base64.RawURLEncoding.EncodeToString(b)
	sum := sha256.Sum256([]byte(verifier))
	challenge = base64.RawURLEncoding.EncodeToString(sum[:])
	return verifier, challenge, nil
}

func randomState() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "state"
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// codexDump 仅在设置了 CODEX_OAUTH_DEBUG 时把关键响应落到临时目录，方便排查
// chooser / select / add-phone 的真实结构；生产默认静默，不污染磁盘与日志。
func (c *protocolClient) codexDump(name string, body []byte) {
	if os.Getenv("CODEX_OAUTH_DEBUG") == "" {
		return
	}
	p := filepath.Join(os.TempDir(), "codex_"+name+".txt")
	if err := os.WriteFile(p, body, 0644); err == nil {
		c.in.logf("🧪 Codex 调试：已 dump %s (%d 字节)", p, len(body))
	}
}

// mintCodexTokens 在已建立的网页会话之上完成 Codex CLI 的 OAuth 授权码流程,
// 返回可用于 codex CLI / CLIProxyAPI 的 access/refresh/id token。
// 复用同一条 TLS 客户端（带着 auth.openai.com 的会话 Cookie,所以 authorize 会自动授权）。
// 每次尝试都用独立的带超时子 ctx 兜底；遇到代理抖动（超时/EOF/连接重置）最多重试 3 次,
// 每次都重新生成 PKCE 走一遍（网页会话 Cookie 仍然有效,重授权成本很低）。
func (c *protocolClient) mintCodexTokens(ctx context.Context) (*codexTokens, error) {
	var lastErr error
	for attempt := 1; attempt <= 3; attempt++ {
		attemptCtx, cancel := context.WithTimeout(ctx, codexOAuthAttemptTimeout)
		toks, err := c.mintCodexTokensOnce(attemptCtx)
		cancel()
		if err == nil {
			return toks, nil
		}
		lastErr = err
		// 父 ctx（整次注册）已到点就别再折腾了。
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// 只有疑似网络抖动（含本次尝试自身超时）才重试；逻辑/鉴权类错误直接抛出。
		if !codexRetriableErr(err) {
			return nil, err
		}
		c.in.logf("♻ Codex OAuth 第 %d/3 次因网络中断重试：%v", attempt, truncateForLog(err.Error(), 120))
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Duration(attempt) * time.Second):
		}
	}
	return nil, lastErr
}

// codexRetriableErr 在复用现有 isTransientNetErr（EOF/连接重置/单请求超时等）之外,
// 额外把“本次尝试子 ctx 超时”也算作可重试——父 ctx 是否到点在调用处单独判断。
func codexRetriableErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	if isTransientNetErr(err) {
		return true
	}
	s := strings.ToLower(err.Error())
	for _, k := range []string{
		"deadline exceeded", "request canceled", "connection refused",
		"reset by peer", "no route to host", "forcibly closed",
	} {
		if strings.Contains(s, k) {
			return true
		}
	}
	return false
}

// mintCodexTokensOnce 执行一次完整的 Codex OAuth 授权码流程。
func (c *protocolClient) mintCodexTokensOnce(ctx context.Context) (*codexTokens, error) {
	verifier, challenge, err := genPKCE()
	if err != nil {
		return nil, fmt.Errorf("生成 PKCE 失败: %w", err)
	}
	state := randomState()

	q := url.Values{}
	q.Set("response_type", "code")
	q.Set("client_id", codexClientID)
	q.Set("redirect_uri", codexRedirectURI)
	q.Set("scope", codexScope)
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")
	q.Set("state", state)
	q.Set("id_token_add_organizations", "true")
	q.Set("codex_cli_simplified_flow", "true")
	authorizeURL := codexAuthorizeURL + "?" + q.Encode()

	// 第一步：跟随 authorize 的 302 链。要么直接拿到 code（会话已授权），
	// 要么落到 CHOOSE_AN_ACCOUNT 选账号页（HTTP 200）。
	code, pageResp, err := c.followCodexCallback(ctx, authorizeURL, "https://auth.openai.com/")
	if err != nil {
		return nil, err
	}
	if code == "" {
		// 没有直接拿到 code：走选账号子流程。
		if pageResp != nil {
			c.codexDump("authorize_page", pageResp.Body)
		}
		c.in.logf("🔀 Codex authorize 落到选账号页，走 session/select 子流程")
		code, err = c.codexSelectAndCallback(ctx, authorizeURL)
		if err != nil {
			return nil, err
		}
	}
	if code == "" {
		return nil, fmt.Errorf("未能从 Codex authorize 拿到授权码")
	}

	return c.exchangeCodexCode(ctx, code, verifier)
}

// followCodexCallback 从 start 出发跟随 auth.openai.com 内部的 302,
// 直到 Location 指向本地 redirect_uri(带 code) —— 返回 code；
// 或者遇到没有重定向的页面(HTTP 200,一般是选账号页) —— 返回该页面响应、code 为空。
func (c *protocolClient) followCodexCallback(ctx context.Context, start, referer string) (string, *protoResp, error) {
	cur := start
	for i := 0; i < protocolRedirectHops; i++ {
		resp, gerr := c.get(ctx, cur, referer, false)
		if gerr != nil {
			return "", nil, fmt.Errorf("Codex authorize 请求失败: %w", gerr)
		}
		loc := resp.Location
		if loc == "" {
			// 没有重定向：到达页面（选账号页或错误页）。
			return "", resp, nil
		}
		if strings.HasPrefix(loc, codexRedirectURI) || strings.Contains(loc, "localhost:1455") || strings.Contains(loc, "127.0.0.1:1455") {
			parsed, perr := url.Parse(loc)
			if perr != nil {
				return "", nil, fmt.Errorf("解析回调地址失败: %w", perr)
			}
			if e := parsed.Query().Get("error"); e != "" {
				return "", nil, fmt.Errorf("Codex authorize 被拒: %s %s", e, parsed.Query().Get("error_description"))
			}
			return parsed.Query().Get("code"), resp, nil
		}
		base, berr := url.Parse(cur)
		if berr != nil {
			return "", nil, berr
		}
		ref, berr := url.Parse(loc)
		if berr != nil {
			return "", nil, berr
		}
		cur = base.ResolveReference(ref).String()
	}
	return "", nil, fmt.Errorf("Codex authorize 跳转次数过多（>%d）", protocolRedirectHops)
}

// codexSelectAndCallback 处理 CHOOSE_AN_ACCOUNT：读取 unified_sessions 的 id,
// POST /api/accounts/session/select（postJSON 会自动签 authorize_continue 的 Sentinel）,
// 再跟随返回的 page 跳转拿到授权码。
func (c *protocolClient) codexSelectAndCallback(ctx context.Context, authorizeURL string) (string, error) {
	sessionID, err := c.readUnifiedSessionID(ctx, authorizeURL)
	if err != nil {
		return "", err
	}
	c.in.logf("🔎 Codex 选账号：session_id=%s", truncateForLog(sessionID, 28))

	c.in.logf("➡ Codex 选账号：提交 session/select")
	resp, err := c.postJSON(ctx, codexSessionSelectURL, authorizeURL, map[string]string{"session_id": sessionID})
	if err != nil {
		return "", fmt.Errorf("Codex 选账号请求失败: %w", err)
	}
	c.codexDump("select_resp", resp.Body)
	c.in.logf("⬅ Codex 选账号：HTTP %d, 响应=%s", resp.Status, truncateForLog(string(resp.Body), 160))
	if resp.Status < 200 || resp.Status >= 300 {
		if code, msg, _ := parseAuthError(resp.Body); code != "" {
			return "", fmt.Errorf("Codex 选账号被拒 (HTTP %d code=%s): %s", resp.Status, code, truncateForLog(msg, 160))
		}
		return "", fmt.Errorf("Codex 选账号被拒 (HTTP %d): %s", resp.Status, truncateForLog(string(resp.Body), 200))
	}

	// 选账号成功：响应里 continue_url 指向下一步；page.type 说明下一页是什么。
	var sel struct {
		ContinueURL string `json:"continue_url"`
		Method      string `json:"method"`
		Page        struct {
			Type string `json:"type"`
		} `json:"page"`
		URL string `json:"url"`
	}
	_ = json.Unmarshal(resp.Body, &sel)
	next := strings.TrimSpace(sel.ContinueURL)
	if next == "" {
		next = strings.TrimSpace(sel.URL)
	}
	if loc := resp.Location; next == "" && loc != "" {
		next = loc
	}
	// 新账号做 Codex CLI 授权（offline_access/refresh_token）会被要求加手机号。
	// 探一下这堵墙到底能不能跳过。
	if sel.Page.Type == "add_phone" || strings.Contains(next, "add-phone") {
		return c.probeCodexPhoneWall(ctx, next, authorizeURL)
	}
	if strings.TrimSpace(next) == "" {
		c.codexDump("select_ok", resp.Body)
		return "", fmt.Errorf("Codex 选账号成功但未给出跳转地址: %s", truncateForLog(string(resp.Body), 200))
	}
	// 相对地址解析为绝对地址。
	if !strings.HasPrefix(next, "http") {
		base, _ := url.Parse(codexAuthorizeURL)
		if ref, perr := url.Parse(next); perr == nil {
			next = base.ResolveReference(ref).String()
		}
	}
	// 若 page 本身就是本地回调(带 code),直接解析。
	if strings.HasPrefix(next, codexRedirectURI) || strings.Contains(next, "localhost:1455") || strings.Contains(next, "127.0.0.1:1455") {
		if parsed, perr := url.Parse(next); perr == nil {
			if cd := parsed.Query().Get("code"); cd != "" {
				return cd, nil
			}
		}
	}
	code, _, err := c.followCodexCallback(ctx, next, authorizeURL)
	if err != nil {
		return "", err
	}
	return code, nil
}

// probeCodexPhoneWall 在选账号后遇到 add-phone 时，探测手机验证到底是硬性要求还是可跳过。
// 只做无 Sentinel 的 GET（加载 add-phone 页 + 读 auth session dump），避免再次触发会卡死的签发。
func (c *protocolClient) probeCodexPhoneWall(ctx context.Context, addPhoneURL, referer string) (string, error) {
	c.in.logf("📵 Codex 选账号后被要求手机验证（add-phone / Phone number required）")
	// OpenAI 对新账号发放 Codex CLI 的 offline_access(refresh_token) 强制手机验证，
	// 该页标题即 “Phone number required”，没有跳过项。排查时可开 CODEX_OAUTH_DEBUG 落页面分析。
	if os.Getenv("CODEX_OAUTH_DEBUG") != "" {
		if resp, err := c.get(ctx, addPhoneURL, referer, true); err == nil && resp != nil {
			c.codexDump("addphone_page", maybeGunzip(resp.Body))
		}
		if req, err := http.NewRequest(http.MethodGet, clientAuthSessionDumpURL, nil); err == nil {
			c.headers(req, addPhoneURL, false)
			req.Header.Set("accept", "application/json")
			if resp, derr := c.do(ctx, req); derr == nil {
				c.codexDump("addphone_session", resp.Body)
			}
		}
	}
	return "", fmt.Errorf("Codex CLI 授权要求手机验证（add-phone）；未接码无法拿到 refresh_token")
}

// readUnifiedSessionID 从 client_auth_session_dump 的 JSON 里找出选账号要用的 session id。
func (c *protocolClient) readUnifiedSessionID(ctx context.Context, referer string) (string, error) {
	req, err := http.NewRequest(http.MethodGet, clientAuthSessionDumpURL, nil)
	if err != nil {
		return "", err
	}
	c.headers(req, referer, false)
	req.Header.Set("accept", "application/json")
	resp, err := c.do(ctx, req)
	if err != nil {
		return "", fmt.Errorf("读取 auth session dump 失败: %w", err)
	}
	if resp.Status != http.StatusOK {
		c.codexDump("dump_err", resp.Body)
		return "", fmt.Errorf("读取 auth session dump HTTP %d", resp.Status)
	}
	var tree any
	if err := json.Unmarshal(resp.Body, &tree); err != nil {
		c.codexDump("dump_badjson", resp.Body)
		return "", fmt.Errorf("解析 auth session dump 失败: %w", err)
	}
	ids := findUnifiedSessionIDs(tree)
	if len(ids) == 0 {
		c.codexDump("dump_noid", resp.Body)
		return "", fmt.Errorf("auth session dump 里没有 unified_sessions id（已 dump 分析）")
	}
	// 只有一个号时直接用；多个时取第一个（我们每次只注册一个账号的会话）。
	return ids[0], nil
}

// findUnifiedSessionIDs 递归在 JSON 树里找所有 unified_sessions 元素的 id / session_id。
func findUnifiedSessionIDs(v any) []string {
	var out []string
	switch t := v.(type) {
	case map[string]any:
		for k, val := range t {
			if k == "unified_sessions" {
				if arr, ok := val.([]any); ok {
					for _, e := range arr {
						if m, ok := e.(map[string]any); ok {
							if id := firstStringField(m, "id", "session_id", "unified_session_id"); id != "" {
								out = append(out, id)
							}
						}
					}
				}
			}
			out = append(out, findUnifiedSessionIDs(val)...)
		}
	case []any:
		for _, e := range t {
			out = append(out, findUnifiedSessionIDs(e)...)
		}
	}
	return out
}

func firstStringField(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}

// exchangeCodexCode 用授权码 + code_verifier 换 access/refresh/id token。
func (c *protocolClient) exchangeCodexCode(ctx context.Context, code, verifier string) (*codexTokens, error) {
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", codexRedirectURI)
	form.Set("client_id", codexClientID)
	form.Set("code_verifier", verifier)

	req, err := http.NewRequest(http.MethodPost, codexTokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	c.headers(req, "https://auth.openai.com/", false)
	req.Header.Set("content-type", "application/x-www-form-urlencoded")
	req.Header.Set("accept", "application/json")
	resp, err := c.do(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("Codex token 交换失败: %w", err)
	}
	if resp.Status < 200 || resp.Status >= 300 {
		return nil, fmt.Errorf("Codex token 交换 HTTP %d: %s", resp.Status, truncateForLog(string(resp.Body), 200))
	}
	var tok struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		IDToken      string `json:"id_token"`
		Error        string `json:"error"`
		ErrorDesc    string `json:"error_description"`
	}
	if err := json.Unmarshal(resp.Body, &tok); err != nil {
		return nil, fmt.Errorf("解析 Codex token 响应失败: %s", truncateForLog(string(resp.Body), 200))
	}
	if tok.Error != "" {
		return nil, fmt.Errorf("Codex token 被拒: %s %s", tok.Error, tok.ErrorDesc)
	}
	// 短期模式不带 offline_access，refresh_token 为空是预期内的；只要有 access_token 即算成功。
	if strings.TrimSpace(tok.AccessToken) == "" {
		return nil, fmt.Errorf("Codex token 响应缺少 access_token")
	}
	if strings.TrimSpace(tok.RefreshToken) == "" {
		c.in.logf("ℹ️ Codex 令牌无 refresh_token（短期可用，到期需重注册）")
	}

	out := &codexTokens{
		AccessToken:  tok.AccessToken,
		RefreshToken: tok.RefreshToken,
		IDToken:      tok.IDToken,
	}
	// account_id 从 access token 的 JWT claims 里取（和网页号一致）。
	if accID, _, _, _, derr := decodeJWTClaims(tok.AccessToken); derr == nil {
		out.AccountID = accID
	}
	return out, nil
}
