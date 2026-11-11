package codexreg

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strings"

	http "github.com/bogdanfinn/fhttp"
)

// Codex CLI 的 OAuth 参数（与官方 codex CLI / CLIProxyAPI 对齐）。
// 用已登录的网页会话 Cookie 去 authorize,first-party 应用会直接自动授权返回 code,
// 再用 PKCE code_verifier 换 access_token + refresh_token + id_token。
const (
	codexClientID    = "app_EMoamEEZ73f0CkXaXp7hrann"
	codexRedirectURI = "http://localhost:1455/auth/callback"
	codexScope       = "openid profile email offline_access"
	codexAuthorizeURL = "https://auth.openai.com/oauth/authorize"
	codexTokenURL     = "https://auth.openai.com/oauth/token"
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

// mintCodexTokens 在已建立的网页会话之上完成 Codex CLI 的 OAuth 授权码流程,
// 返回可用于 codex CLI / CLIProxyAPI 的 access/refresh/id token。
// 复用同一条 TLS 客户端（带着 auth.openai.com 的会话 Cookie,所以 authorize 会自动授权）。
func (c *protocolClient) mintCodexTokens(ctx context.Context) (*codexTokens, error) {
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

	// 跟随 auth.openai.com 内部的若干 302,直到 Location 指向本地 redirect_uri(带 code)。
	code := ""
	cur := authorizeURL
	for i := 0; i < protocolRedirectHops; i++ {
		resp, gerr := c.get(ctx, cur, "https://auth.openai.com/", false)
		if gerr != nil {
			return nil, fmt.Errorf("Codex authorize 请求失败: %w", gerr)
		}
		loc := resp.Location
		if loc == "" {
			// 没有重定向：遇到了页面。dump 到文件分析,并尝试从页面里抠出授权跳转/表单。
			body := resp.Body
			_ = os.WriteFile("codex_authorize_dump.html", body, 0644)
			c.in.logf("Codex authorize 返回 200,已 dump codex_authorize_dump.html (%d 字节)", len(body))
			return nil, fmt.Errorf("Codex authorize 未返回重定向 (HTTP %d),已 dump 页面分析", resp.Status)
		}
		if strings.HasPrefix(loc, codexRedirectURI) || strings.Contains(loc, "localhost:1455") || strings.Contains(loc, "127.0.0.1:1455") {
			parsed, perr := url.Parse(loc)
			if perr != nil {
				return nil, fmt.Errorf("解析回调地址失败: %w", perr)
			}
			if e := parsed.Query().Get("error"); e != "" {
				return nil, fmt.Errorf("Codex authorize 被拒: %s %s", e, parsed.Query().Get("error_description"))
			}
			code = parsed.Query().Get("code")
			break
		}
		// 相对地址解析为绝对地址后继续跟
		base, berr := url.Parse(cur)
		if berr != nil {
			return nil, berr
		}
		ref, berr := url.Parse(loc)
		if berr != nil {
			return nil, berr
		}
		cur = base.ResolveReference(ref).String()
	}
	if code == "" {
		return nil, fmt.Errorf("未能从 Codex authorize 拿到授权码")
	}

	// 用 code + code_verifier 换 token。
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
	if strings.TrimSpace(tok.RefreshToken) == "" || strings.TrimSpace(tok.AccessToken) == "" {
		return nil, fmt.Errorf("Codex token 响应缺少 access_token 或 refresh_token")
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
