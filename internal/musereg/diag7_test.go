package musereg

import (
	"os"
	"testing"
	"time"
)

// TestDiagCapState 点击 cap-widget 后，逐秒观察它的状态变化，看 PoW 是否进行、是否报错。
func TestDiagCapState(t *testing.T) {
	if os.Getenv("MUSE_DIAG") == "" {
		t.Skip("设置 MUSE_DIAG=1 才运行")
	}
	in := Input{Country: "hk", Email: "diag@example.com", Log: func(f string, a ...any) {
		t.Logf("[log] "+f, a...)
	}}
	bundle, _, err := launchRodBrowser(in)
	if err != nil {
		t.Fatalf("启动浏览器失败: %v", err)
	}
	page := bundle.Page
	gotoURL(page, buildURL(targetSite, "hk"), 90*time.Second)

	// 等弹窗出现
	for i := 0; i < 60; i++ {
		time.Sleep(500 * time.Millisecond)
		if modalVisible(page) {
			break
		}
	}
	time.Sleep(4 * time.Second)

	stateJS := `() => {
		const cap = document.querySelector('cap-widget');
		if (!cap) return 'no cap-widget';
		const out = [];
		out.push('attrs=' + [cap.dataset.state||'', cap.getAttribute('data-state')||'', cap.dataset.solving||''].join(','));
		const sr = cap.shadowRoot;
		if (sr) {
			out.push('text=' + JSON.stringify((sr.textContent||'').replace(/\s+/g,' ').trim().slice(0, 200)));
			const cb = sr.querySelector('.checkbox,.captcha-trigger,[data-state]');
			out.push('cls=' + (cb ? cb.className : ''));
		}
		const r = cap.getBoundingClientRect();
		out.push('rect=' + Math.round(r.x) + ',' + Math.round(r.y) + ' ' + Math.round(r.width) + 'x' + Math.round(r.height));
		return out.join(' | ');
	}`

	if v, e := page.Eval(stateJS); e == nil {
		t.Logf("初始: %s", v.Value.Str())
	}
	// 点击 cap-widget 中心
	r := findCaptchaRect(page)
	t.Logf("findCaptchaRect=%+v", r)
	if r != nil {
		clickCaptcha(page, r)
		t.Logf("已点击 %.0f,%.0f", r.X, r.Y)
	}
	for i := 0; i < 40; i++ {
		time.Sleep(1 * time.Second)
		v, e := page.Eval(stateJS)
		line := ""
		if e == nil {
			line = v.Value.Str()
		}
		body := bodyText(page)
		modal := modalVisible(page)
		if len(body) > 120 {
			body = body[:120]
		}
		t.Logf("t=%02ds modal=%v %s body=%q", i+1, modal, line, body)
		if !modal {
			t.Logf("弹窗已消失（验证通过）")
			break
		}
	}
}
