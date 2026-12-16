package musereg

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-rod/rod/lib/proto"
)

// TestDiagGate 临时诊断：打开 Shifter 代理页，dump 顶层 DOM 与帧树，
// 用于定位验证框（是否在 iframe 内、标题是否 h1/h2/h3）。
func TestDiagGate(t *testing.T) {
	if os.Getenv("MUSE_DIAG") == "" {
		t.Skip("设置 MUSE_DIAG=1 才运行")
	}
	in := Input{Country: "hk", Email: "diag", Log: func(f string, a ...any) {
		fmt.Printf("[log] "+f+"\n", a...)
	}}
	bundle, cleanup, err := launchRodBrowser(in)
	if err != nil {
		t.Fatalf("启动浏览器失败: %v", err)
	}
	defer cleanup()
	_ = context.Background()
	page := bundle.Page
	gotoURL(page, buildURL(targetSite, "hk"), 90*time.Second)
	time.Sleep(25 * time.Second)

	dump := func(label string) {
		body := bodyText(page)
		if len(body) > 1200 {
			body = body[:1200]
		}
		t.Logf("=== %s 顶层 body ===\n%s", label, body)
		tree, terr := (&proto.PageGetFrameTree{}).Call(page)
		if terr == nil && tree != nil && tree.FrameTree != nil {
			var walk func(*proto.PageFrameTree, int)
			walk = func(tr *proto.PageFrameTree, d int) {
				if tr == nil || tr.Frame == nil {
					return
				}
				t.Logf("frame[%d] id=%s url=%s", d, tr.Frame.ID, tr.Frame.URL)
				for _, c := range tr.ChildFrames {
					walk(c, d+1)
				}
			}
			walk(tree.FrameTree, 0)
		}
		// 顶层 checkbox 统计
		if res, e := page.Eval(`() => {
			const out = [];
			for (const el of document.querySelectorAll('input[type="checkbox"],[role="checkbox"],iframe')) {
				const r = el.getBoundingClientRect();
				out.push(el.tagName + '|' + (el.getAttribute('type')||el.getAttribute('role')||el.getAttribute('src')||'') + '|' + Math.round(r.x)+','+Math.round(r.y)+' '+Math.round(r.width)+'x'+Math.round(r.height));
			}
			return out.join('\n');
		}`); e == nil {
			t.Logf("=== 顶层 checkbox/iframe ===\n%s", res.Value.Str())
		}
		// 标题候选元素（含 h1/h2/h3）
		if res, e := page.Eval(`() => {
			const wanted = ["One quick check", "Verify you're human", "确认你是真人"];
			const norm = s => (s||'').replace(/[\u2018\u2019]/g,"'").replace(/\s+/g,' ').trim();
			const out = [];
			for (const el of document.querySelectorAll('*')) {
				if (el.childElementCount) continue;
				const tx = norm(el.innerText);
				if (!tx) continue;
				if (wanted.some(w => tx.includes(w))) {
					const r = el.getBoundingClientRect();
					out.push(el.tagName+'#'+(el.id||'')+'.'+(el.className||'')+' text='+JSON.stringify(tx)+' rect='+Math.round(r.x)+','+Math.round(r.y)+' '+Math.round(r.width)+'x'+Math.round(r.height));
				}
			}
			return out.join('\n');
		}`); e == nil {
			t.Logf("=== 验证文案元素 ===\n%s", res.Value.Str())
		}
		t.Logf("modalVisible=%v findCaptchaRect=%+v", modalVisible(page), findCaptchaRect(page))
		// 每个 muse frame 的文本
		for _, f := range museFrames(page) {
			txt := frameBodyText(&f)
			if len(txt) > 400 {
				txt = txt[:400]
			}
			t.Logf("muse frame %s text=%q", f.URL, strings.TrimSpace(txt))
		}
	}

	dump("25s")

	// 尝试 indiscriminate 点击：找所有可点元素坐标
	if png, perr := page.Screenshot(true, &screenshotPng); perr == nil {
		path := os.Getenv("MUSE_DIAG_SHOT")
		if path == "" {
			path = `C:\Users\Administrator\.pi-desktop\scratch\ab1a7179-7abf-47f5-b4a3-c4f503384cba\diag1.png`
		}
		_ = os.WriteFile(path, png, 0o644)
		t.Logf("截图写入 %s (%d 字节)", path, len(png))
	}
}
