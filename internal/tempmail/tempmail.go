// Package tempmail 封装 Cloudflare 临时邮箱（cloudflare_temp_email v1.7.x）的 API。
//
// 账号里配置的地址（如 https://temp-email-api.101792.xyz）即 API 基址：
//
//	POST {api}/api/new_address  {"name":…,"domain":…,"enablePrefix":true}
//	     → {"jwt":"…","address":"tmp…@101792.xyz","password":null,"address_id":123}
//	GET  {api}/api/mails?limit=&offset=   (Authorization: Bearer <jwt>)
//	     → {"results":[{"id":5019,"message_id":"…","source":"…","address":"…","raw":"<RFC822 原文>","created_at":"2026-12-18 04:11:59"}],"count":1}
//	GET  {api}/api/settings  (Authorization: Bearer <jwt>) → {"address":"…","send_balance":0}
//	GET  {api}/open_api/settings → 公开设置（defaultDomains / domains / prefix …）
//
// 地址的 JWT 永久有效，作为该地址的收信凭据；收件正文在 /api/mails 的 raw 字段里
// （完整 MIME 原文），这里做尽力解析：Subject/From、base64 / quoted-printable / multipart。
package tempmail

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/quotedprintable"
	"net/http"
	"regexp"
	"strings"
	"time"
)

var (
	// ErrTempMailAuth 地址 JWT 无效（401/403）。
	ErrTempMailAuth = errors.New("临时邮箱地址凭据无效")
	// ErrTempMailAPI 临时邮箱服务暂时不可用（网络 / 5xx 等）。
	ErrTempMailAPI = errors.New("临时邮箱服务暂时不可用")
)

// Address 是一个新建的临时邮箱地址。
type Address struct {
	Email    string `json:"address"`
	JWT      string `json:"jwt"`
	Password string `json:"password"`
	ID       int64  `json:"address_id"`
	API      string `json:"-"`
}

// Message 是一封临时邮箱里的邮件（已尽力解析 raw）。
type Message struct {
	ID         string
	From       string
	FromName   string
	To         string
	Subject    string
	Text       string
	HTML       string
	ReceivedAt time.Time
	Raw        string
}

// Client 是临时邮箱 API 客户端。
type Client struct {
	api  string
	http *http.Client
}

// New 构造客户端。api 支持不带 scheme（自动补 https://）与末尾斜杠。
func New(api string) *Client {
	api = strings.TrimRight(strings.TrimSpace(api), "/")
	if api != "" && !strings.Contains(api, "://") {
		api = "https://" + api
	}
	return &Client{api: api, http: &http.Client{Timeout: 25 * time.Second}}
}

// API 返回规范化后的 API 基址。
func (c *Client) API() string { return c.api }

func (c *Client) doJSON(ctx context.Context, method, path, jwt string, in any, out any) error {
	if c == nil || c.api == "" {
		return fmt.Errorf("临时邮箱 API 地址为空")
	}
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.api+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/141.0.0.0 Safari/537.36")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if jwt != "" {
		req.Header.Set("Authorization", "Bearer "+jwt)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrTempMailAPI, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return fmt.Errorf("%w: HTTP %d %s", ErrTempMailAuth, resp.StatusCode, clipText(string(data), 120))
	case resp.StatusCode >= 300:
		return fmt.Errorf("%w: HTTP %d %s", ErrTempMailAPI, resp.StatusCode, clipText(string(data), 120))
	}
	if out != nil && len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("临时邮箱返回无法解析: %v（%s）", err, clipText(string(data), 120))
		}
	}
	return nil
}

// NewAddress 在临时邮箱服务上新建一个地址。name 可留空（由服务生成随机名），
// domain 可留空（用服务默认域名）；enablePrefix 让服务按自己的前缀（如 tmp）拼地址。
func (c *Client) NewAddress(ctx context.Context, name, domain string) (*Address, error) {
	payload := map[string]any{"enablePrefix": true}
	if strings.TrimSpace(name) != "" {
		payload["name"] = strings.TrimSpace(name)
	}
	if strings.TrimSpace(domain) != "" {
		payload["domain"] = strings.TrimSpace(domain)
	}
	var out Address
	if err := c.doJSON(ctx, http.MethodPost, "/api/new_address", "", payload, &out); err != nil {
		return nil, err
	}
	if strings.TrimSpace(out.Email) == "" || strings.TrimSpace(out.JWT) == "" {
		return nil, fmt.Errorf("临时邮箱新建地址返回异常：缺少 address/jwt")
	}
	out.API = c.api
	return &out, nil
}

// List 拉取该地址最新的邮件（含解析后的正文与验证码提取用的原文）。
func (c *Client) List(ctx context.Context, jwt string, limit int) ([]Message, error) {
	if limit < 1 {
		limit = 20
	}
	path := fmt.Sprintf("/api/mails?limit=%d&offset=0", limit)
	var out struct {
		Results []struct {
			ID        json.RawMessage `json:"id"`
			MessageID string          `json:"message_id"`
			Source    string          `json:"source"`
			Address   string          `json:"address"`
			Raw       string          `json:"raw"`
			Subject   string          `json:"subject"`
			Text      string          `json:"text"`
			HTML      string          `json:"html"`
			CreatedAt string          `json:"created_at"`
		} `json:"results"`
		Count int `json:"count"`
	}
	if err := c.doJSON(ctx, http.MethodGet, path, jwt, nil, &out); err != nil {
		return nil, err
	}
	msgs := make([]Message, 0, len(out.Results))
	for _, r := range out.Results {
		m := Message{ID: rawIDString(r.ID), To: r.Address, Raw: r.Raw}
		if r.Subject != "" || r.Text != "" || r.HTML != "" {
			m.Subject, m.Text, m.HTML = r.Subject, r.Text, r.HTML
		}
		if strings.TrimSpace(r.Raw) != "" {
			sub, from, fromName, text, html := ParseRaw(r.Raw)
			if m.Subject == "" {
				m.Subject = sub
			}
			if m.From == "" {
				m.From = from
			}
			if m.FromName == "" {
				m.FromName = fromName
			}
			if m.Text == "" {
				m.Text = text
			}
			if m.HTML == "" {
				m.HTML = html
			}
		}
		if m.From == "" {
			m.From = r.Source
		}
		m.ReceivedAt = parseClock(r.CreatedAt)
		msgs = append(msgs, m)
	}
	return msgs, nil
}

// Verify 验证地址凭据（JWT）是否有效：/api/settings 200 即有效。
func (c *Client) Verify(ctx context.Context, jwt string) error {
	var out map[string]any
	return c.doJSON(ctx, http.MethodGet, "/api/settings", jwt, nil, &out)
}

// PublicSettings 读取公开设置（域名列表等）。
func (c *Client) PublicSettings(ctx context.Context) (map[string]any, error) {
	var out map[string]any
	if err := c.doJSON(ctx, http.MethodGet, "/open_api/settings", "", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// Domains 返回服务可用的域名列表（defaultDomains 优先，其次 domains）。
func (c *Client) Domains(ctx context.Context) ([]string, error) {
	ps, err := c.PublicSettings(ctx)
	if err != nil {
		return nil, err
	}
	for _, key := range []string{"defaultDomains", "domains"} {
		if ds := stringList(ps[key]); len(ds) > 0 {
			return ds, nil
		}
	}
	return nil, nil
}

func stringList(v any) []string {
	arr, ok := v.([]any)
	if !ok {
		if ss, ok2 := v.([]string); ok2 {
			return ss
		}
		return nil
	}
	out := make([]string, 0, len(arr))
	for _, it := range arr {
		if s, ok := it.(string); ok && strings.TrimSpace(s) != "" {
			out = append(out, strings.TrimSpace(s))
		}
	}
	return out
}

// ParseList 把「逗号 / 分号 / 空格 / 换行 / 竖线」分隔的配置拆成去重列表（保持原顺序）。
// 用于 temp_mail_api（可多个 Worker）与 temp_mail_domain（可多个域名）。
func ParseList(s string) []string {
	fields := strings.FieldsFunc(s, func(r rune) bool {
		switch r {
		case ',', '，', ';', '；', '|', ' ', '\t', '\r', '\n':
			return true
		}
		return false
	})
	seen := map[string]bool{}
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		f = strings.TrimSpace(f)
		if f == "" || seen[f] {
			continue
		}
		seen[f] = true
		out = append(out, f)
	}
	return out
}

// Endpoint 是一个可用的 (API 基址, 收件域名) 组合。
type Endpoint struct {
	API    string
	Domain string
	client *Client
}

// Endpoints 展开可用的 (API, 域名) 组合，**严格以填写为准**：
//   - apis：填了哪些 Worker 就只用哪些（逗号分隔多个，随机轮换）；
//   - domains：填了哪些域名就只用哪些（逗号分隔多个，随机轮换）；不会自动补上 Worker 的默认域名；
//     填写的域名必须在该 Worker 的可用域名列表里，否则跳过该 Worker；
//   - domains 留空 = 不指定域名，交给 Worker 按它自己的默认域名分配（每个 Worker 一个不指定域名的端点）；
//   - 拉取某 API 的 /open_api/settings 失败时不拦截：按填写的域名直接用。
func Endpoints(ctx context.Context, apis, domains []string) []Endpoint {
	apis = ParseList(strings.Join(apis, ","))
	domains = ParseList(strings.Join(domains, ","))
	out := make([]Endpoint, 0, len(apis)*2)
	for _, api := range apis {
		cl := New(api)
		if len(domains) == 0 {
			// 没填域名：不指定域名，由该 Worker 用它自己的默认域名
			out = append(out, Endpoint{API: cl.API(), Domain: "", client: cl})
			continue
		}
		avail, err := cl.Domains(ctx)
		if err != nil || len(avail) == 0 {
			// 拿不到可用域名列表：按填写的域名直接用
			for _, d := range domains {
				out = append(out, Endpoint{API: cl.API(), Domain: d, client: cl})
			}
			continue
		}
		matched := 0
		for _, d := range domains {
			for _, a := range avail {
				if strings.EqualFold(d, a) {
					out = append(out, Endpoint{API: cl.API(), Domain: a, client: cl})
					matched++
					break
				}
			}
		}
		if matched == 0 {
			continue // 填写的域名都不属于该 Worker → 跳过，不擅自用它没填的默认域名
		}
	}
	return out
}

// randInt 返回 [0, n) 的密码学随机整数（n>0）。
func randInt(n int) int {
	if n <= 1 {
		return 0
	}
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return int(time.Now().UnixNano() % int64(n))
	}
	return int(binary.BigEndian.Uint32(b[:]) % uint32(n))
}

// NewAddressAny 在多个 API / 多个域名的组合里随机轮换新建地址：
// 打乱组合后逐个尝试（每个端点用新的随机名），成功即返回（Address.API 记录实际成功的 API）；
// 全部失败返回汇总错误。用于「多个 Worker / 多个域名随机」的临时邮箱自动建号。
func NewAddressAny(ctx context.Context, apis, domains []string) (*Address, error) {
	apis = ParseList(strings.Join(apis, ","))
	if len(apis) == 0 {
		return nil, fmt.Errorf("未配置临时邮箱 API 地址（temp_mail_api）")
	}
	eps := Endpoints(ctx, apis, domains)
	if len(eps) == 0 {
		return nil, fmt.Errorf("临时邮箱没有可用端点：temp_mail_domain 填写的域名不在该 Worker 的可用域名列表里（或 Workers 不可达）")
	}
	// Fisher–Yates 打乱：避免总落到第一个 Worker/域名。
	for i := len(eps) - 1; i > 0; i-- {
		j := randInt(i + 1)
		eps[i], eps[j] = eps[j], eps[i]
	}
	errs := make([]string, 0, len(eps))
	for _, ep := range eps {
		if ctx.Err() != nil {
			break
		}
		cl := ep.client
		if cl == nil {
			cl = New(ep.API)
		}
		addr, err := cl.NewAddress(ctx, RandomName(11), ep.Domain)
		if err == nil {
			return addr, nil
		}
		errs = append(errs, fmt.Sprintf("%s/%s: %v", ep.API, ep.Domain, err))
	}
	return nil, fmt.Errorf("临时邮箱新建地址失败（尝试 %d 个端点）：%s", len(eps), strings.Join(errs, "；"))
}

// RandomName 生成 n 位小写字母开头的小写字母+数字随机名（临时邮箱 address 的 name 部分）。
func RandomName(n int) string {
	if n < 4 {
		n = 4
	}
	const letters = "abcdefghijklmnopqrstuvwxyz"
	const alnum = "abcdefghijklmnopqrstuvwxyz0123456789"
	buf := make([]byte, n)
	rd := make([]byte, n)
	if _, err := rand.Read(rd); err != nil {
		for i := range rd {
			rd[i] = byte(time.Now().UnixNano() >> (i % 8))
		}
	}
	buf[0] = letters[int(rd[0])%len(letters)]
	for i := 1; i < n; i++ {
		buf[i] = alnum[int(rd[i])%len(alnum)]
	}
	return string(buf)
}

func rawIDString(raw json.RawMessage) string {
	s := strings.TrimSpace(string(raw))
	s = strings.Trim(s, `"`)
	return s
}

func parseClock(s string) time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05", "2006-01-02T15:04:05"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

func clipText(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

// ---------- 验证码提取 ----------

var (
	// 「code / 验证码 / verification code」附近的 6 位数字
	codeNearRe = regexp.MustCompile(`(?i)(?:code|验证码|verification)[^0-9]{0,24}(\d{6})`)
	sixDigitRe = regexp.MustCompile(`\b(\d{6})\b`)
)

// ExtractCode 从文本里提取验证码：优先「code/验证码/verification」附近的 6 位数字，
// 其次独立的 6 位数字。
func ExtractCode(s string) string {
	if m := codeNearRe.FindStringSubmatch(s); len(m) > 1 {
		return m[1]
	}
	if m := sixDigitRe.FindStringSubmatch(s); len(m) > 1 {
		return m[1]
	}
	return ""
}

// Code 从邮件里提取验证码（Subject + 正文纯文本 + 正文 HTML 去掉标签）。
func (m Message) Code() string {
	if c := ExtractCode(m.Subject); c != "" {
		return c
	}
	if c := ExtractCode(m.Text); c != "" {
		return c
	}
	if c := ExtractCode(stripHTML(m.HTML)); c != "" {
		return c
	}
	return ""
}

// ---------- MIME / raw 解析（尽力而为） ----------

var (
	htmlTagRe   = regexp.MustCompile(`(?s)<(script|style)[^>]*>.*?</(script|style)>|<[^>]+>`)
	htmlEntRe   = strings.NewReplacer("&amp;", "&", "&lt;", "<", "&gt;", ">", "&quot;", `"`, "&#39;", "'", "&#x27;", "'", "&nbsp;", " ", "&#x2F;", "/", "&#47;", "/")
	headerRfcRe = regexp.MustCompile(`=\?([^?]+)\?([bBqQ])\?([^?]*)\?=`)
)

func stripHTML(s string) string {
	s = htmlTagRe.ReplaceAllString(s, " ")
	s = htmlEntRe.Replace(s)
	return s
}

// parseHeaders 解析头部并展开折行（key 小写，仅保留第一次出现的值）。
func parseHeaders(head string) map[string]string {
	out := map[string]string{}
	lines := strings.Split(head, "\n")
	key := ""
	for _, ln := range lines {
		ln = strings.TrimRight(ln, "\r")
		if ln == "" {
			continue
		}
		if ln[0] == ' ' || ln[0] == '\t' {
			if key != "" {
				out[key] = out[key] + " " + strings.TrimSpace(ln)
			}
			continue
		}
		k, v, ok := strings.Cut(ln, ":")
		if !ok {
			key = ""
			continue
		}
		key = strings.ToLower(strings.TrimSpace(k))
		if _, exists := out[key]; !exists {
			out[key] = strings.TrimSpace(v)
		} else {
			// 重复头（如多个 Received）：值不再保存
			out[key] = out[key]
		}
	}
	return out
}

// headerParam 从 Content-Type 之类头部里取参数（如 boundary=…）。
func headerParam(v, name string) string {
	_, params, err := mime.ParseMediaType(v)
	if err == nil {
		if p, ok := params[strings.ToLower(name)]; ok {
			return p
		}
	}
	// 退化：手工找 name=value
	low := strings.ToLower(v)
	idx := strings.Index(low, strings.ToLower(name)+"=")
	if idx < 0 {
		return ""
	}
	rest := v[idx+len(name)+1:]
	if len(rest) > 0 && rest[0] == '"' {
		rest = rest[1:]
		if j := strings.IndexByte(rest, '"'); j >= 0 {
			return rest[:j]
		}
		return rest
	}
	if j := strings.IndexAny(rest, "; \t\r\n"); j >= 0 {
		return rest[:j]
	}
	return rest
}

// ParseRaw 从临时邮箱返回的 raw（完整 RFC822 原文）里尽力解析出
// Subject、From、FromName、纯文本正文、HTML 正文。
func ParseRaw(raw string) (subject, from, fromName, text, html string) {
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	head, body, _ := strings.Cut(raw, "\n\n")
	h := parseHeaders(head)
	subject = decodeHeader(h["subject"])
	from, fromName = parseFrom(h["from"])
	ct := strings.ToLower(strings.TrimSpace(h["content-type"]))
	cte := strings.ToLower(strings.TrimSpace(h["content-transfer-encoding"]))
	if strings.HasPrefix(ct, "multipart/") {
		boundary := headerParam(h["content-type"], "boundary")
		for _, part := range splitMultipart(body, boundary) {
			ph, pb, ok := strings.Cut(part, "\n\n")
			if !ok {
				continue
			}
			phh := parseHeaders(ph)
			pct := strings.ToLower(phh["content-type"])
			pcte := strings.ToLower(strings.TrimSpace(phh["content-transfer-encoding"]))
			decoded := decodeTransfer(pb, pcte)
			switch {
			case strings.Contains(pct, "text/html"):
				if html == "" {
					html = decoded
				}
			case strings.Contains(pct, "text/plain"), pct == "":
				if text == "" {
					text = decoded
				}
			}
		}
	} else {
		decoded := decodeTransfer(body, cte)
		if strings.Contains(ct, "text/html") {
			html = decoded
		} else {
			text = decoded
		}
	}
	if text == "" && html != "" {
		text = stripHTML(html)
	}
	if html == "" && strings.Contains(ct, "text/html") {
		html = text
	}
	text = strings.TrimSpace(text)
	html = strings.TrimSpace(html)
	return
}

func splitMultipart(body, boundary string) []string {
	if boundary == "" {
		return nil
	}
	delim := "--" + boundary
	parts := strings.Split(body, delim)
	out := make([]string, 0, len(parts))
	for i, p := range parts {
		if i == 0 {
			continue // 边界前的内容（preamble）
		}
		if strings.HasPrefix(p, "--") {
			break // 结束边界 --boundary--
		}
		p = strings.TrimPrefix(p, "\n")
		out = append(out, p)
	}
	return out
}

func decodeHeader(v string) string {
	v = strings.TrimSpace(v)
	if v == "" || !strings.Contains(v, "=?") {
		return v
	}
	return headerRfcRe.ReplaceAllStringFunc(v, func(tok string) string {
		m := headerRfcRe.FindStringSubmatch(tok)
		if len(m) < 4 {
			return tok
		}
		enc := strings.ToUpper(m[2])
		payload := m[3]
		var data []byte
		var err error
		switch enc {
		case "B":
			data, err = base64.StdEncoding.DecodeString(payload)
		case "Q":
			data, err = decodeQ(payload)
		default:
			return tok
		}
		if err != nil {
			return tok
		}
		// 仅信任合法 UTF-8；其它字符集（如 gbk）保持原文，避免乱码误导。
		if isUTF8(data) {
			return string(data)
		}
		return tok
	})
}

func decodeQ(s string) ([]byte, error) {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '_':
			b.WriteByte(' ')
		case c == '=' && i+2 < len(s):
			hi := hexVal(s[i+1])
			lo := hexVal(s[i+2])
			if hi >= 0 && lo >= 0 {
				b.WriteByte(byte(hi<<4 | lo))
				i += 2
			} else {
				b.WriteByte(c)
			}
		default:
			b.WriteByte(c)
		}
	}
	return []byte(b.String()), nil
}

func hexVal(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10
	case c >= 'A' && c <= 'F':
		return int(c-'A') + 10
	}
	return -1
}

func isUTF8(b []byte) bool {
	return strings.ToValidUTF8(string(b), "\uFFFD") == string(b)
}

func decodeTransfer(body, cte string) string {
	switch {
	case strings.Contains(cte, "base64"):
		clean := strings.Map(func(r rune) rune {
			switch r {
			case ' ', '\t', '\r', '\n':
				return -1
			}
			return r
		}, body)
		if data, err := base64.StdEncoding.DecodeString(clean); err == nil {
			if isUTF8(data) {
				return string(data)
			}
			return string(data)
		}
		return body
	case strings.Contains(cte, "quoted-printable"):
		data, err := io.ReadAll(quotedprintable.NewReader(strings.NewReader(body)))
		if err == nil {
			return string(data)
		}
		return body
	default:
		return body
	}
}

// parseFrom 解析 From 头：返回地址与显示名。
func parseFrom(v string) (addr, name string) {
	v = decodeHeader(v)
	// 常见： "Name" <a@b> 或 a@b (Name)
	if i := strings.LastIndex(v, "<"); i >= 0 {
		if j := strings.Index(v[i:], ">"); j > 0 {
			addr = strings.TrimSpace(v[i+1 : i+j])
			name = strings.TrimSpace(strings.Trim(v[:i], `" `))
		}
	}
	if addr == "" {
		addr = strings.TrimSpace(v)
	}
	return addr, name
}
