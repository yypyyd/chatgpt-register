package musereg

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"chatgpt-register/internal/proxyutil"
)

// geoMap 国家代码 → (时区, 语言)，对应 run_new.py 的 GEO 表。
var geoMap = map[string][2]string{
	"hk": {"Asia/Hong_Kong", "zh-HK"},
	"jp": {"Asia/Tokyo", "ja-JP"},
	"tw": {"Asia/Taipei", "zh-TW"},
	"sg": {"Asia/Singapore", "en-SG"},
	"kr": {"Asia/Seoul", "ko-KR"},
	"us": {"America/New_York", "en-US"},
	"uk": {"Europe/London", "en-GB"},
	"mo": {"Asia/Macau", "zh-MO"},
}

// BitClient 是比特浏览器本地 API（默认 http://127.0.0.1:54345）的最小客户端。
type BitClient struct {
	Base string
	HTTP *http.Client
}

// NewBitClient 构造客户端；base 缺省为 54345 端口。
func NewBitClient(base string) *BitClient {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" {
		base = "http://127.0.0.1:54345"
	}
	return &BitClient{Base: base, HTTP: &http.Client{Timeout: 120 * time.Second}}
}

type bitResponse struct {
	Success bool           `json:"success"`
	Data    map[string]any `json:"data"`
	Message string         `json:"message"`
}

func (c *BitClient) post(path string, payload any, timeout time.Duration) (*bitResponse, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	client := &http.Client{Timeout: timeout}
	req, err := http.NewRequest(http.MethodPost, c.Base+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out bitResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("解析 %s 响应失败: %w", path, err)
	}
	if !out.Success {
		return nil, fmt.Errorf("%s 失败: success=false message=%q", path, out.Message)
	}
	return &out, nil
}

// Available 用 /browser/list 探测本地 API 是否在线（2 秒超时）。
func (c *BitClient) Available() bool {
	_, err := c.post("/browser/list", map[string]any{"page": 0, "pageSize": 1}, 2*time.Second)
	return err == nil
}

// CreateProfile 建一个指纹 profile（upsert：同名即更新），返回窗口 id。
// proxy 为空时是无代理（走 Shifter 时本就由 Shifter 出口，浏览器不需要代理）；
// 直连模式则必须传住宅代理，否则 Meta 看到的是本机 IP。
func (c *BitClient) CreateProfile(country, tag, proxy string) (string, error) {
	geo, ok := geoMap[strings.ToLower(country)]
	if !ok {
		geo = geoMap["hk"]
	}
	tz := geo[0]
	// 界面语言固定英文：muse 会按 Accept-Language 本地化，直连时若跟随国家（如 zh-HK）
	// 会渲染中文表单；落地判定里的登录页/等候区文案是英文的，中文页会被判成 unknown。
	lang := "en-US"
	fp := map[string]any{
		"coreVersion":                 "124",
		"ostype":                      "PC",
		"os":                          "Win32",
		"isIpCreateTimeZone":          false,
		"timeZone":                    tz,
		"isIpCreateLanguage":          false,
		"languages":                   lang,
		"isIpCreateDisplayLanguage":   false,
		"displayLanguages":            lang,
		"isIpCreatePosition":          false,
		"webRTC":                      "disabled",
		"randomFingerprint":           true,
		"clearCookiesBeforeLaunch":    true,
		"clearCacheFilesBeforeLaunch": true,
		"clearHistoriesBeforeLaunch":  true,
	}
	payload := map[string]any{
		"name":               fmt.Sprintf("muse_%s_%s", country, tag),
		"proxyMethod":        2,
		"proxyType":          "noproxy",
		"browserFingerPrint": fp,
	}
	if strings.TrimSpace(proxy) != "" {
		server, user, pass, perr := proxyutil.Parse(proxy)
		if perr != nil {
			return "", fmt.Errorf("解析代理失败: %w", perr)
		}
		u, uerr := url.Parse(server)
		if uerr != nil || u.Hostname() == "" {
			return "", fmt.Errorf("代理地址不合法: %s", proxy)
		}
		ptype := strings.ToLower(u.Scheme)
		switch ptype {
		case "http", "https":
			// 比特浏览器接受 http/https
		case "socks5", "socks5h":
			ptype = "socks5"
		default:
			return "", fmt.Errorf("比特浏览器不支持该代理协议: %s（支持 http/https/socks5）", u.Scheme)
		}
		port, aerr := strconv.Atoi(u.Port())
		if aerr != nil || port <= 0 {
			return "", fmt.Errorf("代理缺少端口: %s", proxy)
		}
		payload["proxyType"] = ptype
		payload["host"] = u.Hostname()
		payload["port"] = port
		if user != "" {
			payload["proxyUserName"] = user
			payload["proxyPassword"] = pass
		}
	}
	res, err := c.post("/browser/update", payload, 60*time.Second)
	if err != nil {
		return "", err
	}
	id, ok := res.Data["id"].(string)
	if !ok || id == "" {
		// 部分版本 id 是数字
		if num, ok2 := res.Data["id"].(float64); ok2 && num > 0 {
			id = strings.TrimRight(fmt.Sprintf("%.0f", num), ".0")
		}
	}
	if id == "" {
		return "", fmt.Errorf("建 profile 未返回 id")
	}
	return id, nil
}

// Open 打开窗口，返回 CDP websocket 地址。
func (c *BitClient) Open(id string) (string, error) {
	res, err := c.post("/browser/open", map[string]any{"id": id}, 120*time.Second)
	if err != nil {
		return "", err
	}
	ws, _ := res.Data["ws"].(string)
	if ws == "" {
		return "", fmt.Errorf("打开窗口未返回 ws")
	}
	return ws, nil
}

// Close 关闭窗口（错误可忽略）。
func (c *BitClient) Close(id string) error {
	_, err := c.post("/browser/close", map[string]any{"id": id}, 30*time.Second)
	return err
}

// Delete 删除窗口和 profile，释放免费额度（错误可忽略）。
func (c *BitClient) Delete(id string) error {
	_, err := c.post("/browser/delete", map[string]any{"id": id}, 30*time.Second)
	return err
}

// CleanupProfiles 清掉所有旧 profile（对应 run_hk.py cleanup_all），返回清理条数。
func (c *BitClient) CleanupProfiles() int {
	res, err := c.post("/browser/list", map[string]any{"page": 0, "pageSize": 100}, 15*time.Second)
	if err != nil {
		return 0
	}
	list, _ := res.Data["list"].([]any)
	n := 0
	for _, item := range list {
		row, ok := item.(map[string]any)
		if !ok {
			continue
		}
		id, _ := row["id"].(string)
		if id == "" {
			continue
		}
		_ = c.Close(id)
		_ = c.Delete(id)
		n++
	}
	return n
}
