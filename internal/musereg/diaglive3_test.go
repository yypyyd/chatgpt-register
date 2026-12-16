package musereg

import (
	"os"
	"testing"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
)

// TestDiagLiveFrames 看正在运行的 shifter 页面的 frame 内容。
func TestDiagLiveFrames(t *testing.T) {
	if os.Getenv("MUSE_DIAG_PORT") == "" {
		t.Skip("set MUSE_DIAG_PORT（旧诊断：连本机 50280 调试端口）")
	}
	b := rod.New().NoDefaultDevice().ControlURL("ws://127.0.0.1:50280/devtools/browser/0177d1cd-39fe-4875-b5ec-a08ffc16858d")
	if err := b.Connect(); err != nil {
		t.Fatalf("connect: %v", err)
	}
	pages, _ := b.Pages()
	for i, p := range pages {
		pp := p.Timeout(15 * time.Second)
		txt, _ := pp.Eval(`() => document.title + " | " + (document.body ? document.body.innerText.slice(0,200) : "")`)
		t.Logf("page %d: %s", i, txt.Value.Str())
	}
	// 第二个 page 的 frame tree
	for i, p := range pages {
		pp := p.Timeout(15 * time.Second)
		tree, err := (&proto.PageGetFrameTree{}).Call(pp)
		if err != nil || tree == nil || tree.FrameTree == nil {
			continue
		}
		var walk func(f *proto.PageFrameTree, d int)
		walk = func(f *proto.PageFrameTree, d int) {
			t.Logf("page %d frame depth=%d id=%s url=%.200s", i, d, f.Frame.ID, f.Frame.URL)
			for _, c := range f.ChildFrames {
				walk(c, d+1)
			}
		}
		walk(tree.FrameTree, 0)
	}
}
