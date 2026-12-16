package musereg

import (
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/go-rod/rod/lib/proto"
)

// TestDiagFrameEval 验证 frameRef.eval 是否真的能取到 frame 内文本，
// 并检查 museFrames 是否会误把追踪 iframe 当成业务帧。
func TestDiagFrameEval(t *testing.T) {
	if os.Getenv("MUSE_DIAG") == "" {
		t.Skip("设置 MUSE_DIAG=1 才运行")
	}
	in := Input{Country: "hk", Email: "diag", Log: func(f string, a ...any) {
		t.Logf("[log] "+f, a...)
	}}
	bundle, cleanup, err := launchRodBrowser(in)
	if err != nil {
		t.Fatalf("启动浏览器失败: %v", err)
	}
	page := bundle.Page
	gotoURL(page, buildURL(targetSite, "hk"), 90*time.Second)

	// 逐秒观察 60 秒，记录每一层的文本变化，判断到底卡在哪一步。
	for i := 0; i < 60; i++ {
		time.Sleep(1 * time.Second)
		tree, _ := (&proto.PageGetFrameTree{}).Call(page)
		var lines []string
		if tree != nil && tree.FrameTree != nil {
			var walk func(*proto.PageFrameTree, int)
			walk = func(tr *proto.PageFrameTree, d int) {
				if tr == nil || tr.Frame == nil {
					return
				}
				f := frameRef{ID: tr.Frame.ID, URL: tr.Frame.URL, page: page}
				txt := frameBodyText(&f)
				if len(txt) > 120 {
					txt = txt[:120]
				}
				lines = append(lines, fmt.Sprintf("d%d %s => %q", d, shortURL(tr.Frame.URL), txt))
				for _, c := range tr.ChildFrames {
					walk(c, d+1)
				}
			}
			walk(tree.FrameTree, 0)
		}
		t.Logf("t=%02ds frames=%d", i, len(lines))
		for _, l := range lines {
			t.Logf("   %s", l)
		}
	}
	_ = cleanup
}

func shortURL(u string) string {
	if len(u) > 90 {
		return u[:90] + "…"
	}
	return u
}
