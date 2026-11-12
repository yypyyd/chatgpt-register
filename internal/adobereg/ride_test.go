package adobereg

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// rideServer 起一个本地服务冒充 cookie→token 交换端点，按调用顺序回放预设的应答，
// 用完后重复最后一个。返回已收到的请求数。
func rideServer(t *testing.T, replies ...func(http.ResponseWriter)) *atomic.Int32 {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i := int(calls.Add(1)) - 1
		if i >= len(replies) {
			i = len(replies) - 1
		}
		replies[i](w)
	}))
	oldURL, oldPause := adobeTokenURL, rideRetryPause
	adobeTokenURL, rideRetryPause = srv.URL, time.Millisecond
	t.Cleanup(func() {
		srv.Close()
		adobeTokenURL, rideRetryPause = oldURL, oldPause
	})
	return &calls
}

func reply(status int, body string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
}

// 网关 5xx / 限流只是这一次没通，重试后拿到结论就该用结论——不能因为一次抖动就让
// 「救回」放弃核验。
func TestAdobeRideJumpRetriesTransientFailures(t *testing.T) {
	calls := rideServer(t,
		reply(502, "bad gateway"),
		reply(429, `{"error":"rate_limited"}`),
		reply(200, `{"access_token":"tok"}`),
	)
	jump, err := adobeRideJump(context.Background(), "ims_sid=x", "")
	if err != nil || jump != "" {
		t.Fatalf("重试后应确认会话有效，got jump=%q err=%v", jump, err)
	}
	if calls.Load() != 3 {
		t.Fatalf("应请求 3 次，实际 %d 次", calls.Load())
	}
}

// Adobe 明确答复了就不该再重试：要求核验时直接把跳转地址交出去。
func TestAdobeRideJumpDefinitiveAnswersAreNotRetried(t *testing.T) {
	calls := rideServer(t, reply(400, `{"error":"ride_AdobeID_acct_evs","jump":"https://ims-na1.adobelogin.com/ims/jump/abc"}`))
	jump, err := adobeRideJump(context.Background(), "ims_sid=x", "")
	if err != nil || jump != "https://ims-na1.adobelogin.com/ims/jump/abc" {
		t.Fatalf("应返回核验跳转地址，got jump=%q err=%v", jump, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("明确答复不应重试，实际请求 %d 次", calls.Load())
	}

	calls = rideServer(t, reply(401, `{"error":"invalid_credentials"}`))
	if _, err := adobeRideJump(context.Background(), "ims_sid=x", ""); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("被明确拒绝应返回带状态码的错误，got %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("被明确拒绝不应重试，实际请求 %d 次", calls.Load())
	}
}

// 一直不通：重试到上限后如实返回错误，不无限重试。
func TestAdobeRideJumpGivesUpAfterRetries(t *testing.T) {
	calls := rideServer(t, reply(503, "unavailable"))
	if _, err := adobeRideJump(context.Background(), "ims_sid=x", ""); err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("一直 503 应返回错误，got %v", err)
	}
	if calls.Load() != 3 {
		t.Fatalf("应重试到 3 次为止，实际 %d 次", calls.Load())
	}
}

// 连接层错误（代理连不上、连接被掐断）同样要重试。
func TestAdobeRideJumpRetriesConnectionErrors(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) < 3 {
			// 直接掐断连接，模拟 “socks connect … EOF”。
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
				}
			}
			return
		}
		_, _ = w.Write([]byte(`{"access_token":"tok"}`))
	}))
	oldURL, oldPause := adobeTokenURL, rideRetryPause
	adobeTokenURL, rideRetryPause = srv.URL, time.Millisecond
	defer func() {
		srv.Close()
		adobeTokenURL, rideRetryPause = oldURL, oldPause
	}()

	jump, err := adobeRideJump(context.Background(), "ims_sid=x", "")
	if err != nil || jump != "" {
		t.Fatalf("连接被掐断两次后第三次成功，应确认会话有效，got jump=%q err=%v", jump, err)
	}
	if calls.Load() != 3 {
		t.Fatalf("应请求 3 次，实际 %d 次", calls.Load())
	}
}

// 任务被取消时立刻返回，不把取消当成“网络抖动”去重试。
func TestAdobeRideJumpStopsWhenCanceled(t *testing.T) {
	calls := rideServer(t, reply(503, "unavailable"))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := adobeRideJump(ctx, "ims_sid=x", "")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("已取消的任务应返回 context.Canceled，got %v", err)
	}
	if calls.Load() > 1 {
		t.Fatalf("取消后不应继续重试，实际请求 %d 次", calls.Load())
	}
}
