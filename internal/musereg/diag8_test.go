package musereg

import (
	"os"
	"testing"
	"time"
)

// TestDiagCapAPI 检查页面里 Cap.js 暴露的 API，以及能否直接触发 solve。
func TestDiagCapAPI(t *testing.T) {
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
	for i := 0; i < 60; i++ {
		time.Sleep(500 * time.Millisecond)
		if modalVisible(page) {
			break
		}
	}
	time.Sleep(4 * time.Second)

	// 1. 检查 window 上的 Cap 对象 / captcha 实例
	if v, e := page.Eval(`() => {
		const out = [];
		out.push('Cap=' + typeof window.Cap);
		out.push('capjs=' + typeof window.cap);
		const cap = document.querySelector('cap-widget');
		out.push('widget=' + (cap ? 'yes' : 'no'));
		if (cap) {
			out.push('ownProps=' + Object.getOwnPropertyNames(cap).join(','));
			out.push('protoProps=' + Object.getOwnPropertyNames(Object.getPrototypeOf(cap)).join(','));
			out.push('apiEndpoint=' + cap.getAttribute('data-cap-api-endpoint'));
			out.push('tokenInput=' + (cap.querySelector('input[name="cap-token"]') ? 'yes' : 'no'));
			// shadow 里的结构
			const sr = cap.shadowRoot;
			if (sr) {
				out.push('srHTML=' + sr.innerHTML.replace(/<style[\s\S]*?<\/style>/g, '').slice(0, 1500));
			}
		}
		return out.join('\n');
	}`); e == nil {
		t.Logf("=== Cap 对象 ===\n%s", v.Value.Str())
	} else {
		t.Logf("eval 失败: %v", e)
	}

	// 2. 试着点击 shadow 内部的 .captcha-trigger 元素（派发真实 DOM click）
	if v, e := page.Eval(`() => {
		const cap = document.querySelector('cap-widget');
		if (!cap || !cap.shadowRoot) return 'no shadow';
		const trg = cap.shadowRoot.querySelector('.captcha-trigger');
		if (!trg) return 'no trigger';
		trg.click();
		return 'clicked via DOM';
	}`); e == nil {
		t.Logf("DOM click: %s", v.Value.Str())
	}
	for i := 0; i < 25; i++ {
		time.Sleep(1 * time.Second)
		v, _ := page.Eval(`() => {
			const cap = document.querySelector('cap-widget');
			if (!cap) return 'gone';
			const tok = cap.querySelector('input[name="cap-token"]');
			const srText = cap.shadowRoot ? (cap.shadowRoot.textContent||'').replace(/[\s]+/g,' ').trim() : '';
			const m = srText.match(/(Verifying|verified|retry|Try again|Error|错误|验证)[^\n]{0,40}/i);
			return 'token=' + (tok ? JSON.stringify((tok.value||'').slice(0,20)) : 'none') + ' state=' + (cap.dataset.state||'') + ' hint=' + (m?m[0]:'');
		}`)
		modal := modalVisible(page)
		t.Logf("t=%02ds modal=%v %s", i+1, modal, v.Value.Str())
		if !modal {
			t.Logf(">>> 弹窗消失")
			break
		}
	}
}
