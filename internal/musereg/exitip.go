package musereg

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"chatgpt-register/internal/proxyutil"
)

// ExitIP 是一次注册会话测到的出口 IP 信息。
// 注意：只有「直连模式」下它才等于目标站点看到的 IP；走 Shifter 时注册请求由
// Shifter 的通道发出，这里测到的也是 Shifter 的出口（所以同样能用来查重）。
type ExitIP struct {
	IP      string
	Country string
	City    string
	Org     string
	Mode    string // shifter / direct
}

// ExitIPStore 记录已经用过的出口 IP，保证「一个出口 IP 只建一个号」。
// 由 producer 用数据库实现；测试用内存实现。
type ExitIPStore interface {
	Used(ip string) bool
	Record(rec ExitIP) error
}

// MemoryExitIPStore 是测试/独立运行用的内存实现。
type MemoryExitIPStore struct {
	mu   sync.Mutex
	seen map[string]ExitIP
}

// NewMemoryExitIPStore 构造一个空的内存记录。
func NewMemoryExitIPStore() *MemoryExitIPStore {
	return &MemoryExitIPStore{seen: map[string]ExitIP{}}
}

func (m *MemoryExitIPStore) Used(ip string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.seen[ip]
	return ok
}

func (m *MemoryExitIPStore) Record(rec ExitIP) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.seen[rec.IP] = rec
	return nil
}

// Count 已记录的出口数量（测试/日志用）。
func (m *MemoryExitIPStore) Count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.seen)
}

// ProbeProxy 通过代理请求 ipinfo，返回出口 IP/地区/运营商。
// 用于启动浏览器前筛出口质量（移动运营商、地区不符的出口更容易被 Meta 判高风险）。
func ProbeProxy(raw string, timeout time.Duration) (*ExitIP, error) {
	tr, err := proxyutil.Transport(raw)
	if err != nil {
		return nil, fmt.Errorf("代理格式错误: %w", err)
	}
	if tr == nil {
		return nil, fmt.Errorf("代理为空")
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: timeout}
	resp, err := client.Get("https://ipinfo.io/json")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("出口探测返回 HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8192))
	if err != nil {
		return nil, err
	}
	var info struct {
		IP      string `json:"ip"`
		City    string `json:"city"`
		Org     string `json:"org"`
		Country string `json:"country"`
	}
	if err := json.Unmarshal(body, &info); err != nil || info.IP == "" {
		return nil, fmt.Errorf("出口探测返回无法解析")
	}
	return &ExitIP{IP: info.IP, City: info.City, Org: info.Org, Country: info.Country}, nil
}

// riskyOrgKeywords 移动运营商 / 机房关键词：这类出口在 Meta 建号风控里明显更危险。
// 实测 BestGo US 池混有 T-Mobile 移动 IP（172.56.x），两次都触发
// "You aren't able to create an account based on the information you provided"。
var riskyOrgKeywords = []string{
	"t-mobile", "sprint", "metropcs", "boost mobile", "cricket", "verizon wireless",
	"at&t mobility", "cellco", "tracfone", "mint mobile", "us cellular",
	"ntt docomo, inc", "ntt docomo inc", // 日本 NTT DOCOMO 移动(AS9605)；NTT DOCOMO BUSINESS(AS4713) 是固网，别误伤
	"amazon", "google", "microsoft", "digitalocean", "ovh", "hetzner", "linode",
	"vultr", "oracle", "alibaba", "tencent", "cloudflare", "contabo", "leaseweb",
	"m247", "datacamp", "packet hub",
}

// RiskyEgress 判断出口运营商是否属于移动运营商/机房（高风险）。
func RiskyEgress(org string) bool {
	low := strings.ToLower(org)
	if low == "" {
		return false
	}
	// Google Fiber 是住宅宽带（Shifter US 出过，实测可用）；"google" 只该命中 Google Cloud/机房。
	if strings.Contains(low, "google fiber") {
		return false
	}
	for _, kw := range riskyOrgKeywords {
		if strings.Contains(low, kw) {
			return true
		}
	}
	return false
}
