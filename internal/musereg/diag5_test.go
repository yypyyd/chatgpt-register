package musereg

import (
	"os"
	"testing"
	"time"
)

// TestDiagModal 在验证弹窗出现时 dump 弹窗 HTML 结构，并试试点不同坐标看能否通过。
func TestDiagModal(t *testing.T) {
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
	for i := 0; i < 40; i++ {
		time.Sleep(500 * time.Millisecond)
		if modalVisible(page) {
			t.Logf("t=%.1fs modal 出现", float64(i)*0.5)
			break
		}
	}
	time.Sleep(2 * time.Second)

	// dump 整个弹窗（含 shadow root 与 iframe）
	out, e := page.Eval(`() => {
		const out = [];
		// 找包含 One quick check 的最外层
		let root = null;
		for (const el of document.querySelectorAll('div,section,dialog,[role="dialog"]')) {
			const t = (el.innerText || '');
			if (t.includes('One quick check') && t.length < 400) { root = el; }
		}
		if (root) {
			out.push('ROOT ' + root.tagName + ' class=' + root.className + ' html=' + root.outerHTML.slice(0, 3000));
		}
		// 找 iframe
		for (const fr of document.querySelectorAll('iframe')) {
			out.push('IFRAME ' + (fr.src||'') + ' ' + JSON.stringify((() => { const r = fr.getBoundingClientRect(); return {x:r.x,y:r.y,w:r.width,h:r.height}; })()));
		}
		// 找 shadow hosts
		for (const el of document.querySelectorAll('*')) {
			if (el.shadowRoot) out.push('SHADOW ' + el.tagName + ' ' + el.shadowRoot.innerHTML.slice(0, 2000));
		}
		return out.join('\n');
	}`)
	if e == nil {
		t.Logf("=== 弹窗结构 ===\n%s", out.Value.Str())
	} else {
		t.Logf("dump 失败: %v", e)
	}

	// 看当前验证文案元素
	txt, e2 := page.Eval(`() => {
		const out = [];
		const norm = s => (s||'').replace(/\s+/g,' ').trim();
		for (const el of document.querySelectorAll('*')) {
			if (el.childElementCount) continue;
			const tx = norm(el.innerText);
			if (tx.includes('One quick') || tx.includes('Verify') || tx.includes('verification') || tx.includes('确认')) {
				const r = el.getBoundingClientRect();
				out.push(el.tagName + ' ' + JSON.stringify(tx) + ' ' + JSON.stringify({x:r.x,y:r.y,w:r.width,h:r.height, vis:!!(el.offsetWidth||el.offsetHeight)}));
			}
		}
		return out.join('\n');
	}`)
	if e2 == nil {
		t.Logf("=== 验证文案 ===\n%s", txt.Value.Str())
	}
}
