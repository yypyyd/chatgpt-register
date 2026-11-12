package captcha

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// rtFunc 让测试用一个函数充当 HTTP 传输层，不发任何真实请求。
type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func httpResp(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}
}

// fastPolling 把轮询间隔调到毫秒级，测试结束后恢复。
func fastPolling(t *testing.T) {
	t.Helper()
	p, f, s, y := pollInterval, firstPollWait, submitRetryIn, yesCaptchaPollEvery
	pollInterval, firstPollWait, submitRetryIn, yesCaptchaPollEvery = time.Millisecond, time.Millisecond, time.Millisecond, time.Millisecond
	t.Cleanup(func() { pollInterval, firstPollWait, submitRetryIn, yesCaptchaPollEvery = p, f, s, y })
}

// script 按调用顺序依次回放预设的响应；用完后一直重复最后一个。
type script struct {
	mu    sync.Mutex
	steps []func() (*http.Response, error)
	calls int
}

func (s *script) next() (*http.Response, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.calls
	if i >= len(s.steps) {
		i = len(s.steps) - 1
	}
	s.calls++
	return s.steps[i]()
}

func (s *script) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func ok(body string) func() (*http.Response, error) {
	return func() (*http.Response, error) { return httpResp(200, body), nil }
}

func netErr(msg string) func() (*http.Response, error) {
	return func() (*http.Response, error) { return nil, errors.New(msg) }
}

func status(code int, body string) func() (*http.Response, error) {
	return func() (*http.Response, error) { return httpResp(code, body), nil }
}

// twoCaptchaWith 构造一个 2Captcha 客户端：提交走 submit 脚本，取结果走 result 脚本。
func twoCaptchaWith(submit, result *script) *TwoCaptcha {
	return &TwoCaptcha{Key: "k", Client: &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/in.php") {
			return submit.next()
		}
		return result.next()
	})}}
}

// 取结果时的网络抖动（超时、网关 502、空响应）不能让整次打码作废：题目还在打码方
// 那边解着。线上就是因为一次 res.php 超时，把一次本可继续的注册直接判了失败。
func TestTwoCaptchaPollSurvivesTransportErrors(t *testing.T) {
	fastPolling(t)
	submit := &script{steps: []func() (*http.Response, error){ok(`{"status":1,"request":"ID1"}`)}}
	result := &script{steps: []func() (*http.Response, error){
		netErr("context deadline exceeded (Client.Timeout exceeded while awaiting headers)"),
		ok(`{"status":0,"request":"CAPCHA_NOT_READY"}`),
		status(502, "<html>Bad Gateway</html>"),
		status(200, ""),
		ok("CAPCHA_NOT_READY"), // 纯文本格式也要认
		ok(`{"status":1,"request":"TOKEN-OK"}`),
	}}
	var logs []string
	tc := twoCaptchaWith(submit, result)
	tc.Log = func(f string, a ...any) { logs = append(logs, f) }

	token, err := tc.SolveFunCaptcha(context.Background(), "pk", "https://page", "https://surl", "blob", "ua")
	if err != nil || token != "TOKEN-OK" {
		t.Fatalf("应挺过网络抖动拿到 token，got token=%q err=%v", token, err)
	}
	if result.count() != 6 {
		t.Fatalf("应轮询 6 次，实际 %d 次", result.count())
	}
	warned := 0
	for _, l := range logs {
		if strings.Contains(l, "网络异常") {
			warned++
		}
	}
	if warned != 1 {
		t.Fatalf("网络异常只应提示一次，实际 %d 次", warned)
	}
}

// 打码方明确报的业务错误仍然要立刻返回，不能被当成网络抖动一直重试。
func TestTwoCaptchaDefinitiveErrorStillFails(t *testing.T) {
	fastPolling(t)
	submit := &script{steps: []func() (*http.Response, error){ok(`{"status":1,"request":"ID1"}`)}}
	result := &script{steps: []func() (*http.Response, error){ok(`{"status":0,"request":"ERROR_ZERO_BALANCE"}`)}}
	_, err := twoCaptchaWith(submit, result).SolveFunCaptcha(context.Background(), "pk", "https://page", "", "", "")
	if err == nil || !strings.Contains(err.Error(), "ERROR_ZERO_BALANCE") {
		t.Fatalf("业务错误应原样返回，got %v", err)
	}
	if errors.Is(err, errTransport) {
		t.Fatal("业务错误不应被标成网络错误")
	}
	if result.count() != 1 {
		t.Fatalf("业务错误应立刻返回，不应继续轮询；实际轮询 %d 次", result.count())
	}
}

func TestTwoCaptchaSubmitRetriesTransportError(t *testing.T) {
	fastPolling(t)
	submit := &script{steps: []func() (*http.Response, error){
		netErr("connection reset by peer"),
		status(503, "busy"),
		ok(`{"status":1,"request":"ID1"}`),
	}}
	result := &script{steps: []func() (*http.Response, error){ok(`{"status":1,"request":"TOKEN"}`)}}
	token, err := twoCaptchaWith(submit, result).SolveHCaptcha(context.Background(), "sitekey", "https://page", "", "")
	if err != nil || token != "TOKEN" {
		t.Fatalf("提交遇到网络错误应重发后成功，got token=%q err=%v", token, err)
	}
	if submit.count() != 3 {
		t.Fatalf("应提交 3 次，实际 %d 次", submit.count())
	}
}

func TestTwoCaptchaSubmitGivesUpAfterRetries(t *testing.T) {
	fastPolling(t)
	submit := &script{steps: []func() (*http.Response, error){netErr("dial tcp: i/o timeout")}}
	result := &script{steps: []func() (*http.Response, error){ok(`{"status":1,"request":"TOKEN"}`)}}
	_, err := twoCaptchaWith(submit, result).SolveTurnstile(context.Background(), "sitekey", "https://page", "", "")
	if !errors.Is(err, errTransport) {
		t.Fatalf("一直提交不上应返回网络错误，got %v", err)
	}
	if submit.count() != submitTries {
		t.Fatalf("应尝试 %d 次，实际 %d 次", submitTries, submit.count())
	}
	if result.count() != 0 {
		t.Fatal("任务没提交成功就不该去取结果")
	}
}

// 任务被取消时要返回取消本身，而不是包装成“网络异常”继续重试。
func TestTwoCaptchaCancelIsNotTransportError(t *testing.T) {
	fastPolling(t)
	ctx, cancel := context.WithCancel(context.Background())
	submit := &script{steps: []func() (*http.Response, error){ok(`{"status":1,"request":"ID1"}`)}}
	result := &script{steps: []func() (*http.Response, error){func() (*http.Response, error) {
		cancel()
		return nil, context.Canceled
	}}}
	_, err := twoCaptchaWith(submit, result).SolveFunCaptcha(ctx, "pk", "https://page", "", "", "")
	if !errors.Is(err, context.Canceled) || errors.Is(err, errTransport) {
		t.Fatalf("取消应返回 context.Canceled 且不算网络错误，got %v", err)
	}
	if result.count() != 1 {
		t.Fatalf("取消后不应继续轮询，实际轮询 %d 次", result.count())
	}
}

func yesCaptchaWith(create, result *script) *YesCaptcha {
	return &YesCaptcha{Key: "k", Proxy: "http://user:pass@1.2.3.4:8080", Client: &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/createTask") {
			return create.next()
		}
		return result.next()
	})}}
}

func TestYesCaptchaWaitSurvivesTransportErrors(t *testing.T) {
	fastPolling(t)
	create := &script{steps: []func() (*http.Response, error){
		netErr("EOF"),
		ok(`{"errorId":0,"taskId":"T1"}`),
	}}
	result := &script{steps: []func() (*http.Response, error){
		netErr("context deadline exceeded (Client.Timeout exceeded while awaiting headers)"),
		ok(`{"errorId":0,"status":"processing"}`),
		status(504, "gateway timeout"),
		ok(`{"errorId":0,"status":"ready","solution":{"token":"YES-TOKEN"}}`),
	}}
	token, err := yesCaptchaWith(create, result).SolveFunCaptcha(context.Background(), "pk", "https://page", "https://surl", "blob", "ua")
	if err != nil || token != "YES-TOKEN" {
		t.Fatalf("应挺过网络抖动拿到 token，got token=%q err=%v", token, err)
	}
	if create.count() != 2 || result.count() != 4 {
		t.Fatalf("调用次数不对: create=%d result=%d", create.count(), result.count())
	}
}

func TestYesCaptchaDefinitiveErrorStillFails(t *testing.T) {
	fastPolling(t)
	create := &script{steps: []func() (*http.Response, error){ok(`{"errorId":0,"taskId":"T1"}`)}}
	result := &script{steps: []func() (*http.Response, error){
		ok(`{"errorId":1,"errorCode":"ERROR_CAPTCHA_UNSOLVABLE","errorDescription":"验证码未能识别"}`),
	}}
	_, err := yesCaptchaWith(create, result).SolveFunCaptcha(context.Background(), "pk", "https://page", "", "", "")
	if err == nil || !strings.Contains(err.Error(), "ERROR_CAPTCHA_UNSOLVABLE") || errors.Is(err, errTransport) {
		t.Fatalf("业务错误应原样返回且不算网络错误，got %v", err)
	}
	if result.count() != 1 {
		t.Fatalf("业务错误应立刻返回，实际轮询 %d 次", result.count())
	}
}
