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
)

// TestDiagLive13 dump 资料页的按钮/输入框/select 状态与可能的报错文案。
func TestDiagLive13(t *testing.T) {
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
	for _, p := range pages {
		pp := p.Timeout(10 * time.Second)
		fs := museFrames(pp)
		for j := range fs {
			f := &fs[j]
			fmt.Printf("FRAME %s\n", f.URL)
			expr := `() => JSON.stringify({
				bodyLen: document.body ? document.body.innerText.length : -1,
				buttons: [...document.querySelectorAll('button')].map(e => ({t:(e.innerText||'').trim().slice(0,30), d:e.disabled, v:!!(e.offsetWidth||e.offsetHeight||e.getClientRects().length)})).slice(0,30),
				inputs: [...document.querySelectorAll('input')].map(e => ({a:e.getAttribute('aria-label'), p:e.placeholder, v:(e.value||'').slice(0,30)})).slice(0,20),
				selects: [...document.querySelectorAll('select')].map(e => ({a:e.getAttribute('aria-label'), v:e.value, n:e.options.length})).slice(0,10),
				errs: [...document.querySelectorAll('*')].filter(e => e.childElementCount===0 && /请检查|错误|失败|重试|无效|invalid|error/i.test(e.textContent||'')).map(e=>(e.textContent||'').trim().slice(0,120)).slice(0,10)
			}, null, 1)`
			v, err := f.eval(expr)
			if err != nil {
				fmt.Printf("  eval err: %v\n", err)
				continue
			}
			s := v.Str()
			if len(s) > 3000 {
				s = s[:3000]
			}
			fmt.Println(strings.ReplaceAll(s, "\n", " "))
		}
	}
}
