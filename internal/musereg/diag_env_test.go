package musereg

import (
	"fmt"
	"os"
	"testing"
)

// TestDiagEnv 打印浏览器自动化可检测面（MUSE_DIAG=1 才跑）：
// navigator.webdriver / plugins / languages / 窗口尺寸 / UA。
// 用于评估 Meta「确认是真人」风控下的指纹像不像真人。
func TestDiagEnv(t *testing.T) {
	if os.Getenv("MUSE_DIAG") == "" {
		t.Skip("设置 MUSE_DIAG=1 才运行")
	}
	in := Input{Country: "hk", Email: "diag", Log: func(f string, a ...any) {
		fmt.Printf("[log] "+f+"\n", a...)
	}}
	bundle, cleanup, err := launchRodBrowser(in)
	if err != nil {
		t.Fatalf("启动浏览器失败: %v", err)
	}
	defer cleanup()
	page := bundle.Page
	v, err := page.Eval(`() => {
		const n = navigator;
		return {
			ua: n.userAgent,
			uaData: n.userAgentData ? {brands: n.userAgentData.brands, mobile: n.userAgentData.mobile, platform: n.userAgentData.platform} : null,
			webdriver: n.webdriver,
			languages: n.languages,
			platform: n.platform,
			plugins: n.plugins ? n.plugins.length : -1,
			mimeTypes: n.mimeTypes ? n.mimeTypes.length : -1,
			hardwareConcurrency: n.hardwareConcurrency,
			deviceMemory: n.deviceMemory,
			vendor: n.vendor,
			hasChrome: typeof window.chrome,
			chromeKeys: window.chrome ? Object.keys(window.chrome) : [],
			screen: [screen.width, screen.height, screen.availWidth, screen.availHeight],
			outer: [window.outerWidth, window.outerHeight],
			inner: [window.innerWidth, window.innerHeight],
			dpr: window.devicePixelRatio,
			timezone: Intl.DateTimeFormat().resolvedOptions().timeZone,
			webgl: (() => { try { const c = document.createElement('canvas').getContext('webgl'); return c ? c.getParameter(c.VENDOR) + ' / ' + c.getParameter(c.RENDERER) : 'none'; } catch (e) { return 'err'; } })(),
		};
	}`)
	if err != nil {
		t.Fatalf("eval: %v", err)
	}
	t.Logf("ENV: %s", v.Value.JSON("", ""))
}
