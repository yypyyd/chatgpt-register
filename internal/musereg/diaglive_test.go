package musereg

import (
	"os"
	"testing"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
)

// TestDiagLivePage 连上正在运行的浏览器，看页面现在是什么状态。
func TestDiagLivePage(t *testing.T) {
	if testing.Short() || os.Getenv("MUSE_DIAG_PORT") == "" {
		t.Skip("set MUSE_DIAG_PORT（旧诊断：连本机 50280 调试端口）")
	}
	b := rod.New().NoDefaultDevice().ControlURL("ws://127.0.0.1:50280/devtools/page/27300632D2FD7620D254E92CFF77BBEB")
	if err := b.Connect(); err != nil {
		t.Fatalf("connect: %v", err)
	}
	page := b.MustPage()
	page = page.Timeout(15 * time.Second)
	text, err := page.Eval(`() => document.body.innerText.slice(0, 2000)`)
	if err != nil {
		t.Logf("eval err: %v", err)
	} else {
		t.Logf("TOP TEXT: %s", text.Value.Str())
	}
	// 看 frame tree
	tree, _ := (&proto.PageGetFrameTree{}).Call(page)
	if tree != nil && tree.FrameTree != nil {
		var walk func(f *proto.PageFrameTree, d int)
		walk = func(f *proto.PageFrameTree, d int) {
			t.Logf("frame depth=%d url=%.200s", d, f.Frame.URL)
			for _, c := range f.ChildFrames {
				walk(c, d+1)
			}
		}
		walk(tree.FrameTree, 0)
	}
}
