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

// TestDiagLive7 dump 资料页 select 的 option value/text。
func TestDiagLive7(t *testing.T) {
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
		frames := museFrames(pp)
		for _, f := range frames {
			expr := `() => JSON.stringify([...document.querySelectorAll('select')].map(s => ({
				aria: s.getAttribute('aria-label')||'',
				value: s.value,
				opts: [...s.options].slice(0, 5).map(o => ({v: o.value, t: o.textContent.trim()})),
				n: s.options.length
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
