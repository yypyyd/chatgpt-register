package adobeproducer

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// fakeSolver 记录被调用的次数，并按预设返回 token 或错误。
type fakeSolver struct {
	name  string
	err   error
	calls int
}

func (s *fakeSolver) SolveFunCaptcha(context.Context, string, string, string, string, string) (string, error) {
	s.calls++
	if s.err != nil {
		return "", s.err
	}
	return s.name + "-token", nil
}

func (s *fakeSolver) SolveHCaptcha(context.Context, string, string, string, string) (string, error) {
	s.calls++
	if s.err != nil {
		return "", s.err
	}
	return s.name + "-token", nil
}

// newFallback 与 producer.captchaSolver 一样，为一次注册新建打码器。
func newFallback(stats *solverStats, primary, secondary *fakeSolver, logs *[]string) *captchaFallback {
	return newCaptchaFallback(primary, secondary, func(f string, a ...any) { *logs = append(*logs, f) }, stats)
}

func solve(t *testing.T, fb *captchaFallback) string {
	t.Helper()
	token, err := fb.SolveFunCaptcha(context.Background(), "pk", "url", "surl", "blob", "ua")
	if err != nil {
		t.Fatalf("SolveFunCaptcha: %v", err)
	}
	return token
}

// 主打码的 token 被 Adobe 拒绝后：本次注册改用备用；连续被拒够次数后，后面的注册
// 一上来就用备用，不再每次白等主打码。
func TestPrimaryDemotedAfterConsecutiveRejections(t *testing.T) {
	stats := &solverStats{}
	primary, secondary := &fakeSolver{name: "primary"}, &fakeSolver{name: "secondary"}
	var logs []string

	for reg := 1; reg <= demotePrimaryAfter; reg++ {
		fb := newFallback(stats, primary, secondary, &logs)
		if got := solve(t, fb); got != "primary-token" {
			t.Fatalf("第 %d 次注册：还没被证明不可用时应先用主打码，got %q", reg, got)
		}
		fb.TokenRejected() // Adobe 拒绝了这枚 token
		if got := solve(t, fb); got != "secondary-token" {
			t.Fatalf("第 %d 次注册：token 被拒后同一次注册应改用备用，got %q", reg, got)
		}
		fb.TokenRejected() // 备用的 token 被拒不应算到主打码头上
	}
	if stats.primaryStreak() != demotePrimaryAfter {
		t.Fatalf("主打码连续被拒次数应为 %d，got %d", demotePrimaryAfter, stats.primaryStreak())
	}

	// 之后的注册：直接用备用，主打码一次都不该再被调用。
	before := primary.calls
	logs = nil
	fb := newFallback(stats, primary, secondary, &logs)
	if got := solve(t, fb); got != "secondary-token" {
		t.Fatalf("主打码已被证明不可用，应直接用备用，got %q", got)
	}
	solve(t, fb)
	if primary.calls != before {
		t.Fatalf("降级后不应再调用主打码，多调用了 %d 次", primary.calls-before)
	}
	noted := 0
	for _, l := range logs {
		if strings.Contains(l, "连续") {
			noted++
		}
	}
	if noted != 1 {
		t.Fatalf("“主打码被跳过”的提示在一次注册里只应出现一次，got %d", noted)
	}
}

// 主打码的 token 只要被接受一次，就说明它又能用了：计数清零，恢复优先。
func TestPrimaryAcceptanceResetsDemotion(t *testing.T) {
	stats := &solverStats{}
	primary, secondary := &fakeSolver{name: "primary"}, &fakeSolver{name: "secondary"}
	var logs []string

	fb := newFallback(stats, primary, secondary, &logs)
	solve(t, fb)
	fb.TokenRejected()
	if stats.primaryStreak() != 1 {
		t.Fatalf("被拒一次后计数应为 1，got %d", stats.primaryStreak())
	}

	fb = newFallback(stats, primary, secondary, &logs)
	if got := solve(t, fb); got != "primary-token" {
		t.Fatalf("只被拒一次还不到降级门槛，应仍先用主打码，got %q", got)
	}
	fb.TokenAccepted()
	if stats.primaryStreak() != 0 {
		t.Fatalf("主打码 token 被接受后计数应清零，got %d", stats.primaryStreak())
	}
}

// 备用打码的 token 被接受/被拒，都不应影响对主打码的统计。
func TestSecondaryOutcomeDoesNotTouchPrimaryStats(t *testing.T) {
	stats := &solverStats{}
	stats.primaryRejected()
	primary := &fakeSolver{name: "primary", err: errors.New("ERROR_CAPTCHA_UNSOLVABLE")}
	secondary := &fakeSolver{name: "secondary"}
	var logs []string

	fb := newFallback(stats, primary, secondary, &logs)
	if got := solve(t, fb); got != "secondary-token" {
		t.Fatalf("主打码报错应自动回退备用，got %q", got)
	}
	fb.TokenAccepted() // 被接受的是备用的 token
	if stats.primaryStreak() != 1 {
		t.Fatalf("备用 token 被接受不应清掉主打码的被拒计数，got %d", stats.primaryStreak())
	}
	fb.TokenRejected() // 被拒的也是备用的 token
	if stats.primaryStreak() != 1 {
		t.Fatalf("备用 token 被拒不应算到主打码头上，got %d", stats.primaryStreak())
	}
}

// 只配了一家打码时没有“备用”可切：TokenRejected 不应让它无码可用，也不应谎报“已切换”。
func TestSingleSolverKeepsWorkingAfterRejection(t *testing.T) {
	stats := &solverStats{}
	primary := &fakeSolver{name: "primary"}
	var logs []string
	fb := &captchaFallback{primary: primary, stats: stats, logf: func(f string, a ...any) { logs = append(logs, f) }}
	solve(t, fb)
	if fb.TokenRejected() {
		t.Fatal("没有备用打码可切时，TokenRejected 应返回 false")
	}
	if got := solve(t, fb); got != "primary-token" {
		t.Fatalf("没有备用打码时应继续用唯一的这家，got %q", got)
	}
}

// TokenRejected 的返回值要如实反映“这次有没有真的换打码服务”：第一次被拒确实换了；
// 已经在用备用时再被拒，没有可换的了。线上日志曾在备用的 token 被拒时仍提示
// “后续改用备用打码服务”，就是因为没区分这两种情况。
func TestTokenRejectedReportsWhetherItSwitched(t *testing.T) {
	stats := &solverStats{}
	primary, secondary := &fakeSolver{name: "primary"}, &fakeSolver{name: "secondary"}
	var logs []string
	fb := newFallback(stats, primary, secondary, &logs)

	solve(t, fb) // 主打码给的 token
	if !fb.TokenRejected() {
		t.Fatal("主打码的 token 被拒、且有备用可切：应返回 true")
	}
	solve(t, fb) // 备用给的 token
	if fb.TokenRejected() {
		t.Fatal("已经在用备用了，再被拒没有可切的：应返回 false")
	}

	// 一上来就因为降级而直接用备用的注册，同样没有可切的。
	demoted := &solverStats{}
	for i := 0; i < demotePrimaryAfter; i++ {
		demoted.primaryRejected()
	}
	fb = newFallback(demoted, primary, secondary, &logs)
	solve(t, fb)
	if fb.TokenRejected() {
		t.Fatal("降级后本来就在用备用，被拒时应返回 false")
	}
}

func TestSolverStatsNilSafe(t *testing.T) {
	var s *solverStats
	s.primaryAccepted()
	if s.primaryRejected() != 0 || s.primaryStreak() != 0 {
		t.Fatal("nil 统计对象应安全返回零值")
	}
}
