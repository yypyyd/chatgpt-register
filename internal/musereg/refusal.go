package musereg

import (
	"errors"
	"fmt"
	"strings"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
)

// refusalRule 是一条「明确拒绝」文案规则（移植自 muse-kit 的 ERROR_RULES）。
// Strong=true 的是"硬拒"三类：建号被拒 / 频率限制 / 邮箱被拒——守门阶段只认它们，
// 避免把普通提示文字误判成失败。
type refusalRule struct {
	Code     string
	Hint     string
	Strong   bool
	Patterns []string
}

var refusalRules = []refusalRule{
	{
		Code: "signup_refused", Strong: true,
		Hint: "Meta 判定该环境不能建号：换出口 IP / 换设备指纹 / 换邮箱域名，别在同一 IP 上重试",
		Patterns: []string{
			"无法创建新账户", "无法创建新的账户", "不能创建新账户", "无法为你创建账户",
			"无法创建账户", "无法创建账号", "不能创建账户", "不能创建账号",
			"can't create a new account", "cannot create a new account",
			"can not create a new account", "couldn't create your account",
			"unable to create your account", "we're unable to create",
			"you're not eligible to create", "账号创建受限",
			// 真实线上文案（2026-12-16 实测，弹窗标题 Something went wrong）：
			// "You aren't able to create an account based on the information you provided."
			"aren't able to create an account", "are not able to create an account",
			"unable to create an account", "couldn't create an account",
			"can't create an account", "cannot create an account",
			"not able to create an account", "not eligible to create an account",
			"无法根据你提供的信息创建账户", "无法根据您提供的信息创建账户",
		},
	},
	{
		Code: "signup_limited", Strong: true,
		Hint: "频率限制：至少冷却 24h 并换 IP，继续打只会把整批 IP 烧掉",
		Patterns: []string{
			"too many attempts", "操作过于频繁", "尝试次数过多",
			"try again later", "请稍后重试", "暂时无法完成此操作",
			"we limit how often", "限制操作频率",
		},
	},
	{
		Code: "email_rejected", Strong: true,
		Hint: "邮箱不可用：换域名（不要用已被标记的 catch-all 域名）",
		Patterns: []string{
			"无法使用该邮箱", "该邮箱不可用", "不是有效的电子邮件",
			"invalid email", "email address is not valid", "enter a valid email",
			"this email can't be used", "this email cannot be used",
			"邮箱地址无效",
		},
	},
	{
		Code: "code_wrong", Strong: false,
		Hint: "验证码不对：核对是不是取到了上一封邮件的码",
		Patterns: []string{
			"验证码不正确", "验证码错误", "代码不正确",
			"incorrect code", "wrong code", "code you entered is incorrect",
			"that code isn't right", "invalid code",
		},
	},
	{
		Code: "proxy_down", Strong: false,
		Hint: "Shifter 会话断了：重新开会话（脚本会自动点重新加载）",
		Patterns: []string{
			"could not be established", "select reload", "connection failed",
			"连接无法建立", "无法建立连接",
		},
	},
}

// RefusalError 表示页面出现了明确的拒绝/失败文案，带上归因码与处理建议。
type RefusalError struct {
	Code    string
	Matched string
	Hint    string
	Text    string // 命中时所在页面的文字片段（便于日志排查）
}

func (e *RefusalError) Error() string {
	msg := fmt.Sprintf("被风控拒绝[%s]: 页面出现 %q", e.Code, e.Matched)
	if e.Hint != "" {
		msg += "；" + e.Hint
	}
	return msg
}

// IsRefusal 判断 err 是否为明确拒绝（支持被包装）。
func IsRefusal(err error) bool {
	var re *RefusalError
	return errors.As(err, &re)
}

// RefusalCode 返回拒绝归因码；不是拒绝返回空串。
func RefusalCode(err error) string {
	var re *RefusalError
	if errors.As(err, &re) {
		return re.Code
	}
	return ""
}

// ErrIPReused 出口 IP 已被用过：同一出口连续建号必被拒，必须先换 IP。
var ErrIPReused = errors.New("出口 IP 已被使用过：换一个代理/换会话再试（同一 IP 连续建号必被拒）")

// normalizeText 统一引号、压空白、转小写；匹配文案前一律先过这里。
func normalizeText(s string) string {
	s = strings.NewReplacer(
		"\u2018", "'", "\u2019", "'", "\u02bc", "'", "\u2032", "'",
		"\u201c", "\"", "\u201d", "\"", "\u00a0", " ",
	).Replace(s)
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}

// classifyRefusalText 在弹窗文本与正文文本里找拒绝文案。
// 弹窗优先：弹窗里命中就算明确报错；正文命中同样认（很多拒绝是整页提示）。
// 返回 (code, 命中的片段, 规则)；没有命中时 rule 为 nil。
func classifyRefusalText(dialogs, bodies []string) (string, string, *refusalRule) {
	norm := func(list []string) []string {
		out := make([]string, 0, len(list))
		for _, s := range list {
			if n := normalizeText(s); n != "" {
				out = append(out, n)
			}
		}
		return out
	}
	dialogs, bodies = norm(dialogs), norm(bodies)

	for i := range refusalRules {
		rule := &refusalRules[i]
		for _, pat := range rule.Patterns {
			p := normalizeText(pat)
			if p == "" {
				continue
			}
			for _, d := range dialogs {
				if strings.Contains(d, p) {
					return rule.Code, pat, rule
				}
			}
			for _, b := range bodies {
				if strings.Contains(b, p) {
					return rule.Code, pat, rule
				}
			}
		}
	}
	return "", "", nil
}

// dialogTextsJS 取可见弹窗（role=dialog/alertdialog/alert）的文字。
// Meta 的拒绝几乎都以弹窗形式出现，优先读它。
const dialogTextsJS = `() => {
	const vis = el => {
		const r = el.getBoundingClientRect();
		const s = getComputedStyle(el);
		return r.width > 4 && r.height > 4 && s.visibility !== 'hidden' &&
		       s.display !== 'none' && parseFloat(s.opacity || '1') > 0.1;
	};
	const out = [];
	for (const sel of ['[role="dialog"]', '[role="alertdialog"]', '[role="alert"]']) {
		for (const el of document.querySelectorAll(sel)) {
			if (!vis(el)) continue;
			const t = (el.innerText || '').trim();
			if (t) out.push(t);
		}
	}
	return out;
}`

// contentFrames 返回承载 muse 内容（以及 Meta 登录回调）的 frame：
// 拒绝弹窗、验证码页、资料页都只可能出现在这些 frame 里，不必扫广告 iframe。
func contentFrames(page *rod.Page) []frameRef {
	out := museFrames(page)
	if cb := findFrameByURL(page, "auth.meta.com"); cb != nil {
		out = append(out, *cb)
	}
	return out
}

// detectRefusal 扫描内容 frame：先看弹窗，再看正文。strongOnly=true 只认硬拒三类。
func detectRefusal(page *rod.Page, strongOnly bool) *RefusalError {
	var dialogs, bodies []string
	frames := contentFrames(page)
	for i := range frames {
		f := &frames[i]
		if v, err := f.eval(dialogTextsJS); err == nil {
			for _, item := range v.Arr() {
				dialogs = append(dialogs, item.Str())
			}
		}
		if t := frameBodyText(f); t != "" {
			bodies = append(bodies, t)
		}
	}
	// 弹窗可能渲染在别的 iframe 里（比如 Meta 自己的子 frame）：所有 frame 都扫一遍弹窗。
	// 正文只取内容 frame + 顶层页，避免把无关 iframe 的文字当页面状态。
	seen := map[proto.PageFrameID]bool{}
	for _, f := range frames {
		seen[f.ID] = true
	}
	for _, f := range allFrames(page) {
		if seen[f.ID] {
			continue
		}
		fr := f
		if v, err := fr.eval(dialogTextsJS); err == nil {
			for _, item := range v.Arr() {
				dialogs = append(dialogs, item.Str())
			}
		}
	}
	if body := bodyText(page); body != "" {
		bodies = append(bodies, body)
	}
	code, matched, rule := classifyRefusalText(dialogs, bodies)
	if rule == nil {
		return nil
	}
	if strongOnly && !rule.Strong {
		return nil
	}
	text := ""
	if len(bodies) > 0 {
		text = trimFields(bodies[0])
	}
	if r := []rune(text); len(r) > 160 {
		text = string(r[:160])
	}
	return &RefusalError{Code: code, Matched: matched, Hint: rule.Hint, Text: text}
}

// refusalFatal 是否应当立刻终止等待：proxy_down 是 Shifter 的临时断线，
// 交给守门/重载流程处理，不当成拒绝。
func refusalFatal(re *RefusalError) bool {
	return re != nil && re.Code != "proxy_down"
}
