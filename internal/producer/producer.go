// Package producer 编排 ChatGPT 账号的批量"生产"。
//
// 规则：维持"母号 + 指定数量的裂变"——每个邮箱先注册主号(母号，用邮箱本身地址)，
// 母号成功后才用 plus addressing 别名(email+001@…)注册裂变子号，每个邮箱最多 1 + FissionCount 个账号。
//
// 目标数量 target 表示本次要成功产出的账号数。注册失败不计入成功，会自动补一个新任务
// 继续注册（"注册失败→注册数量-1→待生产+1"），直到达标或邮箱容量耗尽。
// 母号注册失败时该邮箱不会往下开裂变，下次仍优先重试母号。
//
// 验证码由 mailfetch 从邮箱自动读取，无需人工输入。
package producer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"chatgpt-register/internal/codexreg"
	"chatgpt-register/internal/emailalias"
	"chatgpt-register/internal/mailfetch"
	"chatgpt-register/internal/models"
	"chatgpt-register/internal/prodcore"
	"chatgpt-register/internal/proxypool"

	"gorm.io/gorm"
)

const (
	defaultMaxConcurrency = 2
	defaultFissionCount   = 5
	// 注册失败后的重试冷却（分钟），避免短时间内反复重试触发风控。
	// 可在系统设置 retry_cooldown_min 覆盖，0 = 不冷却。
	defaultRetryCooldownMin = 30
	// 同一个邮箱两次注册之间的最小间隔（分钟）：刚注册完就接着开下一个裂变，
	// 两封验证码邮件挤在一起容易读错/读不到。可在系统设置 mailbox_interval_min
	// 覆盖，0 = 不限。
	defaultMailboxIntervalMin = 5
	// 相邻两个注册任务启动的最小间隔（秒），用来把同时冲出去的任务错开几秒。
	// 它同时是启动速率上限：单个注册约 1 分钟，间隔 S 秒时同时在跑约 60/S 个，
	// 设大了并发就跑不满。可在系统设置 launch_stagger_sec 覆盖，0 = 不错峰。
	defaultLaunchStaggerSec = 5
	// registerAttemptTimeout 单次协议注册的墙钟上限。
	// 需覆盖：Node 伪浏览器执行官方 Sentinel SDK + 页面停留/真人交互合成 + 每轮收码 1 分钟（最多重发一次）+ 建号探针。
	registerAttemptTimeout = 8 * time.Minute
	codePollTimeout        = time.Minute
	codePollInterval       = 5 * time.Second
	// 邮箱服务（Graph）连续 503 等临时错误达到该时长即放弃并自动停用该邮箱。
	mailTempErrGiveUp = 30 * time.Second
	maxLogLines       = 300
	// jobHardTimeout 单个账号任务的硬超时兜底：正常最坏是 3 次换 IP × 8 分钟 + 收码，
	// 超过这个时间还没返回说明某处卡死（如 Node 子进程管道僵死），强制按失败收尾并释放并发槽，
	// 避免整批任务一直挂着「N 在跑」（2026-12-17 出现过 5 个号卡死 1.5 小时以上）。
	jobHardTimeout = 35 * time.Minute
)

// openAI 验证码：6 位数字。
var codeRe = regexp.MustCompile(`\b(\d{6})\b`)

// Config 从系统设置装载的运行参数。
type Config struct {
	MaxConcurrency int
	FissionCount   int
	RetryCooldown  time.Duration // 失败地址的重试冷却时间
	// MailboxInterval 同一邮箱两次注册之间的最小间隔，避免验证码邮件互相干扰
	MailboxInterval time.Duration
	// LaunchStagger 是两个 GPT 注册任务实际启动之间的最小间隔。
	LaunchStagger time.Duration
}

// Progress 生产进度快照，供 /api/produce/status 展示。
type Progress struct {
	Running    bool      `json:"running"`
	Target     int       `json:"target"`
	Pending    int       `json:"pending"`     // 待生产
	RunningNum int       `json:"running_num"` // 在跑
	Registered int       `json:"registered"`  // 已注册(成功)
	Failed     int       `json:"failed"`      // 注册失败(累计)
	Message    string    `json:"message"`
	Error      string    `json:"error"`
	Logs       []string  `json:"logs"`
	UpdatedAt  time.Time `json:"updated_at"`
}

type verificationMailbox interface {
	ListMessages(context.Context, mailfetch.Account, int) ([]mailfetch.Message, error)
	GetMessage(context.Context, mailfetch.Account, string) (mailfetch.Message, error)
}

// Producer 单例，管理一次生产任务的生命周期与进度。
type Producer struct {
	db   *gorm.DB
	mail verificationMailbox

	mu     sync.Mutex
	prog   Progress
	cancel context.CancelFunc
	// gen 标识当前这一轮生产。每次 Start 自增；停止后仍在收尾的旧任务用它判断
	// 自己是否已过期，过期就不再改动新一轮的进度计数/日志（避免"停止后立即重开"时串数）。
	gen uint64

	claimMu  sync.Mutex      // 串行化任务领取
	inflight map[string]uint // email -> mailboxID，正在处理中的任务
	// failed 记录当前仍处于失败态的邮箱（重试成功后会移除）。
	// 只有最终没能注册成功的邮箱才计入失败数——中途重试失败不算。
	failed     map[string]struct{}
	proxies    *proxypool.Manager
	launchMu   sync.Mutex
	lastLaunch time.Time
}

func New(db *gorm.DB, mail *mailfetch.Client, managers ...*proxypool.Manager) *Producer {
	return &Producer{db: db, mail: mail, proxies: proxypool.Select(db, managers...), inflight: map[string]uint{}, failed: map[string]struct{}{}}
}

// Start 启动一次生产（异步）。已在运行则返回错误。
func (p *Producer) Start(target int) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.prog.Running {
		return fmt.Errorf("生产任务已在运行中")
	}
	if target < 1 {
		return fmt.Errorf("生产数量必须 ≥ 1")
	}
	ctx, cancel := context.WithCancel(context.Background())
	p.cancel = cancel
	p.gen++
	gen := p.gen
	// 不清空 inflight：上一轮若刚被停止、仍有零散任务在后台收尾，要保留它们占用的
	// 邮箱，新一轮据此去重，不会对同一个邮箱重复发起注册（否则撞验证码/并发写库）。
	if p.inflight == nil {
		p.inflight = map[string]uint{}
	}
	p.failed = map[string]struct{}{}
	p.prog = Progress{Running: true, Target: target, Pending: target, Message: "初始化…", UpdatedAt: time.Now()}
	go p.run(ctx, target, gen)
	return nil
}

// Stop 请求停止（在跑的账号会跑完，不再开新的）。编排循环会立刻退出并释放"运行中"，
// 剩下在跑的任务在后台收尾，不再阻塞下一次 Start。
func (p *Producer) Stop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cancel != nil {
		p.cancel()
	}
	if p.prog.Running {
		p.prog.Message = "停止中…"
		p.prog.UpdatedAt = time.Now()
	}
}

// Snapshot 返回进度副本。
func (p *Producer) Snapshot() Progress {
	p.mu.Lock()
	defer p.mu.Unlock()
	cp := p.prog
	cp.Logs = append([]string(nil), p.prog.Logs...)
	return cp
}

func (p *Producer) run(ctx context.Context, target int, gen uint64) {
	// 安全兜底：正常路径在编排循环退出后立刻置 Running=false（见下方 markRunStopped），
	// 这里只在异常退出时补一刀，且仅限当前这一轮。
	defer func() {
		p.mu.Lock()
		if p.gen == gen && p.prog.Running {
			p.prog.Running = false
			p.recalcLocked()
			p.prog.UpdatedAt = time.Now()
		}
		p.mu.Unlock()
	}()

	cfg := p.loadConfig()
	staggerSec := int(cfg.LaunchStagger / time.Second)
	p.logf("开始生产，目标 %d 个账号（每邮箱母号+%d 裂变，并发 %d，错峰 %d 秒，引擎=纯协议）",
		target, cfg.FissionCount, cfg.MaxConcurrency, staggerSec)
	limit := cfg.MaxConcurrency
	if target < limit {
		limit = target
	}
	if cfg.LaunchStagger > 0 && limit > 1 {
		est := int(time.Minute / cfg.LaunchStagger)
		if est < 1 {
			est = 1
		}
		if est < limit {
			p.logf("⚠ 错峰 %d 秒偏大：每 %d 秒才启动一个注册，同时在跑约 %d 个，跑不满并发 %d。可在系统设置调小「注册错峰间隔」",
				staggerSec, staggerSec, est, cfg.MaxConcurrency)
		}
	}

	sem := make(chan struct{}, cfg.MaxConcurrency)
	var wg sync.WaitGroup

productionLoop:
	for {
		if ctx.Err() != nil {
			p.logf("已手动停止")
			break
		}
		// 目标只统计"本次生产新产出 + 在跑"，不受库里历史已注册数影响，
		// 否则库里已有 N 个已注册时，再要求生产 ≤N 个会被误判为已完成而不跑。
		done := p.producedThisRun()
		running := p.inflightCount()
		if done+running >= target {
			if running == 0 {
				break
			}
			time.Sleep(500 * time.Millisecond)
			continue
		}

		mb, email, isMother, ok, cooling := p.nextJob(cfg)
		if !ok {
			// 暂无可开的新任务：若还有在跑的，等它们（可能失败后要补）；
			// 若有地址在失败冷却期，等冷却结束后重试；否则容量耗尽
			if p.inflightCount() == 0 {
				if cooling {
					p.setMessage("失败地址冷却中，等待重试…")
					select {
					case <-ctx.Done():
					case <-time.After(15 * time.Second):
					}
					continue
				}
				p.logf("没有更多可用邮箱容量，本次已产出 %d 个", p.producedThisRun())
				break
			}
			time.Sleep(800 * time.Millisecond)
			continue
		}

		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			p.releaseInflight(email)
			break productionLoop
		}
		if !p.waitLaunchSlot(ctx, cfg.LaunchStagger) {
			<-sem
			p.releaseInflight(email)
			break
		}
		wg.Add(1)
		go func(mb models.Mailbox, email string, isMother bool) {
			// sem 可能被「硬超时兜底」和正常返回各释放一次，用 Once 防重复 <-sem。
			var semOnce sync.Once
			releaseSem := func() { semOnce.Do(func() { <-sem }) }
			defer wg.Done()
			defer releaseSem()
			defer func() {
				p.releaseInflight(email)
				p.updateProgress(gen)
			}()
			// 兜底：注册路径 panic 时归一成一次失败，服务继续存活。
			defer func() {
				if r := recover(); r != nil {
					p.markFailed(gen, email)
					msg := fmt.Sprintf("注册异常(panic): %v", r)
					// log 传空，保留 appendLog 实时写入的账号日志
					p.setRegistrationFailed(email, msg, "")
					p.logfGen(gen, "✗ %s %s\n%s", mask(email), msg, debug.Stack())
					p.updateProgress(gen)
				}
			}()
			p.updateProgress(gen)

			// 硬超时兜底：produceOne 卡死时（Node 管道/网络调用不返回等）不可能永远占着并发槽——
			// 到点强制按失败收尾、释放 inflight 与 sem，让编排循环能继续/收工。
			jobDone := make(chan struct{})
			defer close(jobDone)
			go func() {
				select {
				case <-jobDone:
				case <-time.After(jobHardTimeout):
					p.logfGen(gen, "⏱ %s 单账号任务超过 %v 未返回（卡死），强制按失败处理并释放并发槽", mask(email), jobHardTimeout)
					p.markFailed(gen, email)
					p.setRegistrationFailed(email, fmt.Sprintf("注册流程超过 %v 未返回（卡死），已强制结束", jobHardTimeout), "")
					p.releaseInflight(email)
					releaseSem()
					p.updateProgress(gen)
				}
			}()

			if err := p.produceOne(ctx, cfg, mb, email, isMother, gen); err != nil {
				if errors.Is(err, codexreg.ErrAccountTaken) {
					// 账号停用不再重试，也不计为“失败”（属于跳过换号）
					p.logfGen(gen, "⚠ %s 停用（%v），不再重试，换下一个地址", mask(email), err)
				} else if errors.Is(err, codexreg.ErrTermsRejected) {
					// Terms of Use 拒绝为终态，不再重试也不计为“失败”，换下一个地址
					p.logfGen(gen, "⛔ %s Terms of Use 拒绝，标记为不可注册，换下一个地址", mask(email))
				} else {
					// 记为失败态；若后续重试成功会被markSuccess 清除
					p.markFailed(gen, email)
					p.logfGen(gen, "✗ %s 注册失败：%v", mask(email), err)
				}
			} else {
				p.markSuccess(gen, email)
				p.incRegistered(gen)
				p.logfGen(gen, "✓ %s 注册成功", mask(email))
			}
			p.updateProgress(gen)
		}(mb, email, isMother)
	}

	// 编排循环已退出：立刻释放"运行中"，让用户可以马上重新开始；仍在跑的任务在
	// 后台跑完收尾，其结果按 gen 归属，不会写进下一轮的进度。
	p.markRunStopped(gen, ctx.Err() != nil)
	wg.Wait()
	p.finishRun(gen, ctx.Err() != nil)
}

// nextJob 领取下一个要注册的账号：先在所有邮箱补齐母号，再开裂变子号。
// 每个邮箱同一时刻只允许一个在跑任务（避免验证码串号，也保证母号先行）。
// 返回的 cooling 表示当前虽无可领任务，但有地址处于失败冷却期，稍后可重试。
func (p *Producer) nextJob(cfg Config) (models.Mailbox, string, bool, bool, bool) {
	p.claimMu.Lock()
	defer p.claimMu.Unlock()

	cooling := false
	// 临时邮箱自动模式（temp_mail_auto=1）：每开一个新任务就新建一个一次性临时地址。
	// 失败不回池重试——下次会再生成新地址；临时邮箱不走 +别名裂变（每个地址只有自己的收件 JWT）。
	if p.tempMailAuto() {
		if mb, err := p.newTempMailbox(); err == nil {
			p.markInflight(mb.Email, mb.ID)
			return mb, mb.Email, true, true, false
		} else {
			p.logf("⚠ 临时邮箱自动创建失败（回退邮箱池）: %v", err)
		}
	}
	var mailboxes []models.Mailbox
	if err := p.db.Where("status = ?", "verified").Order("id asc").Find(&mailboxes).Error; err != nil {
		return models.Mailbox{}, "", false, false, false
	}

	// Pass 1：母号（邮箱本身地址）未注册成功且该邮箱空闲 → 注册母号
	for _, mb := range mailboxes {
		if p.mailboxBusy(mb.ID) {
			continue
		}
		if p.mailboxUsedRecently(mb.ID, cfg.MailboxInterval) {
			cooling = true // 该邮箱刚跑过，等间隔到了再开下一个
			continue
		}
		if !p.isRegistered(mb.Email) {
			if p.failedRecently(mb.Email, cfg.RetryCooldown) {
				cooling = true // 母号刚失败过，冷却期内不重试
				continue
			}
			p.markInflight(mb.Email, mb.ID)
			return mb, mb.Email, true, true, false
		}
	}

	// Pass 2：母号已成功、该邮箱空闲、裂变未满 → 注册一个新的别名子号
	for _, mb := range mailboxes {
		if p.mailboxBusy(mb.ID) {
			continue
		}
		if p.mailboxUsedRecently(mb.ID, cfg.MailboxInterval) {
			cooling = true
			continue
		}
		if !p.isRegistered(mb.Email) {
			continue
		}
		if isTempMailbox(mb) {
			continue // 临时邮箱不做 +别名裂变（子号需要单独的新地址）
		}
		if p.fissionCount(mb) >= cfg.FissionCount {
			continue
		}
		alias, aliasCooling := p.nextFissionEmail(mb.Email, cfg.RetryCooldown)
		if aliasCooling {
			cooling = true
		}
		if alias == "" {
			continue
		}
		p.markInflight(alias, mb.ID)
		return mb, alias, false, true, false
	}
	return models.Mailbox{}, "", false, false, cooling
}

// tempMailAuto 是否开启「临时邮箱自动注册」（系统设置 temp_mail_auto）。
func (p *Producer) tempMailAuto() bool {
	switch strings.ToLower(strings.TrimSpace(p.getSetting("temp_mail_auto"))) {
	case "1", "true", "on", "yes":
		return true
	}
	return false
}

// isTempMailbox 判断邮箱是否为临时邮箱（Provider=temp-mail 或 ClientID 是 API 基址）。
func isTempMailbox(mb models.Mailbox) bool {
	return mailfetch.IsTempMail(mailfetch.Account{
		Email: mb.Email, ClientID: mb.ClientID, RefreshToken: mb.RefreshToken,
		Password: mb.Password, Provider: mb.Provider,
	})
}

// newTempMailbox 调临时邮箱 API 新建一个随机地址并入库（Provider=temp-mail、verified），
// 供本次注册当母号使用（实现见 prodcore.NewTempMailbox，各渠道共用）。
func (p *Producer) newTempMailbox() (models.Mailbox, error) {
	return prodcore.NewTempMailbox(p.db, p.getSetting, "临时邮箱（自动）")
}

// produceOne 完整生产一个账号：注册 ChatGPT → 保存账号凭据 → 入库。
func (p *Producer) produceOne(ctx context.Context, cfg Config, mb models.Mailbox, email string, isMother bool, gen uint64) error {
	password := codexreg.GenPassword(16)
	note := ""
	if !isMother {
		note = "裂变(" + mb.Email + ")"
	}
	p.upsert(models.Registration{
		Email: email, MailboxID: mb.ID, Password: password,
		Status: "registering", IsMother: isMother, Note: note,
	})

	var logMu sync.Mutex
	var logBuf strings.Builder
	var existing models.Registration
	if err := p.db.Select("log").Where("email = ?", email).First(&existing).Error; err == nil && strings.TrimSpace(existing.Log) != "" {
		logBuf.WriteString(existing.Log)
		if !strings.HasSuffix(existing.Log, "\n") {
			logBuf.WriteString("\n")
		}
		logBuf.WriteString(time.Now().Format("2006-01-02 15:04:05") + " --- 新一轮注册尝试 ---\n")
	}
	appendLog := func(line string) {
		logMu.Lock()
		logBuf.WriteString(time.Now().Format("2006-01-02 15:04:05") + " " + line + "\n")
		snapshot := logBuf.String()
		logMu.Unlock()
		// 实时写库，注册中的账号也能在弹窗里看到执行日志
		p.db.Model(&models.Registration{}).Where("email = ?", email).Update("log", snapshot)
	}

	// Allocate after the worker has a concurrency/launch slot. Preserve the
	// API's session parameters for the complete registration attempt.
	const maxIPAttempts = 3
	lease, proxyErr := p.proxies.Acquire(ctx, "chatgpt", registerAttemptTimeout)
	if proxyErr != nil {
		appendLog("代理分配失败：" + proxyErr.Error())
		p.setRegistrationFailed(email, proxyErr.Error(), logBuf.String())
		return proxyErr
	}
	canRotate := lease.Proxy != ""
	attempts := 1
	if canRotate {
		attempts = maxIPAttempts
	}

	// 代理隧道瞬断（ERR_TUNNEL_CONNECTION_FAILED 等）换出口重试通常可恢复，
	// 独立于换 IP 重试计数，最多 maxNetRetries 次。
	const maxNetRetries = 2
	netRetry := 0
	var res *codexreg.Result
	var err error
	firstAttempt := true
	for attempt := 1; attempt <= attempts; attempt++ {
		if !firstAttempt {
			lease, err = p.proxies.Acquire(ctx, "chatgpt", registerAttemptTimeout)
			if err != nil {
				break
			}
		}
		firstAttempt = false
		if attempt > 1 {
			appendLog(fmt.Sprintf("♻ 分配新代理会话后第 %d/%d 次重试", attempt, attempts))
		}
		since := time.Now().Add(-30 * time.Second)
		in := codexreg.Input{
			Email:       email,
			Password:    password,
			Proxy:       lease.Proxy,
			AccountType: p.accountType(),
			Log: func(f string, a ...any) {
				msg := fmt.Sprintf(f, a...)
				appendLog(msg)
				p.logfGen(gen, "%s", "  "+mask(email)+" "+msg)
			},
			FetchCode: func(ctx context.Context, after time.Time) (string, error) {
				if after.After(since) {
					return p.fetchCode(ctx, mb, after)
				}
				return p.fetchCode(ctx, mb, since)
			},
		}
		proxyCtx, cancelProxy := lease.Context(ctx)
		attemptCtx, cancelAttempt := context.WithTimeout(proxyCtx, registerAttemptTimeout)
		res, err = codexreg.Register(attemptCtx, in)
		cancelAttempt()
		cancelProxy()
		if err == nil {
			break
		}
		// IP 被拦才换出口。registration_disallowed 是建号策略拒绝，换 IP 只会再发验证码。
		if errors.Is(err, codexreg.ErrIPBlocked) &&
			canRotate && attempt < attempts && ctx.Err() == nil {
			continue
		}
		if isTransientNetErr(err) && netRetry < maxNetRetries && ctx.Err() == nil {
			netRetry++
			appendLog(fmt.Sprintf("♻ 网络/代理瞬断（%v），更换出口后第 %d/%d 次重试", err, netRetry, maxNetRetries))
			attempt-- // 不占用 Terms 重试次数
			continue
		}
		break
	}
	if err != nil {
		switch {
		case errors.Is(err, codexreg.ErrAccountTaken):
			appendLog("⚠ 停用（账号不存在或已被删除/停用），不再重试，换下一个地址继续")
			p.setRegistrationStatus(email, "already_registered", "停用："+err.Error(), logBuf.String())
			return err
		case errors.Is(err, codexreg.ErrEmailExists):
			appendLog("⚠ OpenAI 返回 user_already_exists（Outlook plus 常被归一到母号），本地址不再重试")
			p.setRegistrationStatus(email, "register_rejected", "user_already_exists："+err.Error(), logBuf.String())
			return err
		case errors.Is(err, codexreg.ErrTermsRejected):
			appendLog("⛔ OpenAI 拒绝建号（registration_disallowed / Terms），不再换 IP 重试")
			p.setRegistrationStatus(email, "register_rejected", "registration_disallowed："+err.Error(), logBuf.String())
			return err
		case errors.Is(err, codexreg.ErrIPBlocked):
			if canRotate {
				appendLog("🛡 多次更换住宅 IP 仍被拦截（Cloudflare / 提交无响应），本轮放弃，稍后重试")
			} else {
				appendLog("🛡 出口 IP 被拦截（Cloudflare / 提交无响应）。当前为直连或固定出口，请开启代理池；本轮放弃，稍后重试")
			}
			p.setRegistrationFailed(email, "出口 IP 被拦截："+err.Error(), logBuf.String())
			return err
		default:
			appendLog("✗ 失败: " + err.Error())
			p.setRegistrationFailed(email, err.Error(), logBuf.String())
			return err
		}
	}

	appendLog("✓ ChatGPT 注册成功")
	authBytes, _ := json.MarshalIndent(res.AuthJSON, "", "  ")
	verifiedAt := time.Now().UTC()
	registered := models.Registration{
		Email: email, MailboxID: mb.ID, Password: password,
		Status: "registered", IsMother: isMother, Note: note,
		AccountType: p.accountType(),
		AuthData:    string(authBytes), AccountID: res.AccountID,
		UserID: res.UserID, PlanType: res.PlanType, Log: logBuf.String(),
		AccountCredentialStatus: "valid", AccessTokenStatus: "valid",
		TokenLastVerifiedAt: &verifiedAt, RefreshLastSuccessAt: &verifiedAt,
		NeedsRelogin: false, Alive: "alive", AliveCheckedAt: &verifiedAt,
		AccessTokenFingerprint: codexreg.AccessTokenFingerprint(res.AccessToken),
	}
	if meta, metaErr := codexreg.ParseAccessTokenMetadata(res.AccessToken); metaErr == nil {
		registered.TokenIssuedAt = &meta.IssuedAt
		registered.TokenExpiresAt = &meta.ExpiresAt
		registered.AccessTokenJTI = meta.JTI
	}
	p.upsert(registered)
	return nil
}

// isTransientNetErr 网络/代理隧道瞬断类错误，换出口重试通常可恢复。
func isTransientNetErr(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	for _, kw := range []string{
		"ERR_TUNNEL_CONNECTION_FAILED",
		"ERR_PROXY_CONNECTION_FAILED",
		"ERR_SOCKS_CONNECTION_FAILED",
		"ERR_CONNECTION_RESET",
		"ERR_CONNECTION_CLOSED",
		"ERR_CONNECTION_TIMED_OUT",
		"ERR_TIMED_OUT",
		"ERR_EMPTY_RESPONSE",
		"ERR_NAME_NOT_RESOLVED",
	} {
		if strings.Contains(s, kw) {
			return true
		}
	}
	return false
}

// fetchCode 轮询邮箱，从 OpenAI/ChatGPT 验证邮件里提取 6 位验证码。
func (p *Producer) fetchCode(ctx context.Context, mb models.Mailbox, since time.Time) (string, error) {
	return p.pollCode(ctx, mb, since, codePollTimeout, codePollInterval)
}

func (p *Producer) pollCode(ctx context.Context, mb models.Mailbox, since time.Time, timeout, interval time.Duration) (string, error) {
	acc := mailfetch.Account{Email: mb.Email, ClientID: mb.ClientID, RefreshToken: mb.RefreshToken, Password: mb.Password, Provider: mb.Provider}
	pollCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var listErr, bodyErr error
	matchedMail := false
	polls := 0
	var tempErrSince time.Time // 邮箱服务连续 503/不可用的起始时间
	for pollCtx.Err() == nil {
		polls++
		msgs, err := p.mail.ListMessages(pollCtx, acc, 15)
		if err != nil {
			listErr = err
			if pollCtx.Err() != nil {
				break
			}
			if errors.Is(err, mailfetch.ErrAuthFailed) || errors.Is(err, mailfetch.ErrMissingCreds) {
				return "", fmt.Errorf("无法读取验证码邮箱: %w", err)
			}
			if errors.Is(err, mailfetch.ErrAuthTemporary) {
				if tempErrSince.IsZero() {
					tempErrSince = time.Now()
				} else if time.Since(tempErrSince) >= mailTempErrGiveUp {
					// 连续 503 多半是邮箱被微软风控，继续等也没用：自动停用该邮箱并跳过
					p.db.Model(&models.Mailbox{}).Where("id = ?", mb.ID).Update("status", "disabled")
					return "", fmt.Errorf("邮箱服务连续不可用超过 %v，已自动停用该邮箱并跳过: %v", mailTempErrGiveUp, err)
				}
			} else {
				tempErrSince = time.Time{}
			}
		} else {
			listErr, bodyErr = nil, nil
			tempErrSince = time.Time{}
			// 取"最新"一封 OpenAI 验证邮件里的码：重发后新码到达时能覆盖旧码，
			// 避免重发场景下抓回已失效的旧验证码。
			var bestCode string
			var bestAt time.Time
			for _, m := range msgs {
				if m.ReceivedAt.Before(since) || !looksLikeOpenAI(m) {
					continue
				}
				matchedMail = true
				code := ""
				if c := codeRe.FindStringSubmatch(m.Subject); c != nil {
					code = c[1]
				} else {
					full, gerr := p.mail.GetMessage(pollCtx, acc, m.ID)
					if gerr != nil {
						if errors.Is(gerr, mailfetch.ErrAuthFailed) || errors.Is(gerr, mailfetch.ErrMissingCreds) {
							return "", fmt.Errorf("已发现验证邮件，但读取正文失败: %w", gerr)
						}
						bodyErr = gerr
						continue
					}
					if c := codeRe.FindStringSubmatch(full.Subject + " " + full.Text); c != nil {
						code = c[1]
					}
				}
				if code != "" && (bestCode == "" || m.ReceivedAt.After(bestAt)) {
					bestCode, bestAt = code, m.ReceivedAt
				}
			}
			if bestCode != "" {
				return bestCode, nil
			}
		}
		select {
		case <-pollCtx.Done():
		case <-time.After(interval):
		}
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if listErr != nil {
		return "", fmt.Errorf("等待验证码超时（轮询 %d 次，读取邮件列表失败）: %w", polls, listErr)
	}
	if bodyErr != nil {
		return "", fmt.Errorf("等待验证码超时（已发现匹配邮件，但读取正文失败）: %w", bodyErr)
	}
	if matchedMail {
		return "", fmt.Errorf("等待验证码超时：已发现 OpenAI/ChatGPT 邮件，但未提取到 6 位验证码")
	}
	return "", fmt.Errorf("%w（邮箱读取正常，轮询 %d 次；未发现 %s 之后的 OpenAI/ChatGPT 验证邮件，不能据此判定邮箱失效）", codexreg.ErrEmailCodeNotReceived, polls, since.UTC().Format(time.RFC3339))
}

func looksLikeOpenAI(m mailfetch.Message) bool {
	s := strings.ToLower(m.From + " " + m.FromName + " " + m.Subject)
	return strings.Contains(s, "openai") || strings.Contains(s, "chatgpt")
}

// ---- inflight / 计数 ----

func (p *Producer) markInflight(email string, mbID uint) {
	p.mu.Lock()
	p.inflight[email] = mbID
	p.mu.Unlock()
}

func (p *Producer) releaseInflight(email string) {
	p.mu.Lock()
	delete(p.inflight, email)
	p.mu.Unlock()
}

func (p *Producer) inflightCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.inflight)
}

// mailboxBusy 该邮箱是否已有在跑任务。调用方需持有 claimMu。
func (p *Producer) mailboxBusy(mbID uint) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, id := range p.inflight {
		if id == mbID {
			return true
		}
	}
	return false
}

// producedThisRun 返回本次生产任务已成功产出的账号数（不含库里历史已注册）。
func (p *Producer) producedThisRun() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.prog.Registered
}

// isRegistered 该地址是否已终结（注册成功 / 已被他人注册 / Terms 拒绝），不再对其发起新注册。
// 注：register_rejected 计入终态以免同一地址被反复重试，但不计入 fissionCount 的裂变名额。
func (p *Producer) isRegistered(email string) bool {
	var n int64
	p.db.Model(&models.Registration{}).Where("email = ? AND status IN ?", email, []string{"registered", "already_registered", "register_rejected"}).Count(&n)
	return n > 0
}

// fissionCount 该邮箱已注册成功或在跑的裂变子号数量（不含母号）。
// accountType 读取要生产的账号类型（web / codex），默认 web。
func (p *Producer) accountType() string {
	if strings.EqualFold(strings.TrimSpace(p.getSetting("chatgpt_account_type")), "codex") {
		return "codex"
	}
	return "web"
}

func (p *Producer) fissionCount(mb models.Mailbox) int {
	var n int64
	q := p.db.Model(&models.Registration{}).
		Where("mailbox_id = ? AND status IN ? AND email <> ?", mb.ID, []string{"registered", "already_registered"}, mb.Email)
	q.Count(&n)
	count := int(n)
	// 加上该邮箱在跑的裂变
	p.mu.Lock()
	for email, id := range p.inflight {
		if id == mb.ID && email != mb.Email {
			count++
		}
	}
	p.mu.Unlock()
	return count
}

// nextFissionEmail 取该邮箱下一个可用的裂变别名。
// 失败(register_failed)的别名会被优先复用重试，而不是每次失败都分配新编号，
// 避免同一邮箱不断“裂变”出 +012/+018/+056 这类跳号的失败记录。
// 失败别名处于冷却期内时整个邮箱暂停开新裂变（cooling=true），避免频繁重试触发风控。
func (p *Producer) nextFissionEmail(base string, cooldown time.Duration) (string, bool) {
	for i := 1; i <= 999; i++ {
		email := emailalias.Address(base, fmt.Sprintf("%03d", i))
		if email == base {
			return "", false
		}
		p.mu.Lock()
		_, busy := p.inflight[email]
		p.mu.Unlock()
		if busy {
			continue
		}
		if p.aliasFinalized(email) {
			continue
		}
		if p.failedRecently(email, cooldown) {
			return "", true // 冷却中：不开新号、也不提前重试，等冷却结束后复用该别名
		}
		return email, false
	}
	return "", false
}

// mailboxUsedRecently 该邮箱最近一次注册（成功或失败）距今不足间隔时间。
// 刚注册完就接着开同一邮箱的下一个裂变，两封验证码邮件容易互相干扰。
func (p *Producer) mailboxUsedRecently(mbID uint, interval time.Duration) bool {
	if interval <= 0 {
		return false
	}
	var n int64
	p.db.Model(&models.Registration{}).
		Where("mailbox_id = ? AND updated_at > ?", mbID, time.Now().Add(-interval)).
		Count(&n)
	return n > 0
}

// failedRecently 该地址当前处于 register_failed 且距上次失败不足冷却时间。
func (p *Producer) failedRecently(email string, cooldown time.Duration) bool {
	if cooldown <= 0 {
		return false
	}
	var reg models.Registration
	err := p.db.Select("updated_at").
		Where("email = ? AND status = ?", email, "register_failed").
		First(&reg).Error
	if err != nil {
		return false
	}
	return time.Since(reg.UpdatedAt) < cooldown
}

// aliasFinalized 该别名是否已终结（注册成功/已被注册/Terms 拒绝），终结的不再复用；
// register_failed / 遗留的 registering 视为可复用，下一轮重试同一别名。
func (p *Producer) aliasFinalized(email string) bool {
	var n int64
	p.db.Model(&models.Registration{}).
		Where("email = ? AND status IN ?", email, []string{"registered", "already_registered", "register_rejected"}).
		Count(&n)
	return n > 0
}

// ---- DB / 设置 ----

func (p *Producer) loadConfig() Config {
	maxc := atoiDefault(p.getSetting("chatgpt_max_concurrency"), 0)
	if maxc < 1 {
		maxc = atoiDefault(p.getSetting("max_concurrency"), defaultMaxConcurrency)
	}
	cfg := Config{
		MaxConcurrency: maxc,
		FissionCount:   atoiDefault(p.getSetting("fission_count"), defaultFissionCount),
	}
	if cfg.MaxConcurrency < 1 {
		cfg.MaxConcurrency = 1
	}
	if cfg.FissionCount < 0 {
		cfg.FissionCount = defaultFissionCount
	}
	cooldownMin := atoiDefault(p.getSetting("retry_cooldown_min"), defaultRetryCooldownMin)
	if cooldownMin < 0 {
		cooldownMin = 0
	}
	cfg.RetryCooldown = time.Duration(cooldownMin) * time.Minute
	intervalMin := atoiDefault(p.getSetting("mailbox_interval_min"), defaultMailboxIntervalMin)
	if intervalMin < 0 {
		intervalMin = 0
	}
	cfg.MailboxInterval = time.Duration(intervalMin) * time.Minute
	staggerSec := atoiDefault(p.getSetting("launch_stagger_sec"), defaultLaunchStaggerSec)
	if staggerSec < 0 {
		staggerSec = 0
	}
	cfg.LaunchStagger = time.Duration(staggerSec) * time.Second
	return cfg
}

func (p *Producer) waitLaunchSlot(ctx context.Context, interval time.Duration) bool {
	if interval <= 0 {
		return ctx.Err() == nil
	}
	p.launchMu.Lock()
	defer p.launchMu.Unlock()
	wait := time.Until(p.lastLaunch.Add(interval))
	if wait > 0 {
		t := time.NewTimer(wait)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return false
		case <-t.C:
		}
	}
	p.lastLaunch = time.Now()
	return true
}

func (p *Producer) upsert(reg models.Registration) {
	var existing models.Registration
	if err := p.db.Where("email = ?", reg.Email).First(&existing).Error; err == nil {
		updates := map[string]any{
			"password": reg.Password, "status": reg.Status,
			"is_mother": reg.IsMother, "note": reg.Note, "mailbox_id": reg.MailboxID,
		}
		if reg.AuthData != "" {
			updates["auth_data"] = reg.AuthData
			updates["account_id"] = reg.AccountID
			updates["user_id"] = reg.UserID
			updates["plan_type"] = reg.PlanType
			updates["account_type"] = reg.AccountType
			updates["account_credential_status"] = reg.AccountCredentialStatus
			updates["access_token_status"] = reg.AccessTokenStatus
			updates["token_issued_at"] = reg.TokenIssuedAt
			updates["token_expires_at"] = reg.TokenExpiresAt
			updates["token_last_verified_at"] = reg.TokenLastVerifiedAt
			updates["token_last_error_code"] = ""
			updates["refresh_last_success_at"] = reg.RefreshLastSuccessAt
			updates["refresh_last_error"] = ""
			updates["needs_relogin"] = reg.NeedsRelogin
			updates["access_token_fingerprint"] = reg.AccessTokenFingerprint
			updates["access_token_jti"] = reg.AccessTokenJTI
			updates["alive"] = reg.Alive
			updates["alive_checked_at"] = reg.AliveCheckedAt
			updates["credential_version"] = gorm.Expr("credential_version + 1")
		}
		if reg.Log != "" {
			updates["log"] = reg.Log
		}
		p.db.Model(&existing).Updates(updates)
		return
	}
	p.db.Create(&reg)
}

func (p *Producer) setRegistrationFailed(email, note, log string) {
	p.setRegistrationStatus(email, "register_failed", note, log)
}

func (p *Producer) setRegistrationStatus(email, status, note, log string) {
	upd := map[string]any{"status": status, "note": prodcore.Truncate(note, 500)}
	if log != "" { // 为空时保留已实时写入的账号日志，不覆盖
		upd["log"] = log
	}
	p.db.Model(&models.Registration{}).Where("email = ?", email).Updates(upd)
}

func (p *Producer) getSetting(key string) string {
	var s models.Setting
	if err := p.db.Where("key = ?", key).First(&s).Error; err != nil {
		return ""
	}
	return s.Value
}

// ---- 进度 ----

func (p *Producer) logf(format string, a ...any) {
	line := time.Now().Format("2006-01-02 15:04:05") + " " + fmt.Sprintf(format, a...)
	p.mu.Lock()
	p.prog.Logs = append(p.prog.Logs, line)
	if len(p.prog.Logs) > maxLogLines {
		p.prog.Logs = p.prog.Logs[len(p.prog.Logs)-maxLogLines:]
	}
	p.prog.UpdatedAt = time.Now()
	p.mu.Unlock()
}

func (p *Producer) incRegistered(gen uint64) {
	p.mu.Lock()
	if p.gen == gen {
		p.prog.Registered++
		p.recalcLocked()
	}
	p.mu.Unlock()
}

// kFailed 把邮箱标记为失败态，失败数=仍处于失败态的邮箱数。
func (p *Producer) markFailed(gen uint64, email string) {
	p.mu.Lock()
	if p.gen == gen {
		p.failed[email] = struct{}{}
		p.prog.Failed = len(p.failed)
	}
	p.mu.Unlock()
}

// kSuccess 邮箱最终注册成功，从失败态移除（重试成功不再计入失败）。
func (p *Producer) markSuccess(gen uint64, email string) {
	p.mu.Lock()
	if p.gen == gen {
		delete(p.failed, email)
		p.prog.Failed = len(p.failed)
	}
	p.mu.Unlock()
}

func (p *Producer) updateProgress(gen uint64) {
	p.mu.Lock()
	if p.gen == gen {
		p.recalcLocked()
	}
	p.mu.Unlock()
}

// logfGen 与 logf 相同，但只在仍是当前这一轮时写入 UI 日志；用于可能在停止后才
// 收尾的在跑任务，避免旧一轮的日志串进新一轮的进度面板。
func (p *Producer) logfGen(gen uint64, format string, a ...any) {
	line := time.Now().Format("2006-01-02 15:04:05") + " " + fmt.Sprintf(format, a...)
	p.mu.Lock()
	if p.gen == gen {
		p.prog.Logs = append(p.prog.Logs, line)
		if len(p.prog.Logs) > maxLogLines {
			p.prog.Logs = p.prog.Logs[len(p.prog.Logs)-maxLogLines:]
		}
		p.prog.UpdatedAt = time.Now()
	}
	p.mu.Unlock()
}

// markRunStopped 在编排循环退出后立刻把本轮标记为"未运行"，让用户可以马上重开；
// 若还有在跑任务在后台收尾，给出相应提示。仅作用于当前这一轮。
func (p *Producer) markRunStopped(gen uint64, stopped bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.gen != gen {
		return
	}
	p.prog.Running = false
	p.recalcLocked()
	if stopped && p.prog.RunningNum > 0 {
		p.prog.Message = "停止中，等待在跑任务收尾…"
	}
	p.prog.UpdatedAt = time.Now()
}

// finishRun 写本轮收尾消息，仅作用于当前这一轮（旧轮收尾不覆盖新轮的进度）。
func (p *Producer) finishRun(gen uint64, stopped bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.gen != gen {
		return
	}
	if stopped {
		p.prog.Message = fmt.Sprintf("已停止，本次成功 %d 个", p.prog.Registered)
	} else {
		p.prog.Message = fmt.Sprintf("已完成，本次成功 %d 个", p.prog.Registered)
	}
	p.prog.UpdatedAt = time.Now()
}

// recalcLocked 重新计算 待生产/在跑，调用方需持锁。
func (p *Producer) recalcLocked() {
	p.prog.RunningNum = len(p.inflight)
	pending := p.prog.Target - p.prog.Registered - p.prog.RunningNum
	if pending < 0 {
		pending = 0
	}
	p.prog.Pending = pending
	p.prog.UpdatedAt = time.Now()
}

func (p *Producer) setMessage(msg string) {
	p.mu.Lock()
	p.prog.Message = msg
	p.prog.UpdatedAt = time.Now()
	p.mu.Unlock()
}
