package musereg

import (
	"os"
	"testing"
	"time"

	"github.com/go-rod/rod/lib/input"
	"github.com/go-rod/rod/lib/proto"
)

// TestDiagRealClick 用真实鼠标点击输入框（而不是 JS focus），再真实按键输入，
// 看「继续」按钮是否解除禁用。这是最贴近真人操作的方式。
func TestDiagRealClick(t *testing.T) {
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

	// 取输入框在 frame 内的坐标，换算成顶层页坐标
	rect, err := f.eval(`((sel) => {
		const els = [...document.querySelectorAll(sel)];
		const el = els.find(e => e.offsetWidth) || els[0];
		if (!el) return null;
		el.scrollIntoView({block: 'center'});
		const r = el.getBoundingClientRect();
		return {x: r.x + r.width/2, y: r.y + r.height/2, w: r.width, h: r.height};
	})(` + jsArg(emailInputSel) + `)`)
	if err != nil {
		t.Fatalf("取坐标失败: %v", err)
	}
	var pos struct {
		X, Y, W, H float64
	}
	_ = rect.Unmarshal(&pos)
	t.Logf("输入框 frame 内坐标: %.0f,%.0f (%.0fx%.0f)", pos.X, pos.Y, pos.W, pos.H)

	// 找到该 frame 相对顶层的偏移：Shifter 的 service iframe 从 (0,?) 开始
	off, _ := page.Eval(`() => {
		const fr = [...document.querySelectorAll('iframe')].find(f => (f.src||'').includes('/service/'));
		if (!fr) return {x: 0, y: 0};
		const r = fr.getBoundingClientRect();
		return {x: r.x, y: r.y};
	}`)
	var o struct{ X, Y float64 }
	_ = off.Value.Unmarshal(&o)
	t.Logf("iframe 偏移: %.0f,%.0f", o.X, o.Y)

	clickX, clickY := pos.X+o.X, pos.Y+o.Y
	// 真实鼠标点击
	_ = page.Mouse.MoveTo(proto.NewPoint(clickX-60, clickY-20))
	_ = page.Mouse.MoveLinear(proto.NewPoint(clickX, clickY), 8)
	time.Sleep(120 * time.Millisecond)
	_ = page.Mouse.Down(proto.InputMouseButtonLeft, 1)
	time.Sleep(70 * time.Millisecond)
	_ = page.Mouse.Up(proto.InputMouseButtonLeft, 1)
	time.Sleep(500 * time.Millisecond)

	// 检查焦点
	if v, e := f.eval(`((sel) => {
		const els = [...document.querySelectorAll(sel)];
		const el = els.find(e => e.offsetWidth) || els[0];
		return document.activeElement === el ? 'focused' : ('active=' + (document.activeElement ? document.activeElement.tagName : 'none'));
	})(` + jsArg(emailInputSel) + `)`); e == nil {
		t.Logf("焦点状态: %s", v.Str())
	}

	// 真实按键
	for _, ch := range in.Email {
		_ = page.Keyboard.Type(input.Key(ch))
		time.Sleep(25 * time.Millisecond)
	}
	time.Sleep(1500 * time.Millisecond)
	t.Logf("输入后 value=%q disabled=%v", readInputValue(f, emailInputSel), continueDisabled(f))

	// 再等一会看是否延迟更新
	for i := 0; i < 8; i++ {
		time.Sleep(1 * time.Second)
		if !continueDisabled(f) {
			t.Logf(">>> 按钮在 %ds 后可用了", i+1)
			break
		}
	}
	t.Logf("最终 disabled=%v", continueDisabled(f))

	// 若仍禁用，dump 按钮和表单的完整状态
	if v, e := f.eval(`() => {
		const form = document.querySelector('form');
		const btn = [...document.querySelectorAll('button')].find(b => (b.innerText||'').trim() === '继续');
		const inp = document.querySelector(` + jsArg(emailInputSel) + `);
		const out = [];
		out.push('form=' + (form ? 'yes' : 'no'));
		if (form) out.push('formCheckValidity=' + form.checkValidity() + ' isValid=' + (form.reportValidity ? form.checkValidity() : '?'));
		if (btn) {
			out.push('btn outerHTML=' + btn.outerHTML);
			out.push('btn.form=' + (btn.form ? 'yes' : 'no'));
			out.push('btn.type=' + btn.type);
		}
		if (inp) {
			out.push('inp required=' + inp.required + ' type=' + inp.type + ' name=' + inp.name + ' validity=' + JSON.stringify({
				v: inp.validity.valid, vm: inp.validity.valueMissing, tm: inp.validity.typeMismatch, pm: inp.validity.patternMismatch,
			}));
		}
		return out.join('\n');
	}`); e == nil {
		t.Logf("=== 表单状态 ===\n%s", v.Str())
	}
}
