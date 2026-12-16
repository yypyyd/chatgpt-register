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

// TestDiagLive12 每 2 秒打印 muse frame 的 URL + 文本，用于看 Confirm（资料）后页面文案。
func TestDiagLive12(t *testing.T) {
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
	secs := 120
	if v := os.Getenv("MUSE_DIAG_SECS"); v != "" {
		fmt.Sscanf(v, "%d", &secs)
	}
	start := time.Now()
	last := ""
	for time.Since(start) < time.Duration(secs)*time.Second {
		pages, _ := b.Pages()
		for _, p := range pages {
			pp := p.Timeout(5 * time.Second)
			fs := museFrames(pp)
			for j := range fs {
				txt := frameBodyText(&fs[j])
				if len(txt) > 300 {
					txt = txt[:300]
				}
				cur := fs[j].URL + " || " + txt
				if cur != last {
					last = cur
					fmt.Printf("[%s] url=%s\n   text=%q\n", time.Now().Format("15:04:05"), fs[j].URL, txt)
				}
			}
		}
		time.Sleep(2 * time.Second)
	}
}
