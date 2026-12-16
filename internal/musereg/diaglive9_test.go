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

// TestDiagLive9 dump 当前所有 frame 的 URL 与文本片段，用于落地卡住时看现场。
func TestDiagLive9(t *testing.T) {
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
	_ = json.NewDecoder(resp.Body).Decode(&ver)
	b := rod.New().NoDefaultDevice().ControlURL(ver.WS)
	if err := b.Connect(); err != nil {
		t.Fatalf("connect: %v", err)
	}
	pages, _ := b.Pages()
	for i, p := range pages {
		pp := p.Timeout(15 * time.Second)
		fmt.Printf("== page %d url=%s\n", i, pp.MustInfo().URL)
		fs := museFrames(pp)
		for j := range fs {
			f := &fs[j]
			fmt.Printf("  frame url=%s\n", f.URL)
			txt := frameBodyText(f)
			if len(txt) > 400 {
				txt = txt[:400]
			}
			fmt.Printf("  text=%q\n", txt)
		}
	}
}
