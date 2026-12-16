package musereg

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/go-rod/rod"
)

// TestDiagLive5 连到指定调试端口的浏览器，dump muse frame 文本（MUSE_DIAG_PORT 环境变量）。
func TestDiagLive5(t *testing.T) {
	port := os.Getenv("MUSE_DIAG_PORT")
	if port == "" {
		t.Skip("set MUSE_DIAG_PORT")
	}
	resp, err := http.Get("http://127.0.0.1:" + port + "/json/version")
	if err != nil {
		t.Fatalf("json/version: %v", err)
	}
	defer resp.Body.Close()
	var ver struct {
		WS string `json:"webSocketDebuggerUrl"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&ver); err != nil {
		t.Fatalf("decode: %v", err)
	}
	fmt.Println("ws:", ver.WS)
	b := rod.New().NoDefaultDevice().ControlURL(ver.WS)
	if err := b.Connect(); err != nil {
		t.Fatalf("connect: %v", err)
	}
	pages, _ := b.Pages()
	t.Logf("pages=%d", len(pages))
	for i, p := range pages {
		pp := p.Timeout(15 * time.Second)
		title, _ := pp.Eval(`() => document.title`)
		t.Logf("page %d title=%s", i, title.Value.Str())
		frames := museFrames(pp)
		for j, f := range frames {
			txt := frameBodyText(&f)
			t.Logf("frame %d text=%.1200s", j, txt)
		}
	}
}
