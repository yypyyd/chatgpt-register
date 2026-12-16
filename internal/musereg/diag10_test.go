package musereg

import (
	"os"
	"testing"
	"time"

	"github.com/go-rod/rod/lib/input"
	"github.com/go-rod/rod/lib/proto"
)

// TestDiagTyping 试验几种输入方式，看哪种能让「继续」按钮解除 disabled。
func TestDiagTyping(t *testing.T) {
	if os.Getenv("MUSE_DIAG") == "" {
		t.Skip("设置 MUSE_DIAG=1 才运行")
	}
	in := Input{Country: "hk", Email: "probe12345@example.com", Log: func(f string, a ...any) {
		t.Logf("[log] "+f, a...)
	}}
	bundle, _, err := launchRodBrowser(in)
	if err != nil {
		t.Fatalf("启动浏览器失败: %v", err)
	}
	page := bundle.Page
	gotoURL(page, buildURL(targetSite, "hk"), 90*time.Second)

	for i := 0; i < 120; i++ {
		time.Sleep(1 * time.Second)
		if modalVisible(page) {
			if r := findCaptchaRect(page); r != nil {
				clickCaptcha(page, r)
			}
		}
		if f := museFrame(page); f != nil && f.evalBool(emailJS) {
			t.Logf("表单就绪（%ds）", i)
			break
		}
	}
	f := museFrame(page)
	if f == nil {
		t.Fatal("没有 muse 帧")
	}

	disabledNow := func() bool {
		return continueDisabled(f)
	}
	t.Logf("初始 disabled=%v", disabledNow())

	// 方式 A：rod Keyboard.Type 逐字符（当前实现）
	t.Log("--- 方式 A: Keyboard.Type ---")
	focusInput(f, emailInputSel)
	for _, ch := range in.Email {
		_ = page.Keyboard.Type(input.Key(ch))
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(1500 * time.Millisecond)
	t.Logf("A 后 value=%q disabled=%v", readInputValue(f, emailInputSel), disabledNow())

	// 方式 B：CDP Input.insertText（模拟粘贴/输入法）
	t.Log("--- 方式 B: Input.insertText ---")
	focusInput(f, emailInputSel)
	_ = proto.InputInsertText{Text: in.Email}.Call(page)
	time.Sleep(1500 * time.Millisecond)
	t.Logf("B 后 value=%q disabled=%v", readInputValue(f, emailInputSel), disabledNow())

	// 方式 C：native setter + 完整事件序列（input, change, keyup, blur）
	t.Log("--- 方式 C: native setter + events ---")
	f.evalBool(`((sel, v) => {
		const els = [...document.querySelectorAll(sel)];
		const el = els.find(e => e.offsetWidth) || els[0];
		if (!el) return false;
		const setter = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value').set;
		el.focus();
		setter.call(el, v);
		el.dispatchEvent(new InputEvent('input', {bubbles: true, data: v, inputType: 'insertText'}));
		el.dispatchEvent(new Event('change', {bubbles: true}));
		el.dispatchEvent(new KeyboardEvent('keyup', {bubbles: true}));
		return true;
	})(` + jsArg(emailInputSel) + `, ` + jsArg(in.Email) + `)`)
	time.Sleep(1500 * time.Millisecond)
	t.Logf("C 后 value=%q disabled=%v", readInputValue(f, emailInputSel), disabledNow())

	// 方式 D：真实按键 + 末尾补一个字符再删掉（强制 React 感知）
	t.Log("--- 方式 D: type + 末尾扰动 ---")
	focusInput(f, emailInputSel)
	_ = page.Keyboard.Press(input.Key('x'))
	_ = page.Keyboard.Release(input.Key('x'))
	time.Sleep(200 * time.Millisecond)
	_ = page.Keyboard.Press(input.Backspace)
	_ = page.Keyboard.Release(input.Backspace)
	time.Sleep(1500 * time.Millisecond)
	t.Logf("D 后 value=%q disabled=%v", readInputValue(f, emailInputSel), disabledNow())

	// 最后 dump React 内部值
	if v, e := f.eval(`((sel) => {
		const els = [...document.querySelectorAll(sel)];
		const el = els.find(e => e.offsetWidth) || els[0];
		if (!el) return 'no el';
		const key = Object.keys(el).find(k => k.startsWith('__reactProps') || k.startsWith('__reactEventHandlers'));
		const st = key ? el[key] : null;
		return 'value=' + JSON.stringify(el.value) + ' reactKey=' + key + ' isValid=' + (st && st.value);
	})(` + jsArg(emailInputSel) + `)`); e == nil {
		t.Logf("React 内部: %s", v.Str())
	}
}
