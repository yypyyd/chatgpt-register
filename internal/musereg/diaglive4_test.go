package musereg

import (
	"os"
	"testing"
	"time"

	"github.com/go-rod/rod"
)

// TestDiagLiveMuseFrame 看 muse frame 现在的内容。
func TestDiagLiveMuseFrame(t *testing.T) {
	if os.Getenv("MUSE_DIAG_PORT") == "" {
		t.Skip("set MUSE_DIAG_PORT（旧诊断：连本机 50280 调试端口）")
	}
	b := rod.New().NoDefaultDevice().ControlURL("ws://127.0.0.1:50280/devtools/browser/0177d1cd-39fe-4875-b5ec-a08ffc16858d")
	if err := b.Connect(); err != nil {
		t.Fatalf("connect: %v", err)
	}
	pages, _ := b.Pages()
	if len(pages) < 2 {
		t.Fatalf("pages=%d", len(pages))
	}
	page := pages[1].Timeout(20 * time.Second)
	frames := museFrames(page)
	t.Logf("muse frames=%d", len(frames))
	for i, f := range frames {
		txt := frameBodyText(&f)
		t.Logf("frame %d url=%.150s text=%.600s", i, f.URL, txt)
	}

}
