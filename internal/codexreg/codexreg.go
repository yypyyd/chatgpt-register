// Package codexreg 用纯协议注册 ChatGPT 账号并保存可恢复的网页会话。
// Agent Identity 注册不属于当前生产流程。
package codexreg

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// geoLookupUserAgent 仅用于 Go 侧查询 ip-api 的请求头。
const geoLookupUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/140.0.0.0 Safari/537.36"

// Input 单个账号的生产参数。
type Input struct {
	Email    string
	Password string // 注册流程要求创建密码时使用（为空则自动生成）
	FullName string
	Age      string
	Proxy    string // 空=直连

	// AccountType 账号类型："web"（默认，只拿网页会话）或 "codex"
	// （网页会话之上再做一次 Codex CLI 的 OAuth，拿到可用于 codex CLI / CLIProxyAPI 的
	// refresh_token + id_token）。
	AccountType string

	// FetchCode 拉取 ChatGPT 发到邮箱的验证码。由 producer 用 mailfetch 实现。
	// after 非零时只接受该时刻之后收到的邮件，用于重发验证码后避免抓回旧码。
	FetchCode func(ctx context.Context, after time.Time) (string, error)

	// Log 输出进度（可为 nil）。
	Log func(format string, a ...any)
}

// Result 生产结果。
type Result struct {
	AccessToken string         `json:"-"`
	AuthJSON    map[string]any `json:"auth_json"`
	AccountID   string         `json:"account_id"`
	UserID      string         `json:"user_id"`
	PlanType    string         `json:"plan_type"`
	UserAgent   string         `json:"user_agent"`
	EgressIP    string         `json:"egress_ip"`
	Country     string         `json:"country"`
}

func (in Input) logf(format string, a ...any) {
	if in.Log != nil {
		in.Log(format, a...)
	}
}

// Register 纯协议生产一个 ChatGPT 账号并保存 Cookie 与 accessToken。
func Register(ctx context.Context, in Input) (*Result, error) {
	if in.FetchCode == nil {
		return nil, fmt.Errorf("缺少 FetchCode 回调，无法自动读取验证码")
	}
	if in.FullName == "" {
		in.FullName = genName()
	}
	if in.Age == "" {
		in.Age = genAge()
	}
	if in.Password == "" {
		in.Password = GenPassword(16)
	}

	br, err := registerProtocol(ctx, in)
	if err != nil {
		return nil, fmt.Errorf("ChatGPT 注册失败: %w", err)
	}

	res, claimsErr := buildChatGPTResult(br.AccessToken, in.Email)
	if claimsErr != nil {
		in.logf("⚠️ accessToken 元数据解析失败，仍按注册成功处理: %v", claimsErr)
	}
	res.UserAgent, res.EgressIP, res.Country = br.UserAgent, br.EgressIP, br.Country
	res.AuthJSON["user_agent"] = br.UserAgent
	res.AuthJSON["screen"] = br.Screen
	res.AuthJSON["registered_ip"] = br.EgressIP
	res.AuthJSON["registered_country"] = br.Country
	res.AuthJSON["registered_timezone"] = br.Timezone
	res.AuthJSON["registered_locale"] = br.Locale
	res.AuthJSON["registered_languages"] = br.Languages
	res.AuthJSON["registered_at"] = time.Now().UTC().Format(time.RFC3339)
	accountType := "web"
	if strings.EqualFold(in.AccountType, "codex") {
		accountType = "codex"
	}
	res.AuthJSON["account_type"] = accountType
	if accountType == "codex" {
		res.AuthJSON["session_type"] = "codex_cli"
		if strings.TrimSpace(br.RefreshToken) != "" {
			// 接码过墙后的完整 OAuth 凭据：带 refresh_token/id_token，可长期续。
			res.AuthJSON["credential_source"] = "oauth"
		} else {
			// 不接码的短期凭据：用网页会话 access_token，无 refresh_token，到期需重注册。
			res.AuthJSON["credential_source"] = "web_access_token"
			res.AuthJSON["long_term"] = false
		}
	} else {
		res.AuthJSON["session_type"] = "chatgpt_web"
		res.AuthJSON["credential_source"] = "web_session"
	}
	res.AuthJSON["register_engine"] = "protocol"
	res.AuthJSON["tls_profile"] = protocolTLSProfileName()
	res.AuthJSON["chrome_major"] = br.ChromeMajor
	res.AuthJSON["sentinel_display"] = br.SentinelDisplay
	res.AuthJSON["auth_api"] = "protocol"
	res.AuthJSON["cookies"] = br.Cookies
	res.AuthJSON["refresh_token"] = br.RefreshToken
	res.AuthJSON["id_token"] = br.IDToken
	if in.Proxy != "" {
		res.AuthJSON["proxy"] = in.Proxy
	}

	// 全协议库存以 Web Session 为准。注册瞬间打 conversation/init
	// 会把刚建的号送进异步反滥用复核；出库管线稍后会再取 AT 并探针。
	res.AuthJSON["token_initially_verified_at"] = time.Now().UTC().Format(time.RFC3339)
	return res, nil
}

func buildChatGPTResult(accessToken, fallbackEmail string) (*Result, error) {
	res := &Result{AccessToken: accessToken}
	res.AuthJSON = map[string]any{
		"auth_mode":    "chatgpt",
		"access_token": accessToken,
		"email":        fallbackEmail,
	}

	accountID, userID, email, planType, err := decodeJWTClaims(accessToken)
	if err != nil {
		return res, err
	}
	if email == "" {
		email = fallbackEmail
	}
	res.AccountID = accountID
	res.UserID = userID
	res.PlanType = planType
	res.AuthJSON["account_id"] = accountID
	res.AuthJSON["chatgpt_user_id"] = userID
	res.AuthJSON["email"] = email
	res.AuthJSON["plan_type"] = planType
	return res, nil
}
