package musereg

import (
	"os"
	"testing"
	"time"

	"github.com/go-rod/rod/lib/input"
)

// TestDiagEnable 验证：DOM click 输入框 + JS focus 是否能让按钮启用并成功输入。
func TestDiagEnable(t *testing.T) {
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
	t.Logf("初始 disabled=%v", continueDisabled(f))

	// 1) DOM click 输入框（触发 React onClick/onFocus）
	f.evalBool(`((sel) => {
		const els = [...document.querySelectorAll(sel)];
		const el = els.find(e => e.offsetWidth) || els[0];
		if (!el) return false;
		el.click();
		el.focus();
		return true;
	})(` + jsArg(emailInputSel) + `)`)
	time.Sleep(500 * time.Millisecond)
	t.Logf("DOM click+focus 后 disabled=%v active=%s", continueDisabled(f), activeTag(f))

	// 2) 逐字符输入
	for _, ch := range in.Email {
		_ = page.Keyboard.Type(input.Key(ch))
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(1200 * time.Millisecond)
	t.Logf("输入后 value=%q disabled=%v", readInputValue(f, emailInputSel), continueDisabled(f))

	// 3) 如果值没进，用 native setter 兜底 + 再次 DOM click 启用
	if readInputValue(f, emailInputSel) != in.Email {
		t.Log("值没进，用 native setter 兜底")
		f.evalBool(`((sel, v) => {
			const els = [...document.querySelectorAll(sel)];
			const el = els.find(e => e.offsetWidth) || els[0];
			if (!el) return false;
			const setter = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value').set;
			setter.call(el, v);
			el.dispatchEvent(new InputEvent('input', {bubbles: true, data: v, inputType: 'insertText'}));
			return true;
		})(` + jsArg(emailInputSel) + `, ` + jsArg(in.Email) + `)`)
		time.Sleep(800 * time.Millisecond)
		t.Logf("setter 后 value=%q disabled=%v", readInputValue(f, emailInputSel), continueDisabled(f))
	}

	// 4) 点「继续」
	t.Logf("点继续=%v", clickButtonInFrame(f, "Continue|继续", true))
	for i := 0; i < 15; i++ {
		time.Sleep(1 * time.Second)
		if cf := museFrame(page); cf != nil && cf.evalBool(codeJS) {
			t.Logf(">>> 进入验证码页（%ds）", i+1)
			txt := frameBodyText(cf)
			if len(txt) > 300 {
				txt = txt[:300]
			}
			t.Logf("验证码页文本: %s", txt)
			return
		}
	}
	t.Log("没进验证码页")
	txt := frameBodyText(f)
	if len(txt) > 300 {
		txt = txt[:300]
	}
	t.Logf("当前文本: %s", txt)
}

func activeTag(f *frameRef) string {
	v, err := f.eval(`() => document.activeElement ? document.activeElement.tagName + '.' + (document.activeElement.getAttribute('placeholder')||'') : 'none'`)
	if err != nil {
		return "err"
	}
	return v.Str()
}
