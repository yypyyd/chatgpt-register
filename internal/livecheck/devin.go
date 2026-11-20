package livecheck

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Devin 测活有两条口径，优先用 CLI 会话，其次才是 auth1 token：
//
//  1. 有 session_token（devin-session-token$<JWT>）时请求 api.devin.ai/v3/self。
//     这是导出给 CLIProxyAPI 实际使用的凭据，401/403 就是真的不能用了。
//  2. 只有 auth1 token 时请求 app.devin.ai/api/users/ui-language。新注册账号在
//     web 侧还没有 organization，Devin 会返回
//     401 {"detail":"No organizations found for auth1 user"} —— 这表示 token
//     有效、只是组织未生成，属于 alive，不能判死。

const (
	devinWhoamiURL  = "https://app.devin.ai/api/users/ui-language"
	devinSelfURL    = "https://api.devin.ai/v3/self"
	devinUserAgent  = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/146.0.0.0 Safari/537.36"
	devinTokenPrefx = "devin-session-token$"
)

// DevinItem 一个待测活的 Devin 账号。
type DevinItem struct {
	ID           uint
	Token        string // auth1 token，兼容老记录
	SessionToken string // CLI 会话（可带前缀），优先使用
	Proxy        string
}

// CheckDevin 批量测活。返回 id -> alive/dead/unknown。
func CheckDevin(ctx context.Context, items []DevinItem, onChunk Chunk) map[uint]string {
	out := make(map[uint]string, len(items))
	if len(items) == 0 {
		return out
	}

	var (
		mu  sync.Mutex
		wg  sync.WaitGroup
		sem = make(chan struct{}, 4)
	)
	record := func(id uint, st string) {
		mu.Lock()
		out[id] = st
		mu.Unlock()
		emit(onChunk, map[uint]string{id: st})
	}

	for _, it := range items {
		if ctx.Err() != nil || (strings.TrimSpace(it.Token) == "" && strings.TrimSpace(it.SessionToken) == "") {
			record(it.ID, StatusUnknown)
			continue
		}
		wg.Add(1)
		go func(it DevinItem) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			client, closeClient, err := probeClient(it.Proxy)
			if err != nil {
				record(it.ID, StatusUnknown)
				return
			}
			defer closeClient()
			record(it.ID, probeDevinSession(ctx, client, it))
		}(it)
	}
	wg.Wait()
	return out
}

func probeDevinSession(ctx context.Context, client *http.Client, it DevinItem) string {
	if sess := devinFormatSessionToken(it.SessionToken); sess != "" {
		return probeDevinSelf(ctx, client, sess)
	}
	return probeDevinWhoami(ctx, client, it.Token)
}

// probeDevinSelf 用 CLI 会话打 /v3/self：这是导出凭据的真实可用性。
func probeDevinSelf(ctx context.Context, client *http.Client, sessionToken string) string {
	reqCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, devinSelfURL, nil)
	if err != nil {
		return StatusUnknown
	}
	req.Header.Set("accept", "application/json")
	req.Header.Set("authorization", "Bearer "+sessionToken)
	req.Header.Set("user-agent", devinUserAgent)

	resp, err := client.Do(req)
	if err != nil {
		return StatusUnknown
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))

	switch {
	case resp.StatusCode == http.StatusOK:
		return StatusAlive
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return StatusDead
	default:
		return StatusUnknown
	}
}

func probeDevinWhoami(ctx context.Context, client *http.Client, token string) string {
	reqCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, devinWhoamiURL, nil)
	if err != nil {
		return StatusUnknown
	}
	req.Header.Set("accept", "application/json")
	req.Header.Set("authorization", "Bearer "+strings.TrimSpace(token))
	req.Header.Set("user-agent", devinUserAgent)
	req.Header.Set("origin", "https://app.devin.ai")
	req.Header.Set("referer", "https://app.devin.ai/")

	resp, err := client.Do(req)
	if err != nil {
		return StatusUnknown
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))

	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		if strings.Contains(strings.ToLower(string(body)), "no organizations found") {
			return StatusAlive
		}
		return StatusDead
	case resp.StatusCode == http.StatusOK:
		return StatusAlive
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
		return StatusUnknown
	default:
		return StatusUnknown
	}
}

// devinFormatSessionToken 补 devin-session-token$ 前缀；空值返回空串。
func devinFormatSessionToken(raw string) string {
	t := strings.TrimSpace(raw)
	if t == "" || strings.HasPrefix(t, devinTokenPrefx) {
		return t
	}
	return devinTokenPrefx + t
}

// DevinItemFromAuthJSON 从 AuthData 解析凭据与代理。
func DevinItemFromAuthJSON(id uint, authData, proxy string) DevinItem {
	item := DevinItem{ID: id, Proxy: proxy}
	var parsed struct {
		Token        string `json:"token"`
		SessionToken string `json:"session_token"`
	}
	if json.Unmarshal([]byte(authData), &parsed) == nil {
		item.Token = parsed.Token
		item.SessionToken = parsed.SessionToken
	}
	return item
}
