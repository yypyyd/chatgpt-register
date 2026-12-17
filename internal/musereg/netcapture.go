package musereg

import (
	"encoding/json"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
)

// startNetCapture 在 MUSE_NETLOG 指定的 jsonl 文件里记录本次注册的全部 HTTP 流量，
// 用于评估把注册流程改成「全协议」（不经浏览器）的可行性。每条记录带 kind：
//
//	req      : 请求方法/URL/类型/请求体/浏览器组装的请求头
//	reqextra : 实际发送的请求头（含 Cookie）与随请求带上的 cookie 列表
//	resp     : 响应状态/mime/响应头/响应体（XHR/fetch/document）
//	respextra: 原始响应头（含 Set-Cookie）与 blocked cookies
//
// 只在设置了 MUSE_NETLOG 时启用，不影响正常流程。
func startNetCapture(page *rod.Page, path string, log func(string, ...any)) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		if log != nil {
			log("netlog 打开失败: %v", err)
		}
		return
	}
	_ = proto.NetworkEnable{}.Call(page)

	var mu sync.Mutex
	write := func(v map[string]any) {
		b, _ := json.Marshal(v)
		mu.Lock()
		_, _ = f.Write(append(b, '\n'))
		mu.Unlock()
	}

	type reqInfo struct {
		method string
		typ    proto.NetworkResourceType
		url    string
	}
	var pmu sync.Mutex
	reqs := map[proto.NetworkRequestID]*reqInfo{}

	wait := page.EachEvent(
		func(e *proto.NetworkRequestWillBeSent) bool {
			if e.Request == nil {
				return false
			}
			pmu.Lock()
			reqs[e.RequestID] = &reqInfo{method: e.Request.Method, typ: e.Type, url: e.Request.URL}
			pmu.Unlock()
			ent := map[string]any{
				"kind":    "req",
				"t":       time.Now().Format("15:04:05.000"),
				"id":      string(e.RequestID),
				"method":  e.Request.Method,
				"url":     e.Request.URL,
				"type":    string(e.Type),
				"headers": e.Request.Headers,
			}
			postData := e.Request.PostData
			if postData == "" && len(e.Request.PostDataEntries) > 0 {
				var sb strings.Builder
				for _, pe := range e.Request.PostDataEntries {
					if pe != nil {
						sb.Write(pe.Bytes)
					}
				}
				postData = sb.String()
			}
			if postData != "" {
				ent["post"] = clipStr(postData, 6000)
			} else if e.Request.HasPostData {
				// sendBeacon（type=Ping）等请求的 body 不在 requestWillBeSent 里，单独取一次。
				go func(id proto.NetworkRequestID, u string) {
					if r, cerr := (proto.NetworkGetRequestPostData{RequestID: id}).Call(page); cerr == nil && r != nil && r.PostData != "" {
						write(map[string]any{
							"kind": "reqbody",
							"t":    time.Now().Format("15:04:05.000"),
							"id":   string(id),
							"url":  u,
							"body": clipStr(r.PostData, 6000),
						})
					}
				}(e.RequestID, e.Request.URL)
			}
			write(ent)
			return false
		},
		func(e *proto.NetworkRequestWillBeSentExtraInfo) bool {
			ent := map[string]any{
				"kind":    "reqextra",
				"t":       time.Now().Format("15:04:05.000"),
				"id":      string(e.RequestID),
				"headers": e.Headers,
			}
			if len(e.AssociatedCookies) > 0 {
				names := make([]string, 0, len(e.AssociatedCookies))
				for _, c := range e.AssociatedCookies {
					if c != nil && c.Cookie != nil && len(c.BlockedReasons) == 0 {
						names = append(names, c.Cookie.Name)
					}
				}
				ent["cookies_sent"] = names
			}
			write(ent)
			return false
		},
		func(e *proto.NetworkResponseReceived) bool {
			if e.Response == nil {
				return false
			}
			pmu.Lock()
			ri := reqs[e.RequestID]
			pmu.Unlock()
			ent := map[string]any{
				"kind":    "resp",
				"t":       time.Now().Format("15:04:05.000"),
				"id":      string(e.RequestID),
				"url":     e.Response.URL,
				"status":  e.Response.Status,
				"mime":    e.Response.MIMEType,
				"headers": e.Response.Headers,
			}
			if ri != nil {
				ent["method"] = ri.method
				ent["type"] = string(ri.typ)
			}
			if ri != nil && (ri.typ == proto.NetworkResourceTypeXHR || ri.typ == proto.NetworkResourceTypeFetch || ri.typ == proto.NetworkResourceTypeDocument) {
				if b, berr := (proto.NetworkGetResponseBody{RequestID: e.RequestID}).Call(page); berr == nil && b != nil && b.Body != "" {
					ent["body"] = clipStr(b.Body, 12000)
				}
			}
			write(ent)
			return false
		},
		func(e *proto.NetworkResponseReceivedExtraInfo) bool {
			ent := map[string]any{
				"kind":    "respextra",
				"t":       time.Now().Format("15:04:05.000"),
				"id":      string(e.RequestID),
				"status":  e.StatusCode,
				"headers": e.Headers,
			}
			if len(e.BlockedCookies) > 0 {
				ent["blocked_cookies"] = e.BlockedCookies
			}
			write(ent)
			return false
		},
	)
	go wait()
}

// clipStr 把字符串截到 n 字节（按 rune 边界）。
func clipStr(s string, n int) string {
	if len(s) <= n {
		return s
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
