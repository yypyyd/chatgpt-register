package musereg

import (
	"encoding/json"
	"fmt"
	"github.com/go-rod/rod"
	"net/http"
	"os"
	"testing"
	"time"
)

// TestDiagLive6 dump 资料页的 input/select 属性。
func TestDiagLive6(t *testing.T) {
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
		frames := museFrames(pp)
		for _, f := range frames {
			expr := `() => JSON.stringify([...document.querySelectorAll('input,select,button')].map(e => ({
				tag: e.tagName, type: e.type||'', name: e.name||'', id: e.id||'',
				aria: e.getAttribute('aria-label')||'', ph: e.placeholder||'',
				role: e.getAttribute('role')||'', txt: (e.innerText||'').trim().slice(0,30),
				vis: !!(e.offsetWidth||e.offsetHeight||e.getClientRects().length)
			})), null, 1)`
			v, err := f.eval(expr)
			if err != nil {
				t.Logf("page %d eval err: %v", i, err)
				continue
			}
			fmt.Println(v.Str())
		}
	}
}
