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

// TestDiagLive8 dump 资料页 select 周边 DOM 结构。
func TestDiagLive8(t *testing.T) {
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
		pp := p.Timeout(15 * time.Second)
		for _, f := range museFrames(pp) {
			expr := `() => JSON.stringify([...document.querySelectorAll('select')].map(s => ({
				id: s.id, name: s.name, aria: s.getAttribute('aria-label'), labelledby: s.getAttribute('aria-labelledby'),
				style: (s.getAttribute('style')||'').slice(0,200), cls: (s.className||'').slice(0,120),
				prev: s.previousElementSibling ? s.previousElementSibling.outerHTML.slice(0,300) : null,
				parentTag: s.parentElement ? s.parentElement.tagName : null,
				value: s.value, n: s.options.length,
				opts: [...s.options].slice(0, 4).map(o => ({v: o.value, t: o.textContent.trim()})),
			})), null, 1)`
			v, err := f.eval(expr)
			if err != nil {
				t.Logf("eval err: %v", err)
				continue
			}
			fmt.Println(v.Str())
		}
	}
}
