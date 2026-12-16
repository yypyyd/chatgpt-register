package musereg

import (
	"context"
	"fmt"
	"math/rand"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"chatgpt-register/internal/proxyutil"
	"chatgpt-register/internal/turnstilepatch"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/launcher"
	launcherflags "github.com/go-rod/rod/lib/launcher/flags"
	"github.com/go-rod/rod/lib/proto"
)

// pageBundle 是一次注册持有的浏览器现场，cleanup 负责全部清理。
type pageBundle struct {
	Page    *rod.Page
	Browser *rod.Browser
}

// acquireBrowser 优先接管比特浏览器（指纹 profile + CDP ws），失败回退 rod 自带 launcher。
// 返回的 pageBundle、profile id 与 cleanup 由调用方管理。
func acquireBrowser(ctx context.Context, in Input, bit *BitClient) (*pageBundle, string, func(), error) {
	if bit != nil {
		tag := time.Now().Format("0102150405") + "_" + strconv.Itoa(rand.Intn(1000))
		id, err := bit.CreateProfile(in.Country, tag, in.Proxy)
		if err == nil {
			ws, oerr := bit.Open(id)
			if oerr == nil {
				browser := rod.New().NoDefaultDevice().ControlURL(ws)
				if cerr := browser.Connect(); cerr == nil {
					page, perr := pickPage(browser)
					if perr == nil {
						logf(in, "已接管比特浏览器 profile %s（代理: %s）", id, proxyLabel(in.Proxy))
						cleanup := func() {
							_ = browser.Close()
							_ = bit.Close(id)
							_ = bit.Delete(id)
						}
						return &pageBundle{Page: page, Browser: browser}, id, cleanup, nil
					}
					_ = browser.Close()
					logf(in, "比特浏览器取页面失败: %v", perr)
				} else {
					logf(in, "比特浏览器连接失败: %v", cerr)
				}
			} else {
				logf(in, "比特浏览器开窗失败: %v", oerr)
			}
		} else {
			logf(in, "比特浏览器建 profile 失败: %v", err)
		}
	}

	bundle, cleanup, err := launchRodBrowser(in)
	if err != nil {
		return nil, "", func() {}, err
	}
	return bundle, "", cleanup, nil
}

// pickPage 取浏览器已有页面（比特浏览器开的是 about:blank），没有就新开一个。
func pickPage(browser *rod.Browser) (*rod.Page, error) {
	pages, err := browser.Pages()
	if err == nil && len(pages) > 0 {
		return pages[0], nil
	}
	return browser.Page(proto.TargetCreateTarget{URL: "about:blank"})
}

// proxyLabel 代理的日志展示（脱敏：只显示协议与主机，不打印账号密码）。
func proxyLabel(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "无"
	}
	u, err := url.Parse(proxyutil.Normalize(raw))
	if err != nil || u.Host == "" {
		return "已配置"
	}
	return u.Scheme + "://" + u.Host
}

// launchRodBrowser 用 rod launcher 起一个干净的 Chromium（回退路径，
// 与 leonardoreg/adobereg 一致：删自动化特征标志 + Turnstile 补丁扩展）。
func launchRodBrowser(in Input) (*pageBundle, func(), error) {
	l := launcher.New()
	// 优先用系统 Chrome：rod 自带的是 Chrome for Testing（旧版 128，且 UA-CH 品牌/
	// 组件与正式版 Chrome 不同），Meta 建号风控对指纹敏感。系统没有才回退自带内核。
	if bin := chromeBinary(); bin != "" {
		l = l.Bin(bin)
		logf(in, "使用系统 Chrome: %s", bin)
	}
	var bridge *proxyutil.AuthBridge
	for _, flag := range []string{
		"no-startup-window",
		"disable-features",
		"disable-dev-shm-usage",
		"disable-background-networking",
		"disable-background-timer-throttling",
		"disable-backgrounding-occluded-windows",
		"disable-breakpad",
		"disable-client-side-phishing-detection",
		"disable-component-extensions-with-background-pages",
		"disable-default-apps",
		"disable-hang-monitor",
		"disable-ipc-flooding-protection",
		"disable-prompt-on-repost",
		"disable-renderer-backgrounding",
		"disable-sync",
		"disable-site-isolation-trials",
		"enable-automation",
		"enable-features",
		"force-color-profile",
		"metrics-recording-only",
		"use-mock-keychain",
	} {
		l = l.Delete(launcherflags.Flag(flag))
	}
	if in.Headless {
		l = l.Set("headless", "new")
	} else {
		l = l.Headless(false)
	}
	l = l.
		Set("no-default-browser-check").
		Set("no-first-run").
		Set("disable-infobars").
		Set("disable-popup-blocking").
		Set("hide-crash-restore-bubble").
		// 固定英文界面：直连时 muse 会按浏览器语言渲染，中文页会让落地判定失配。
		Set("lang", "en-US").
		Set("accept-lang", "en-US,en").
		Set("disable-features", "PrivacySandboxSettings4")
	debugPort, derr := availableLoopbackPort()
	if derr != nil {
		return nil, func() {}, fmt.Errorf("分配调试端口失败: %w", derr)
	}
	l = l.Set("remote-debugging-port", strconv.Itoa(debugPort))

	patchDir, perr := turnstilepatch.Extract("muse-turnstilepatch-*")
	if perr != nil {
		logf(in, "释放 Turnstile 补丁扩展失败，回退无扩展模式: %v", perr)
		patchDir = ""
	} else {
		l = l.Set("disable-extensions-except", patchDir).Set("load-extension", patchDir)
	}
	removePatch := func() {
		if patchDir != "" {
			os.RemoveAll(patchDir)
		}
	}

	// 住宅代理：带账号密码时走本地认证桥（Chrome 命令行不支持带认证的代理）。
	if strings.TrimSpace(in.Proxy) != "" {
		server, user, pass, perr := proxyutil.Parse(in.Proxy)
		if perr != nil {
			removePatch()
			return nil, func() {}, fmt.Errorf("解析代理失败: %w", perr)
		}
		if user != "" || pass != "" {
			bridge, server, perr = proxyutil.StartAuthBridge(in.Proxy)
			if perr != nil {
				removePatch()
				return nil, func() {}, fmt.Errorf("启动认证代理桥失败: %w", perr)
			}
		}
		l = l.Set("proxy-server", server)
	}

	controlURL, lerr := l.Launch()
	if lerr != nil {
		removePatch()
		if bridge != nil {
			bridge.Close()
		}
		return nil, func() {}, fmt.Errorf("启动浏览器失败: %w", lerr)
	}
	browser := rod.New().NoDefaultDevice().ControlURL(controlURL)
	if cerr := browser.Connect(); cerr != nil {
		removePatch()
		if bridge != nil {
			bridge.Close()
		}
		return nil, func() {}, fmt.Errorf("连接浏览器失败: %w", cerr)
	}
	page, perr := pickPage(browser)
	if perr != nil {
		removePatch()
		if bridge != nil {
			bridge.Close()
		}
		_ = browser.Close()
		return nil, func() {}, fmt.Errorf("取页面失败: %w", perr)
	}
	cleanup := func() {
		// 先关浏览器（带超时，别被卡死的 CDP 拖住），再等 launcher 收尾。
		_ = rod.Try(func() {
			_ = browser.Context(context.Background()).Timeout(10 * time.Second).Close()
		})
		cleanupLauncher(l)
		removePatch()
		if bridge != nil {
			bridge.Close()
		}
	}
	return &pageBundle{Page: page, Browser: browser}, cleanup, nil
}

// chromeBinary 找本机正式版 Chrome；可用 MUSE_CHROME_BIN 覆盖。找不到返回空串（用 rod 自带内核）。
func chromeBinary() string {
	cands := []string{
		os.Getenv("MUSE_CHROME_BIN"),
		`C:\Program Files\Google\Chrome\Application\chrome.exe`,
		`C:\Program Files (x86)\Google\Chrome\Application\chrome.exe`,
	}
	for _, p := range cands {
		if p == "" {
			continue
		}
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return ""
}

// cleanupLauncher 等浏览器退出后清理临时用户数据目录。rod 的 Cleanup 会一直阻塞到
// 浏览器进程退出；浏览器卡死或 CDP 已断时关闭指令不生效，这里超时后强杀，保证
// 注册任务一定能收尾——否则这个任务会永久占住一个并发槽位。
func cleanupLauncher(l *launcher.Launcher) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		l.Cleanup()
	}()
	select {
	case <-done:
		return
	case <-time.After(8 * time.Second):
	}
	l.Kill()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
	}
}

func availableLoopbackPort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if err = ln.Close(); err != nil {
		return 0, err
	}
	return port, nil
}

// gotoURL 导航顶层页；失败不算致命（页面可能已在目标地址）。
func gotoURL(page *rod.Page, target string, timeout time.Duration) {
	_ = rod.Try(func() { page.Timeout(timeout).MustNavigate(target) })
}

func trimFields(s string) string {
	return strings.Join(strings.Fields(s), " ")
}
