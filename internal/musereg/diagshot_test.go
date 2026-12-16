package musereg

import (
	"os"
	"testing"
	"time"

	"github.com/go-rod/rod"
)

// TestDiagShotHang 测试在这个页面（很多 iframe）上调 Page.captureScreenshot 会不会挂。
func TestDiagShotHang(t *testing.T) {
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

	done := make(chan struct{})
	go func() {
		defer close(done)
		start := time.Now()
		png, err := page.Screenshot(false, &screenshotPng)
		t.Logf("screenshot returned after %v len=%d err=%v", time.Since(start), len(png), err)
	}()
	select {
	case <-done:
		t.Logf("screenshot completed")
	case <-time.After(30 * time.Second):
		t.Logf("screenshot HUNG for 30s")
	}
}
