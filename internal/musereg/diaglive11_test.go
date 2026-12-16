package musereg

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
)

// TestDiagLive11 连续 dump frame 树（每 2 秒），用于看 Confirm（资料）后 iframe 跳到哪里。
func TestDiagLive11(t *testing.T) {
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
	secs := 300
	if v := os.Getenv("MUSE_DIAG_SECS"); v != "" {
		fmt.Sscanf(v, "%d", &secs)
	}
	last := ""
	start := time.Now()
	for time.Since(start) < time.Duration(secs)*time.Second {
		pages, _ := b.Pages()
		for _, p := range pages {
			pp := p.Timeout(5 * time.Second)
			tree, err := (&proto.PageGetFrameTree{}).Call(pp)
			if err != nil || tree == nil || tree.FrameTree == nil {
				continue
			}
			var urls []string
			var walk func(*proto.PageFrameTree)
			walk = func(x *proto.PageFrameTree) {
				u := x.Frame.URL
				if len(u) > 160 {
					u = u[:160]
				}
				urls = append(urls, u)
				for _, c := range x.ChildFrames {
					walk(c)
				}
			}
			walk(tree.FrameTree)
			cur := strings.Join(urls, " | ")
			if cur != last {
				last = cur
				fmt.Printf("[%s] %s\n", time.Now().Format("15:04:05"), cur)
			}
		}
		time.Sleep(2 * time.Second)
	}
}
