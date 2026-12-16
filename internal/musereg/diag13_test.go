package musereg

import (
	"os"
	"testing"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
)

// TestDiagCombo 组合策略：真实鼠标点击输入框（解锁按钮）+ native setter 写值 + 点继续。
func TestDiagCombo(t *testing.T) {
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

	// 1) 真实鼠标点击输入框中心
	pos := elementCenter(page, f, emailInputSel)
	if pos != nil {
		t.Logf("点击输入框 %.0f,%.0f", pos[0], pos[1])
		_ = page.Mouse.MoveTo(proto.NewPoint(pos[0]-50, pos[1]-20))
		_ = page.Mouse.MoveLinear(proto.NewPoint(pos[0], pos[1]), 8)
		time.Sleep(100 * time.Millisecond)
		_ = page.Mouse.Down(proto.InputMouseButtonLeft, 1)
		time.Sleep(60 * time.Millisecond)
		_ = page.Mouse.Up(proto.InputMouseButtonLeft, 1)
	}
	time.Sleep(1 * time.Second)
	t.Logf("真实点击后 disabled=%v active=%s", continueDisabled(f), activeTag(f))

	// 2) native setter 写值（React 受控组件标准的合法做法）
	f.evalBool(`((sel, v) => {
		const els = [...document.querySelectorAll(sel)];
		const el = els.find(e => e.offsetWidth) || els[0];
		if (!el) return false;
		const setter = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value').set;
		setter.call(el, '');
		el.dispatchEvent(new InputEvent('input', {bubbles: true, data: '', inputType: 'deleteContentBackward'}));
		setter.call(el, v);
		el.dispatchEvent(new InputEvent('input', {bubbles: true, data: v, inputType: 'insertText'}));
		el.dispatchEvent(new Event('change', {bubbles: true}));
		return true;
	})(` + jsArg(emailInputSel) + `, ` + jsArg(in.Email) + `)`)
	time.Sleep(1200 * time.Millisecond)
	t.Logf("写值后 value=%q disabled=%v", readInputValue(f, emailInputSel), continueDisabled(f))

	// 3) 再真实点击一次输入框（模拟用户确认）
	if pos != nil {
		_ = page.Mouse.MoveLinear(proto.NewPoint(pos[0]+3, pos[1]+2), 4)
		time.Sleep(80 * time.Millisecond)
		_ = page.Mouse.Down(proto.InputMouseButtonLeft, 1)
		_ = page.Mouse.Up(proto.InputMouseButtonLeft, 1)
	}
	time.Sleep(1200 * time.Millisecond)
	t.Logf("二次点击后 value=%q disabled=%v", readInputValue(f, emailInputSel), continueDisabled(f))

	// 4) 点继续
	t.Logf("点继续=%v", clickButtonInFrame(f, "Continue|继续", true))
	for i := 0; i < 20; i++ {
		time.Sleep(1 * time.Second)
		if cf := museFrame(page); cf != nil && cf.evalBool(codeJS) {
			t.Logf(">>> 进入验证码页（%ds）", i+1)
			txt := frameBodyText(cf)
			if len(txt) > 400 {
				txt = txt[:400]
			}
			t.Logf("验证码页文本: %s", txt)
			return
		}
	}
	t.Log("没进验证码页")
	if out, e := f.eval(`() => {
		const err = [...document.querySelectorAll('[role="alert"],[class*="error"],[class*="Error"]')]
			.map(e => (e.innerText||'').trim()).filter(Boolean).join(' | ');
		return 'errors=' + err;
	}`); e == nil {
		t.Logf("%s", out.Str())
	}
}

// elementCenter 返回元素在顶层页坐标系里的中心点。
func elementCenter(page *rod.Page, f *frameRef, sel string) []float64 {
	v, err := f.eval(`((sel) => {
		const els = [...document.querySelectorAll(sel)];
		const el = els.find(e => e.offsetWidth) || els[0];
		if (!el) return null;
		el.scrollIntoView({block: 'center'});
		const r = el.getBoundingClientRect();
		return [r.x + r.width/2, r.y + r.height/2];
	})(` + jsArg(sel) + `)`)
	if err != nil {
		return nil
	}
	arr := v.Arr()
	if len(arr) != 2 {
		return nil
	}
	off, _ := page.Eval(`() => {
		const fr = [...document.querySelectorAll('iframe')].find(f => (f.src||'').includes('/service/'));
		if (!fr) return [0, 0];
		const r = fr.getBoundingClientRect();
		return [r.x, r.y];
	}`)
	o := off.Value.Arr()
	if len(o) != 2 {
		return []float64{arr[0].Num(), arr[1].Num()}
	}
	return []float64{arr[0].Num() + o[0].Num(), arr[1].Num() + o[1].Num()}
}
