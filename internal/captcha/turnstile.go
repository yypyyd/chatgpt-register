package captcha

import (
	"context"
	"fmt"
	"net/url"
	"strings"
)

// SolveTurnstile 提交 Cloudflare Turnstile 任务并轮询取回 token。
// action / cdata 为站点渲染组件时传的参数，页面上没有则传空。
// 返回的是打码平台在真实挑战里拿到的 token，程序自身不做任何伪造或绕过。
func (t *TwoCaptcha) SolveTurnstile(ctx context.Context, sitekey, pageURL, action, cdata string) (string, error) {
	if strings.TrimSpace(t.Key) == "" {
		return "", fmt.Errorf("未配置 2Captcha key")
	}
	if sitekey == "" || pageURL == "" {
		return "", fmt.Errorf("缺少 sitekey 或页面地址")
	}
	form := url.Values{
		"key":     {t.Key},
		"method":  {"turnstile"},
		"sitekey": {sitekey},
		"pageurl": {pageURL},
		"json":    {"1"},
	}
	if action != "" {
		form.Set("action", action)
	}
	if cdata != "" {
		form.Set("data", cdata)
	}
	if ua := strings.TrimSpace(t.UserAgent); ua != "" {
		form.Set("userAgent", ua)
	}
	if p := strings.TrimSpace(t.Proxy); p != "" {
		form.Set("proxy", p)
		pt := strings.ToUpper(strings.TrimSpace(t.ProxyType))
		if pt == "" {
			pt = "HTTP"
		}
		form.Set("proxytype", pt)
	}
	id, err := t.submit(ctx, form)
	if err != nil {
		return "", err
	}
	t.logf("2Captcha 已提交 Turnstile 任务，等待结果")
	return t.poll(ctx, id)
}
