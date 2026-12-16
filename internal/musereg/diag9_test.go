package musereg

import (
	"os"
	"testing"
	"time"

	"github.com/go-rod/rod/lib/input"
)

// TestDiagButton 填邮箱后 dump 「继续」按钮的真实状态（disabled/aria-disabled/属性）。
func TestDiagButton(t *testing.T) {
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

	// 简单守门：只点验证，直到 muse 帧出现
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

	// 填邮箱
	if !focusInput(f, emailInputSel) {
		t.Fatal("focus 失败")
	}
	for _, ch := range in.Email {
		_ = page.Keyboard.Type(input.Key(ch))
		time.Sleep(15 * time.Millisecond)
	}
	time.Sleep(2 * time.Second)
	t.Logf("输入值=%q", readInputValue(f, emailInputSel))

	// 逐秒观察按钮状态
	for i := 0; i < 20; i++ {
		v, e := f.eval(`() => {
			const btns = [...document.querySelectorAll('button')].map(b => ({
				t: (b.innerText||'').trim().slice(0,20),
				d: b.disabled,
				ad: b.getAttribute('aria-disabled'),
				cls: (b.className||'').slice(0,60),
				w: Math.round(b.getBoundingClientRect().width),
			})).filter(x => x.w > 0);
			return JSON.stringify(btns);
		}`)
		if e != nil {
			t.Logf("eval 失败: %v", e)
		} else {
			t.Logf("t=%02ds %s", i, v.Str())
		}
		if i == 3 {
			// 第 4 秒点一次「继续」
			clicked := clickButtonInFrame(f, "Continue|继续", true)
			t.Logf("点了继续=%v", clicked)
		}
		time.Sleep(1 * time.Second)
		if cf := museFrame(page); cf != nil && cf.evalBool(codeJS) {
			t.Logf(">>> 已进入验证码页")
			break
		}
	}
}
