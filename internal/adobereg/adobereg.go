package adobereg

import (
	"context"
	cryptorand "crypto/rand"
	"fmt"
	"math/big"
	"strings"
)

const userAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/150.0.0.0 Safari/537.36"

type Input struct {
	Email     string
	Password  string
	FirstName string
	LastName  string
	Proxy     string
	Headless  bool
	// Engine 为 "browser" 时走旧的 Chromium 流程；默认（或 "protocol"）走纯协议。
	Engine string

	// WaitCode 返回 Adobe 发到邮箱的 6 位邮箱验证码（访问 Firefly 时触发）。
	WaitCode func(ctx context.Context) (string, error)
	Log      func(format string, a ...any)
	SaveShot func(png []byte)

	// ResetCodeBaseline 可选：把「只认此刻之后的新验证码」基线重置为当前时间，
	// 用于过 ride 身份核验前，避免 WaitCode 误取注册阶段的旧验证码。为空则忽略。
	ResetCodeBaseline func()

	// Captcha 可选：注册中弹出 hCaptcha 图形验证时用它打码。为空则弹验证码直接判失败。
	Captcha CaptchaSolver

	// RerollOnArkose 为 true 时：Arkose 真出题就放弃本次会话、换一条代理重开，而不是去
	// 打码。Arkose 是否出题基本是“按会话+IP 碰运气”，实测打码极少解得开，换个新会话再碰
	// 一次“免题”往往比死磕打码更快、成功率更高。此时账号还没创建，重开不会浪费邮箱。
	RerollOnArkose bool

	// Trace 可选：排障用的详细跟踪输出（接口返回、页面状态变化）。生产环境留空，
	// 不会写进账号日志；联网诊断时接到标准输出，用来核对 Adobe 页面的真实行为。
	Trace func(format string, a ...any)
}

// CaptchaSolver 解 hCaptcha / Arkose FunCaptcha 并返回 token（由打码服务实现，如 2Captcha）。
type CaptchaSolver interface {
	SolveHCaptcha(ctx context.Context, sitekey, pageURL, rqdata, userAgent string) (string, error)
	SolveFunCaptcha(ctx context.Context, publicKey, pageURL, surl, blob, userAgent string) (string, error)
}

// SolverFeedback 是 CaptchaSolver 可以选择实现的反馈接口：注册流程把每枚 Arkose token
// 在 Adobe 那边的实际下场告诉打码方。打码服务“返回了 token”不代表 Adobe 认它——建号
// 接口会向 Arkose 复核，不通过就回 captcha_required。多家打码并用时靠这个反馈决定
// 后面用谁。
type SolverFeedback interface {
	// TokenRejected 刚才那枚 token 被 Adobe 拒绝了。返回 true 表示后续会换一家打码服务。
	TokenRejected() bool
	// TokenAccepted 刚才那枚 token 被 Adobe 接受了（账号已建成）。
	TokenAccepted()
}

type Result struct {
	AuthJSON map[string]any `json:"auth_json"`
}

func (in Input) logf(format string, a ...any) {
	if in.Log != nil {
		in.Log(format, a...)
	}
}

func (in Input) tracef(format string, a ...any) {
	if in.Trace != nil {
		in.Trace(format, a...)
	}
}

// Register 完成 Adobe 账号注册并保存登录 Cookie；模型权限和额度由 Adobe 决定。
func Register(ctx context.Context, in Input) (*Result, error) {
	if in.WaitCode == nil {
		return nil, fmt.Errorf("缺少验证码回调")
	}
	if in.Email == "" {
		return nil, fmt.Errorf("缺少邮箱")
	}
	if in.Password == "" {
		in.Password = GenPassword(16)
	}
	if in.FirstName == "" {
		in.FirstName = firstNames[ri(len(firstNames))]
	}
	if in.LastName == "" {
		in.LastName = lastNames[ri(len(lastNames))]
	}
	if strings.EqualFold(strings.TrimSpace(in.Engine), "browser") {
		return registerBrowser(ctx, in)
	}
	return registerProtocol(ctx, in)
}

var firstNames = []string{"Alex", "Jamie", "Taylor", "Jordan", "Casey", "Morgan", "Riley", "Avery", "Quinn", "Parker", "Cameron", "Reese"}
var lastNames = []string{"Ray", "Lee", "Cole", "Reed", "Hunt", "Ford", "Shaw", "Gray", "Vance", "Brooks", "Hayes", "Sloan"}

func ri(n int) int {
	if n <= 0 {
		return 0
	}
	v, err := cryptorand.Int(cryptorand.Reader, big.NewInt(int64(n)))
	if err != nil {
		return 0
	}
	return int(v.Int64())
}

// GenPassword 生成满足 Adobe 密码强度（大小写+数字/符号、>=8 位）的随机密码。
func GenPassword(n int) string {
	const lower = "abcdefghijkmnpqrstuvwxyz"
	const upper = "ABCDEFGHJKLMNPQRSTUVWXYZ"
	const digit = "23456789"
	all := lower + upper + digit
	if n < 12 {
		n = 12
	}
	b := make([]byte, n)
	b[0] = upper[ri(len(upper))]
	b[1] = lower[ri(len(lower))]
	b[2] = digit[ri(len(digit))]
	for i := 3; i < n; i++ {
		b[i] = all[ri(len(all))]
	}
	return string(b)
}

// GenBirthYear 返回一个成年（约 22~45 岁）出生年份，避免年龄限制。
func GenBirthYear() int {
	return 1980 + ri(24) // 1980~2003
}
