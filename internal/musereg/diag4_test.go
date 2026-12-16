package musereg

import (
	"fmt"
	"os"
	"testing"
	"time"
)

// TestDiagCaptcha 在验证弹窗出现时，直接调用 findCaptchaRect 看它的原始返回值。
func TestDiagCaptcha(t *testing.T) {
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

	for i := 0; i < 40; i++ {
		time.Sleep(1 * time.Second)
		mv := modalVisible(page)
		if i%5 == 0 || mv {
			body := bodyText(page)
			if len(body) > 200 {
				body = body[:200]
			}
			t.Logf("t=%ds modalVisible=%v body=%q", i, mv, body)
		}
		if mv {
			// 直接 eval 看原始返回值
			res, e := page.Eval(captchaRectJS, captchaTexts)
			if e != nil {
				t.Logf("Eval err: %v", e)
			} else {
				t.Logf("Eval value: nil=%v str=%q", res.Value.Nil(), res.Value.Str())
				b, _ := res.Value.MarshalJSON()
				t.Logf("Eval raw json: %s", string(b))
			}
			t.Logf("findCaptchaRect=%+v", findCaptchaRect(page))

			// 找 checkbox / 文案元素
			out, e2 := page.Eval(`() => {
				const out = [];
				for (const el of document.querySelectorAll('input[type="checkbox"],[role="checkbox"]')) {
					const r = el.getBoundingClientRect();
					out.push('CHK ' + JSON.stringify({x:r.x,y:r.y,w:r.width,h:r.height,vis:!!(el.offsetWidth||el.offsetHeight)}));
				}
				const norm = s => (s||'').replace(/\s+/g,' ').trim();
				for (const el of document.querySelectorAll('label,div,span,p,h1,h2,h3')) {
					if (el.childElementCount) continue;
					const tx = norm(el.innerText);
					if (tx.includes('One quick check') || tx.includes("Verify you're human")) {
						const r = el.getBoundingClientRect();
						out.push('TXT ' + el.tagName + ' ' + JSON.stringify(tx) + ' ' + JSON.stringify({x:r.x,y:r.y,w:r.width,h:r.height}));
					}
				}
				return out.join('\n');
			}`)
			if e2 == nil {
				t.Logf("captcha elems:\n%s", out.Value.Str())
			}
			break
		}
	}
	_ = fmt.Sprint()
}
