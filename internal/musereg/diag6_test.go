package musereg

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/go-rod/rod/lib/input"
)

// TestDiagZH 用当前（中文）locale 走完邮箱表单，dump 各步骤的中文文案，
// 以便把选择器改成中英双语匹配。
func TestDiagZH(t *testing.T) {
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

	// 等 muse 帧文本稳定
	var f *frameRef
	for i := 0; i < 60; i++ {
		time.Sleep(1 * time.Second)
		if cand := museFrame(page); cand != nil && len(frameBodyText(cand)) > 50 {
			f = cand
			break
		}
	}
	if f == nil {
		t.Fatal("没等到 muse 帧")
	}
	txt := frameBodyText(f)
	if len(txt) > 600 {
		txt = txt[:600]
	}
	t.Logf("=== muse 登录页文本 ===\n%s", txt)

	// 填邮箱并提交，看验证码页中文文案
	email := in.Email
	// 找输入框：中文 placeholder
	sel := `input[placeholder*="Mobile number or email"], input[placeholder*="手机号或邮箱"], input[placeholder*="邮箱"]`
	r := &runner{in: in, page: bundle, identity: randIdentity()}
	_ = r
	if !focusInput(f, sel) {
		t.Log("focus 邮箱输入框失败")
	} else {
		for _, ch := range email {
			_ = page.Keyboard.Type(input.Key(ch))
			time.Sleep(20 * time.Millisecond)
		}
	}
	time.Sleep(1 * time.Second)
	t.Logf("输入框值: %q", readInputValue(f, sel))
	txt2 := frameBodyText(f)
	if len(txt2) > 400 {
		txt2 = txt2[:400]
	}
	t.Logf("=== 填邮箱后 ===\n%s", txt2)

	// 点「继续」按钮
	clicked := clickButtonInFrame(f, "继续", true)
	t.Logf("点继续=%v", clicked)
	time.Sleep(4 * time.Second)
	txt3 := frameBodyText(f)
	if len(txt3) > 600 {
		txt3 = txt3[:600]
	}
	t.Logf("=== 点继续后 ===\n%s", txt3)

	// dump 所有 input/button
	if out, e := f.eval(`() => {
		const out = [];
		for (const el of document.querySelectorAll('input,button,[role="button"],[role="combobox"]')) {
			const r = el.getBoundingClientRect();
			if (r.width === 0) continue;
			const a = [];
			a.push(el.tagName);
			if (el.type) a.push('type=' + el.type);
			if (el.placeholder) a.push('ph=' + JSON.stringify(el.placeholder));
			if (el.getAttribute('aria-label')) a.push('aria=' + JSON.stringify(el.getAttribute('aria-label')));
			if (el.getAttribute('inputmode')) a.push('im=' + el.getAttribute('inputmode'));
			if (el.disabled) a.push('DISABLED');
			const tx = (el.innerText||'').trim().replace(/\s+/g,' ');
			if (tx) a.push('tx=' + JSON.stringify(tx));
			out.push(a.join(' '));
		}
		return out.join('\n');
	}`); e == nil {
		t.Logf("=== inputs/buttons ===\n%s", out.Str())
	}
}
