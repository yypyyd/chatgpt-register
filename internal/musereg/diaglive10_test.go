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

// TestDiagLive10 dump 顶层页 URL/文本 + 全部 frame 的 URL 与文本，用于 Confirm（资料）后卡住时看现场。
func TestDiagLive10(t *testing.T) {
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
	fmt.Printf("pages=%d\n", len(pages))
	for i, p := range pages {
		pp := p.Timeout(15 * time.Second)
		info, _ := pp.Info()
		fmt.Printf("== page %d url=%s\n", i, info.URL)
		bt := bodyText(pp)
		if len(bt) > 500 {
			bt = bt[:500]
		}
		fmt.Printf("  topbody=%q\n", bt)
		tree, err := (&proto.PageGetFrameTree{}).Call(pp)
		if err == nil && tree != nil && tree.FrameTree != nil {
			var walk func(*proto.PageFrameTree, int)
			walk = func(t *proto.PageFrameTree, d int) {
				u := t.Frame.URL
				if len(u) > 300 {
					u = u[:300]
				}
				fmt.Printf("  %s frame url=%s\n", strings.Repeat(" ", d), u)
				for _, c := range t.ChildFrames {
					walk(c, d+1)
				}
			}
			walk(tree.FrameTree, 0)
		}
		fs := museFrames(pp)
		for j := range fs {
			txt := frameBodyText(&fs[j])
			if len(txt) > 400 {
				txt = txt[:400]
			}
			fmt.Printf("  muse text=%q\n", txt)
		}
	}
}
