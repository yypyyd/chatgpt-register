package adobeproducer

import (
	"context"
	"sync"

	"chatgpt-register/internal/adobereg"
)

// demotePrimaryAfter 主打码服务的 Arkose token 连续被 Adobe 拒绝这么多次（中间一次都没
// 被接受过）之后，后续注册不再先试它，直接用备用打码。
const demotePrimaryAfter = 2

// solverStats 记录主打码服务产出的 Arkose token 在 Adobe 那边的下场，在同一进程的各次
// 注册之间共享（每次注册都会新建一个 captchaFallback，单靠它记不住历史）。
//
// 背景：设置里要求优先用 YesCaptcha。但截至 2026-11 的实测里，它返回的 Arkose token
// 提交给 Adobe 建号接口后全部被判 captcha_required（12 次无一通过），YesCaptcha 自己的
// 文档也把 FunCaptcha token 类型标成“暂时不推荐使用、没有稳定的方案”。每次都先试它，
// 等于每个需要打码的注册先白等一两分钟、白挨一次拒绝。这里不改“优先 YesCaptcha”的
// 默认顺序，只在它被证明当前不可用时自动让位；它的 token 哪天被接受了，计数清零、
// 恢复优先。
type solverStats struct {
	mu             sync.Mutex
	primaryRejects int
}

// primaryRejected 记一次“主打码的 token 被 Adobe 拒绝”，返回当前连续被拒次数。
func (s *solverStats) primaryRejected() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.primaryRejects++
	return s.primaryRejects
}

// primaryAccepted 主打码的 token 被 Adobe 接受了：清零，恢复优先使用。
func (s *solverStats) primaryAccepted() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.primaryRejects = 0
	s.mu.Unlock()
}

// primaryStreak 返回主打码 token 当前连续被拒的次数。
func (s *solverStats) primaryStreak() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.primaryRejects
}

// captchaFallback 先走主打码服务（YesCaptcha），失败后自动切换到备用
// （2Captcha + 公网代理）。这样设置里可以优先使用 YesCaptcha，同时不放弃
// 已经验证可用的 2Captcha 组合。
type captchaFallback struct {
	primary   adobereg.CaptchaSolver
	secondary adobereg.CaptchaSolver
	logf      func(string, ...any)
	stats     *solverStats

	// demotedStreak 非零表示本次注册一开始就跳过了主打码服务（它的 token 已连续被拒
	// 这么多次）。只在真正需要打码时提示一次，不需要打码的注册不会看到这行日志。
	demotedStreak int

	mu            sync.Mutex
	secondaryOnly bool
	lastPrimary   bool // 最近一个 token 是不是主打码服务给的
}

// newCaptchaFallback 为一次注册组装“主 + 备用”打码器。主打码的 token 最近连续被 Adobe
// 拒绝时，这次注册直接从备用开始（原因见 solverStats）。
func newCaptchaFallback(primary, secondary adobereg.CaptchaSolver, logf func(string, ...any), stats *solverStats) *captchaFallback {
	fb := &captchaFallback{primary: primary, secondary: secondary, logf: logf, stats: stats}
	if n := stats.primaryStreak(); n >= demotePrimaryAfter {
		fb.secondaryOnly, fb.demotedStreak = true, n
	}
	return fb
}

// 编译期确认实现了注册流程的反馈接口。它是靠类型断言按需探测的，签名一旦对不上，断言
// 只会悄悄失败——“token 被拒后换一家打码”就不声不响地失效了。
var _ adobereg.SolverFeedback = (*captchaFallback)(nil)

// TokenRejected 在打码服务给的 token 被 Adobe 拒绝后调用，后续直接走备用。
// 返回这次调用是否真的换了打码服务：已经在用备用、或根本没配备用时返回 false，
// 调用方据此决定要不要提示“已切换”。
func (f *captchaFallback) TokenRejected() bool {
	f.mu.Lock()
	fromPrimary := f.lastPrimary
	switched := !f.secondaryOnly && f.secondary != nil
	f.secondaryOnly = true
	f.mu.Unlock()
	if fromPrimary {
		f.stats.primaryRejected()
	}
	return switched
}

// TokenAccepted 在打码服务给的 token 被 Adobe 接受（账号建成）后调用。
func (f *captchaFallback) TokenAccepted() {
	f.mu.Lock()
	fromPrimary := f.lastPrimary
	f.mu.Unlock()
	if fromPrimary {
		f.stats.primaryAccepted()
	}
}

func (f *captchaFallback) useSecondaryOnly() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.secondaryOnly && f.secondary != nil
}

func (f *captchaFallback) setLastPrimary(v bool) {
	f.mu.Lock()
	f.lastPrimary = v
	f.mu.Unlock()
}

// takeDemotedNote 取出“主打码被跳过”的提示并清掉，保证一次注册里只提示一次。
func (f *captchaFallback) takeDemotedNote() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := f.demotedStreak
	f.demotedStreak = 0
	return n
}

func (f *captchaFallback) SolveFunCaptcha(ctx context.Context, publicKey, pageURL, surl, blob, userAgent string) (string, error) {
	if f.useSecondaryOnly() {
		if n := f.takeDemotedNote(); n > 0 {
			f.logf("主打码服务的 Arkose token 已连续 %d 次被 Adobe 拒绝，本次直接用备用打码服务", n)
		} else {
			f.logf("使用备用打码服务解 Arkose")
		}
		f.setLastPrimary(false)
		return f.secondary.SolveFunCaptcha(ctx, publicKey, pageURL, surl, blob, userAgent)
	}
	token, err := f.primary.SolveFunCaptcha(ctx, publicKey, pageURL, surl, blob, userAgent)
	if err == nil {
		f.setLastPrimary(true)
		return token, nil
	}
	if f.secondary == nil {
		return "", err
	}
	f.logf("主打码服务失败，自动切换备用打码: %v", err)
	f.setLastPrimary(false)
	return f.secondary.SolveFunCaptcha(ctx, publicKey, pageURL, surl, blob, userAgent)
}

func (f *captchaFallback) SolveHCaptcha(ctx context.Context, sitekey, pageURL, rqdata, userAgent string) (string, error) {
	if f.useSecondaryOnly() {
		return f.secondary.SolveHCaptcha(ctx, sitekey, pageURL, rqdata, userAgent)
	}
	token, err := f.primary.SolveHCaptcha(ctx, sitekey, pageURL, rqdata, userAgent)
	if err == nil {
		return token, nil
	}
	if f.secondary == nil {
		return "", err
	}
	f.logf("主打码服务失败，自动切换备用打码: %v", err)
	return f.secondary.SolveHCaptcha(ctx, sitekey, pageURL, rqdata, userAgent)
}
