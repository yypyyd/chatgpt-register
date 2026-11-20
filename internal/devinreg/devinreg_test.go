package devinreg

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	http "github.com/bogdanfinn/fhttp"
)

// urlErr 模拟 tls-client 返回的 *url.Error 形态（包装 net 错误）。
type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

func TestRetryableTransportErr(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"连接被重置", errors.New(`Post "https://app.devin.ai/x": read tcp 10.0.0.2:1234->52.85.1.1:443: wsarecv: An existing connection was forcibly closed by the remote host.`), true},
		{"等响应头超时", fmt.Errorf(`Post "https://app.devin.ai/api/auth1/email/complete": %w`, timeoutErr{}), true},
		{"客户端超时文本", errors.New(`Post "https://app.devin.ai/api/auth1/email/complete": context deadline exceeded (Client.Timeout exceeded while awaiting headers)`), true},
		{"EOF", errors.New("unexpected EOF"), true},
		{"代理连接失败", errors.New("proxyconnect tcp: dial tcp 128.14.147.102:19382: connection refused"), true},
		{"DNS 失败", errors.New("dial tcp: lookup app.devin.ai: no such host"), true},
		{"任务被取消", context.Canceled, false},
		{"业务 4xx 文本", errors.New("Devin 验证码注册失败（HTTP 400）: invalid code"), false},
		{"其它业务错误", errors.New("该邮箱已注册 Devin 账号"), false},
	}
	for _, tc := range cases {
		if got := retryableTransportErr(tc.err); got != tc.want {
			t.Errorf("%s: retryableTransportErr=%v want %v (err=%v)", tc.name, got, tc.want, tc.err)
		}
	}
}

func TestRetryableTransportErrNetTimeout(t *testing.T) {
	var err error = &net.OpError{Op: "read", Net: "tcp", Err: timeoutErr{}}
	if !retryableTransportErr(err) {
		t.Fatalf("net.OpError 超时应该可重试")
	}
}

// 空代理必须视作可用（未启用代理渠道时走直连）。
func TestProbeProxyEmptyProxy(t *testing.T) {
	if err := ProbeProxy(context.Background(), "  ", time.Second); err != nil {
		t.Fatalf("空代理应直接通过，得到 %v", err)
	}
}

// 死节点必须快速失败，而不是挂到注册超时。
func TestProbeProxyDeadNode(t *testing.T) {
	// 127.0.0.1:1 必然拒绝连接。
	start := time.Now()
	err := ProbeProxy(context.Background(), "socks5://127.0.0.1:1", 5*time.Second)
	if err == nil {
		t.Fatalf("死节点应返回错误")
	}
	if !strings.Contains(err.Error(), "代理不可用") {
		t.Fatalf("错误信息应标明代理不可用，得到 %v", err)
	}
	if time.Since(start) > 4*time.Second {
		t.Fatalf("死节点判定过慢: %v", time.Since(start))
	}
}

// doRetry 在传输层失败时应重试到上限后返回错误，且每次都用新 body。
func TestDoRetryExhausts(t *testing.T) {
	c, err := newClient(Input{Proxy: "socks5://127.0.0.1:1"})
	if err != nil {
		t.Fatalf("newClient: %v", err)
	}
	var logs int
	c.in.Log = func(string, ...any) { logs++ }

	calls := 0
	_, _, err = c.doRetry(context.Background(), "单元测试", func() (*http.Request, error) {
		calls++
		return http.NewRequestWithContext(context.Background(), http.MethodGet, origin+"/", nil)
	})
	if err == nil {
		t.Fatalf("应返回错误")
	}
	if calls != requestAttempts {
		t.Fatalf("重试次数 = %d，期望 %d", calls, requestAttempts)
	}
	if logs != requestAttempts-1 {
		t.Fatalf("重试日志条数 = %d，期望 %d", logs, requestAttempts-1)
	}
	if !strings.Contains(err.Error(), "已重试") {
		t.Fatalf("错误信息应标注已重试，得到 %v", err)
	}
}
