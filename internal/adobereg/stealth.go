package adobereg

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"chatgpt-register/internal/proxyutil"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
)

// 为什么要有这个文件：Adobe 建号跑的是 Arkose（FunCaptcha）。Arkose 是按风险分决定
// “出不出题”的——分低就直接放行（会话带 sup=1，或校验框空转十秒后自己完成），分高才
// 弹谜题。而本项目实测真出题时 2Captcha/YesCaptcha 基本解不开，所以把注册做成功的关键
// 不是去解题，而是让这台无头 Chrome 看起来像一台普通真人 Chrome，从而让 Arkose 更倾向
// 于不出题。
//
// Arkose 风险分里权重最高的几个信号：navigator.webdriver、UA 品牌里有没有 "Google
// Chrome"、WebRTC 会不会泄露代理背后的真实 IP、浏览器时区/定位和出口 IP 是否一致、
// 以及 CDP 连接留下的 $cdc_ 痕迹。本文件把这些逐一对齐（和已验证可用的 gmailreg 反
// 检测同一套做法）。原则是“最小篡改”：只补齐真实 Chrome 本就有、而无头/自动化缺失的
// 东西，不乱改 WebGL/硬件参数——过度伪装反而会被 Arkose 的 nativeTampering 检测到。

var chromeVerRe = regexp.MustCompile(`Chrome/((\d+)\.[\d.]+)`)

// adobeStealthJS 在每个文档的站点脚本之前执行（EvalOnNewDocument 保证早于 Arkose SDK）。
// 它同时承担两件事：①保留 Arkose 的消息 id / blob 捕获（arkoseInfo 和 blob 回写依赖
// window.__adobeArkId / window.__arkBlob）；②补齐真实 Chrome 的特征、抹掉自动化痕迹。
const adobeStealthJS = `
// —— Arkose 捕获（原 adobeArkoseIDScript 的逻辑，保留）——
window.__adobeArkId = ''; window.__arkBlob = '';
window.addEventListener('message', function (e) {
  try {
    var d = (typeof e.data === 'string') ? JSON.parse(e.data) : e.data;
    if (d && d.id && d.message) { window.__adobeArkId = d.id; }
  } catch (_) {}
}, true);

// —— 反检测 ——
(function () {
  try {
    // navigator.webdriver 是自动化最硬的信号。启动参数
    // --disable-blink-features=AutomationControlled 已把它置 false，这里再兜一层，
    // 兼容个别版本仍返回 true 的情况。
    if (navigator.webdriver) {
      Object.defineProperty(Navigator.prototype, 'webdriver', { get: function () { return false; }, configurable: true });
    }
  } catch (_) {}
  try {
    // CDP 连接会往 document 上挂 $cdc_ / $wdc_ / $chrome_ 标记。
    var names = Object.getOwnPropertyNames(document);
    for (var i = 0; i < names.length; i++) {
      var p = names[i];
      if (p.indexOf('$cdc_') === 0 || p.indexOf('$wdc_') === 0 || p.indexOf('$chrome_') === 0) {
        try { delete document[p]; } catch (_) {}
      }
    }
  } catch (_) {}
  try {
    // 真实 Chrome 有 window.chrome.app；无头/自动化常缺。
    if (window.chrome && !window.chrome.app) {
      window.chrome.app = {
        isInstalled: false,
        InstallState: { DISABLED: 'disabled', INSTALLED: 'installed', NOT_INSTALLED: 'not_installed' },
        RunningState: { CANNOT_RUN: 'cannot_run', READY_TO_RUN: 'ready_to_run', RUNNING: 'running' }
      };
    }
  } catch (_) {}
  try {
    // Notification.permission 与 permissions.query 自洽（自动化下两者常不一致）。
    if (window.navigator.permissions && window.navigator.permissions.query) {
      var orig = window.navigator.permissions.query.bind(window.navigator.permissions);
      window.navigator.permissions.query = function (p) {
        if (p && p.name === 'notifications') { return Promise.resolve({ state: Notification.permission }); }
        return orig(p);
      };
    }
  } catch (_) {}
})();
`

// egressGeo 出口 IP 的地理信息，用于把浏览器时区/定位/语言对齐到代理所在地。
type egressGeo struct {
	CountryCode string
	City        string
	Timezone    string
	Lat, Lon    float64
	Query       string
}

// lookupEgressGeo 经代理出口查 ip-api，拿到国家/时区/经纬度，用来对齐浏览器指纹。
// 失败返回 nil（不阻断注册，顶多少做一层地理对齐）。
func lookupEgressGeo(ctx context.Context, proxy string) *egressGeo {
	transport := &http.Transport{}
	if strings.TrimSpace(proxy) != "" {
		pu, err := url.Parse(proxyutil.Normalize(proxy))
		if err != nil {
			return nil
		}
		transport.Proxy = http.ProxyURL(pu)
	}
	client := &http.Client{Timeout: 12 * time.Second, Transport: transport}
	defer client.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		"http://ip-api.com/json/?fields=status,countryCode,city,timezone,lat,lon,query", nil)
	if err != nil {
		return nil
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	var g struct {
		Status      string  `json:"status"`
		CountryCode string  `json:"countryCode"`
		City        string  `json:"city"`
		Timezone    string  `json:"timezone"`
		Lat         float64 `json:"lat"`
		Lon         float64 `json:"lon"`
		Query       string  `json:"query"`
	}
	if json.Unmarshal(body, &g) != nil || g.Status != "success" {
		return nil
	}
	return &egressGeo{CountryCode: g.CountryCode, City: g.City, Timezone: g.Timezone, Lat: g.Lat, Lon: g.Lon, Query: g.Query}
}

// applyAdobeStealth 在导航前把页面伪装成普通真人 Chrome：注入反检测脚本、补齐 UA 品牌、
// 对齐视口/时区/定位/语言到代理所在地。geo 为 nil 时跳过地理对齐（如查询失败或救回流程）。
func applyAdobeStealth(page *rod.Page, browser *rod.Browser, geo *egressGeo, in Input) {
	if _, e := page.EvalOnNewDocument(adobeStealthJS); e != nil {
		in.logf("注入反检测脚本失败（继续）: %v", e)
	}

	_ = (proto.EmulationSetDeviceMetricsOverride{
		Width: 1366, Height: 768, DeviceScaleFactor: 1, Mobile: false,
	}).Call(page)

	// UA：去 Headless 标记，并补上 "Google Chrome" 品牌——否则 navigator.userAgentData
	// .brands 只有 Chromium，等于自报“我不是官方 Chrome（多半是自动化）”。
	ua, major, full := adobeChromeUA(browser)
	lang := "en-US,en;q=0.9"
	if geo != nil {
		if l := acceptLangForCountry(geo.CountryCode); l != "" {
			lang = l
		}
	}
	_ = (proto.EmulationSetUserAgentOverride{
		UserAgent:      ua,
		AcceptLanguage: lang, // 同时决定 navigator.language / navigator.languages
		Platform:       platformForUA(ua),
		UserAgentMetadata: &proto.EmulationUserAgentMetadata{
			Brands: []*proto.EmulationUserAgentBrandVersion{
				{Brand: "Chromium", Version: major},
				{Brand: "Google Chrome", Version: major},
				{Brand: "Not;A=Brand", Version: "24"},
			},
			FullVersionList: []*proto.EmulationUserAgentBrandVersion{
				{Brand: "Chromium", Version: full},
				{Brand: "Google Chrome", Version: full},
				{Brand: "Not;A=Brand", Version: "24.0.0.0"},
			},
			Platform:        platformLabel(ua),
			PlatformVersion: "15.0.0",
			Architecture:    "x86",
			Bitness:         "64",
			Mobile:          false,
		},
	}).Call(page)

	// 时区 + 定位对齐代理出口，避免“IP 在 A、时区却在 B”这种一眼假的矛盾。
	if geo != nil {
		if geo.Timezone != "" {
			_ = (proto.EmulationSetTimezoneOverride{TimezoneID: geo.Timezone}).Call(page)
		}
		_ = (proto.EmulationSetGeolocationOverride{
			Latitude: f64p(geo.Lat), Longitude: f64p(geo.Lon), Accuracy: f64p(90),
		}).Call(page)
	}
}

// adobeChromeUA 取真实 Chrome 版本并去掉 Headless 标记，返回 UA、主版本号、完整版本号。
func adobeChromeUA(browser *rod.Browser) (ua, major, full string) {
	major, full = "128", "128.0.6613.138"
	if ver, err := (proto.BrowserGetVersion{}).Call(browser); err == nil {
		ua = cleanUserAgent(ver.UserAgent)
		if m := chromeVerRe.FindStringSubmatch(ua); m != nil {
			full, major = m[1], m[2]
		}
	}
	if ua == "" {
		ua = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/" + major + ".0.0.0 Safari/537.36"
	}
	return ua, major, full
}

// platformLabel 返回 UA-CH 高熵 platform（"Windows"/"macOS"/"Linux"），与 UA 自洽。
func platformLabel(ua string) string {
	switch {
	case strings.Contains(ua, "Windows"):
		return "Windows"
	case strings.Contains(ua, "Macintosh"):
		return "macOS"
	default:
		return "Linux"
	}
}

// acceptLangForCountry 按出口国家给出 Accept-Language（英文优先、始终含 en 回退）。
// 让 navigator.languages 与出口地一致，避免“IP 在德国、浏览器却只认 en-US”的矛盾。
func acceptLangForCountry(cc string) string {
	switch strings.ToUpper(strings.TrimSpace(cc)) {
	case "GB", "UK":
		return "en-GB,en;q=0.9"
	case "CA":
		return "en-CA,en;q=0.9,fr-CA;q=0.8"
	case "AU":
		return "en-AU,en;q=0.9"
	case "SG":
		return "en-SG,en;q=0.9"
	case "IN":
		return "en-IN,en;q=0.9"
	case "DE":
		return "de-DE,de;q=0.9,en;q=0.8"
	case "FR":
		return "fr-FR,fr;q=0.9,en;q=0.8"
	case "NL":
		return "nl-NL,nl;q=0.9,en;q=0.8"
	case "JP":
		return "ja-JP,ja;q=0.9,en;q=0.8"
	case "HK":
		return "zh-HK,zh;q=0.9,en;q=0.8"
	default: // US 及其它英文/未知地区
		return "en-US,en;q=0.9"
	}
}

var adobeCDCPatchOnce sync.Once

// patchAdobeChromeCDC 在 Adobe 专用 Chromium 的二进制里把 "cdc_" 标记替换掉
// （undetected-chromedriver 原理）：Google/Arkose 会用 document.$cdc_* 检测 CDP 连接。
// 每个进程只做一次。
//
// 注意这是“锦上添花”：真正的防线是 adobeStealthJS 在每个文档加载前就删掉 $cdc_ 属性，
// 对 JS 侧检测已经足够。二进制 patch 只在没有任何 Adobe Chrome 在跑时才能成功（Chrome
// 会把 chrome.dll 映射进内存、锁住文件）；并发启动时锁不住很正常，所以失败一律静默。
func patchAdobeChromeCDC(in Input) {
	adobeCDCPatchOnce.Do(func() {
		bin, err := adobeChromiumBin()
		if err != nil || strings.TrimSpace(bin) == "" {
			return
		}
		// 失败（多为文件被占用）不记日志、不影响注册：运行时的 JS 清理已经覆盖。
		_ = patchCDCMarkers(bin)
	})
}

// patchCDCMarkers 把二进制里的 "cdc_" 替换成等长的无害字符串。Windows 上该标记在
// chrome.dll 里（不在 chrome.exe）。文件被占用时跳过（返回 nil，交给运行时 JS 兜底）。
func patchCDCMarkers(binPath string) error {
	marker := []byte("cdc_")
	replacement := []byte("apc_")
	targets := []string{binPath}
	if dll := filepath.Join(filepath.Dir(binPath), "chrome.dll"); fileExists(dll) {
		targets = append(targets, dll)
	}
	for _, t := range targets {
		data, err := os.ReadFile(t)
		if err != nil || !bytes.Contains(data, marker) {
			continue
		}
		_ = os.WriteFile(t, bytes.ReplaceAll(data, marker, replacement), 0o755)
	}
	return nil
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func f64p(v float64) *float64 { return &v }

// ctxSleep 等一段时间，ctx 取消时立刻返回。
func ctxSleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// humanBeforeArkose 在提交“创建账号”（会触发 Arkose）之前做一点真人交互：鼠标漂移几下、
// 停顿两三秒。Arkose 会把“在页面上停留多久、有没有真实鼠标活动”计入风险分；原来填完表
// 单 3 秒内就提交，太机械。
func humanBeforeArkose(ctx context.Context, page *rod.Page) {
	moves := 2 + ri(3) // 2~4 次
	for i := 0; i < moves; i++ {
		if ctx.Err() != nil {
			return
		}
		x := float64(140 + ri(1000))
		y := float64(140 + ri(520))
		_ = rod.Try(func() { _ = page.Mouse.MoveLinear(proto.NewPoint(x, y), 8+ri(12)) })
		ctxSleep(ctx, time.Duration(180+ri(420))*time.Millisecond)
	}
	ctxSleep(ctx, time.Duration(1500+ri(2500))*time.Millisecond)
}

// traceFingerprint 在跟踪模式下打印当前页面的关键指纹，用来核对反检测是否生效
// （webdriver 是否为 false、品牌里有没有 Google Chrome、WebGL 是否还是 SwiftShader、
// 时区/语言有没有对齐）。仅诊断用，生产环境 Trace 为空时是空操作。
func traceFingerprint(page *rod.Page, in Input) {
	if in.Trace == nil {
		return
	}
	p, cancel := withTimeout(page, 8*time.Second)
	defer cancel()
	res, err := p.Eval(`() => {
		const gl = (() => {
			try {
				const c = document.createElement('canvas').getContext('webgl');
				const d = c.getExtension('WEBGL_debug_renderer_info');
				return c.getParameter(d.UNMASKED_RENDERER_WEBGL);
			} catch (e) { return 'err:' + e.message; }
		})();
		const brands = (navigator.userAgentData && navigator.userAgentData.brands || []).map(b => b.brand).join(',');
		return JSON.stringify({
			webdriver: navigator.webdriver,
			brands: brands,
			lang: navigator.language,
			langs: (navigator.languages || []).join(','),
			tz: Intl.DateTimeFormat().resolvedOptions().timeZone,
			webgl: gl,
			plugins: navigator.plugins.length,
			chromeApp: !!(window.chrome && window.chrome.app),
			hc: navigator.hardwareConcurrency,
			dm: navigator.deviceMemory
		});
	}`)
	if err == nil {
		in.tracef("fp   %s", res.Value.Str())
	}
}
