package musereg

import (
	"context"
	"os"
	"testing"
	"time"
)

// TestDiagDOM 在 muse 帧加载完成后，转储表单元素（输入框/按钮/下拉）的真实属性，
// 用于把选择器从「英文文案」改成「结构/属性」匹配。
func TestDiagDOM(t *testing.T) {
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

	ctx, cancel := context.WithTimeout(context.Background(), 240*time.Second)
	defer cancel()
	ok, gerr := handleGate(ctx, page, 180*time.Second, in)
	t.Logf("handleGate=%v err=%v", ok, gerr)
	if re := detectRefusal(page, false); re != nil {
		t.Logf("refusal: code=%s matched=%q text=%.160q", re.Code, re.Matched, re.Text)
	}

	var f *frameRef
	for i := 0; i < 60; i++ {
		time.Sleep(1 * time.Second)
		if cand := museFrame(page); cand != nil {
			txt := frameBodyText(cand)
			if len(txt) > 20 {
				f = cand
				t.Logf("t=%ds muse frame=%s", i, cand.URL)
				break
			}
		}
	}
	if f == nil {
		t.Fatal("没等到 muse 帧")
	}

	dumpJS := `() => {
		const out = [];
		const desc = el => {
			const a = [];
			a.push(el.tagName);
			if (el.type) a.push('type=' + el.type);
			if (el.id) a.push('#' + el.id);
			if (el.name) a.push('name=' + el.name);
			if (el.placeholder) a.push('placeholder=' + JSON.stringify(el.placeholder));
			if (el.getAttribute('aria-label')) a.push('aria=' + JSON.stringify(el.getAttribute('aria-label')));
			if (el.getAttribute('role')) a.push('role=' + el.getAttribute('role'));
			if (el.getAttribute('inputmode')) a.push('inputmode=' + el.getAttribute('inputmode'));
			if (el.getAttribute('autocomplete')) a.push('ac=' + el.getAttribute('autocomplete'));
			const r = el.getBoundingClientRect();
			a.push('rect=' + Math.round(r.x) + ',' + Math.round(r.y) + ' ' + Math.round(r.width) + 'x' + Math.round(r.height));
			if (el.disabled) a.push('DISABLED');
			const tx = (el.innerText || '').trim().replace(/\s+/g, ' ');
			if (tx && tx.length < 40) a.push('text=' + JSON.stringify(tx));
			return a.join(' ');
		};
		for (const el of document.querySelectorAll('input,textarea,select,button,[role="button"],[role="combobox"],[role="option"]')) {
			out.push(desc(el));
		}
		return out.join('\n');
	}`
	if v, err := f.eval(dumpJS); err == nil {
		t.Logf("=== 表单元素 ===\n%s", v.Str())
	} else {
		t.Logf("dump 失败: %v", err)
	}
	if res, e := page.Eval(dumpJS); e == nil {
		t.Logf("=== 顶层元素 ===\n%s", res.Value.Str())
	}
	txt := frameBodyText(f)
	if len(txt) > 1500 {
		txt = txt[:1500]
	}
	t.Logf("=== muse 帧文本 ===\n%s", txt)
	if png, perr := page.Screenshot(true, &screenshotPng); perr == nil {
		_ = os.WriteFile(`C:\Users\Administrator\.pi-desktop\scratch\ab1a7179-7abf-47f5-b4a3-c4f503384cba\diag_dom.png`, png, 0o644)
	}
}
