package musereg

import (
	"os"
	"testing"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
)

// TestDiagLiveBrowser 用 browser 级 ws 列出 target 并逐个看。
func TestDiagLiveBrowser(t *testing.T) {
	if os.Getenv("MUSE_DIAG_PORT") == "" {
		t.Skip("set MUSE_DIAG_PORT（旧诊断：连本机 50280 调试端口）")
	}
	b := rod.New().NoDefaultDevice().ControlURL("ws://127.0.0.1:50280/devtools/browser/0177d1cd-39fe-4875-b5ec-a08ffc16858d")
	if err := b.Connect(); err != nil {
		t.Fatalf("connect: %v", err)
	}
	targets, err := proto.TargetGetTargets{}.Call(b)
	if err != nil {
		t.Fatalf("targets: %v", err)
	}
	for _, ti := range targets.TargetInfos {
		t.Logf("target type=%s title=%q url=%.200s id=%s", ti.Type, ti.Title, ti.URL, ti.TargetID)
	}
	pages, err := b.Pages()
	if err != nil {
		t.Fatalf("pages: %v", err)
	}
	t.Logf("pages=%d", len(pages))
	for i, p := range pages {
		pp := p.Timeout(10 * time.Second)
		txt, err := pp.Eval(`() => document.body ? document.body.innerText.slice(0,500) : "<nobody>"`)
		if err != nil {
			t.Logf("page %d eval err: %v", i, err)
			continue
		}
		t.Logf("page %d text: %.500s", i, txt.Value.Str())
	}
}
