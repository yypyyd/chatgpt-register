package adobeproducer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"chatgpt-register/internal/adobereg"
	"chatgpt-register/internal/captcha"
	"chatgpt-register/internal/livecheck"
	"chatgpt-register/internal/mailfetch"
	"chatgpt-register/internal/models"
	"chatgpt-register/internal/prodcore"
	"chatgpt-register/internal/proxypool"

	"gorm.io/gorm"
)

const (
	codeWaitTimeout = 10 * time.Minute
	codePollTimeout = 4 * time.Minute
	// 收码轮询间隔：验证码邮件通常几秒内到，间隔越大平均多等半个间隔。
	codePollInterval = 2 * time.Second
	maxLogBytes      = 64 * 1024

	// defaultRetryCooldownMin 注册失败后重试同一邮箱前的等待分钟数，避免连续重试
	// 撞风控。可在系统设置 retry_cooldown_min 覆盖，0 = 不冷却。
	defaultRetryCooldownMin = 30

	// attemptTimeout 单次注册（一条代理、一个浏览器）的墙钟上限。正常成功 1~6 分钟，
	// 要过多轮 Arkose 打码时可到 10 分钟；再久基本就是卡住了。到点后浏览器会被关掉、
	// 任务收尾，不会一直挂着占住并发槽位。
	attemptTimeout = 12 * time.Minute

	// maxProxyAttempts 代理连第一个页面都打不开时，最多换几条代理（含第一条）。
	maxProxyAttempts = 3

	// maxArkoseRerolls Arkose 出题时“换代理重开再碰免题”的最多次数（含第一次）。
	// 实测每个新会话约有两三成概率免题放行，碰 6 次命中的概率已很高，再多性价比下降。
	maxArkoseRerolls = 6
)

var digitCodeRe = regexp.MustCompile(`\b(\d{6})\b`)

type Producer struct {
	*prodcore.Core

	db   *gorm.DB
	mail *mailfetch.Client

	mu      sync.Mutex
	waiters map[uint]chan string
	cancel  map[uint]context.CancelFunc
	// topUpCancel 非空表示补任务循环在跑，StopAll 用它停掉补任务。
	topUpCancel context.CancelFunc
	runTarget   int    // 本次生产的目标数量
	runTracked  []uint // 本次生产建过的任务 id

	// Trace 可选：排障用的详细跟踪输出（接口返回、页面状态变化），不写入账号日志。
	// 生产环境留空；联网诊断时在启动任务前设置。
	Trace func(id uint, format string, a ...any)

	// arkoseStats 跨注册记录主打码服务的 Arkose token 被 Adobe 接受/拒绝的情况。
	arkoseStats solverStats

	// logMu 串行化账号日志的追加，见 appendLog。
	logMu sync.Mutex
}

func New(db *gorm.DB, mail *mailfetch.Client, managers ...*proxypool.Manager) *Producer {
	return &Producer{
		Core:    prodcore.New(db, "adobe", managers...),
		db:      db,
		mail:    mail,
		waiters: map[uint]chan string{},
		cancel:  map[uint]context.CancelFunc{},
	}
}

func (p *Producer) Start(email, note string) (*models.AdobeRegistration, error) {
	email = strings.TrimSpace(email)
	if email == "" {
		return nil, fmt.Errorf("邮箱不能为空")
	}
	var mb models.Mailbox
	mailboxID := uint(0)
	if err := p.db.Where("email = ? AND status = ?", email, "verified").First(&mb).Error; err == nil {
		mailboxID = mb.ID
		if strings.TrimSpace(note) == "" {
			note = fmt.Sprintf("来源: 邮箱管理 #%d，自动读取验证码", mb.ID)
		}
	}

	var existing models.AdobeRegistration
	if err := p.db.Where("email = ?", email).First(&existing).Error; err == nil {
		if existing.Status == "registering" || existing.Status == "waiting_code" {
			return nil, fmt.Errorf("该邮箱的 Adobe 注册正在进行中")
		}
		// 历史 ARP 失败的记录仍需保留 Cookie，重试时验证或恢复已有会话。
		existing.Status = "registering"
		existing.Note = note
		existing.MailboxID = mailboxID
		existing.Product = "firefly"
		// 复用已有记录时保留原密码：该邮箱可能在上一次失败前已经建号，
		// 重新生成密码会让“已有账号自动登录”必然失败。
		if strings.TrimSpace(existing.Password) == "" {
			existing.Password = adobereg.GenPassword(16)
		}
		existing.Shot = nil
		existing.Shipped = false
		// 兼容历史 arp_failed：保留已有账号的会话，不再采集生成令牌。
		if existing.ARPFailed {
			p.appendLog(existing.ID, "本次验证并恢复已保存的 Cookie 会话，无需补采 ARP")
		} else {
			existing.AuthData = ""
		}
		if err := p.db.Save(&existing).Error; err != nil {
			return nil, err
		}
		go p.run(existing.ID)
		return &existing, nil
	}

	reg := models.AdobeRegistration{Email: email, MailboxID: mailboxID, Product: "firefly", Password: adobereg.GenPassword(16), Status: "registering", Note: note}
	if err := p.db.Create(&reg).Error; err != nil {
		return nil, err
	}
	go p.run(reg.ID)
	return &reg, nil
}

// StartFromAccounts 从账号管理 / 邮箱管理取号开工，并在后台补任务：注册失败的邮箱
// 过了「失败重试冷却」(retry_cooldown_min，默认 30 分钟) 会被重新拿来重试，直到本次
// 拿到 count 个已注册的账号，或者再也没有可用邮箱。
func (p *Producer) StartFromAccounts(count int) ([]models.AdobeRegistration, error) {
	if count < 1 {
		return nil, fmt.Errorf("数量必须 >= 1")
	}
	// 首批只按并发数取号，跑完一条再补一条，避免一次把上百个邮箱全标成注册中。
	started, cooling, err := p.claimTargets(min(count, p.MaxConcurrency()))
	if err != nil {
		return nil, err
	}
	if len(started) == 0 {
		if cooling {
			return nil, fmt.Errorf("可重试的邮箱都还在失败冷却中，请稍后再试")
		}
		return nil, fmt.Errorf("账号管理和邮箱管理里都没有可用于 Adobe 注册的账号")
	}
	p.beginRun(count, started)
	for _, reg := range started {
		go p.run(reg.ID)
	}
	go p.topUp(count, started)
	return started, nil
}

// claimTargets 取最多 count 个可注册的邮箱并置为 registering。
// cooling=true 表示还有失败邮箱可重试、只是没到冷却时间。
func (p *Producer) claimTargets(count int) ([]models.AdobeRegistration, bool, error) {
	cutoff := time.Now().Add(-p.retryCooldown())
	// 已注册/在跑的邮箱要排除；失败的邮箱过了冷却才允许重试。
	blocked := p.db.Model(&models.AdobeRegistration{}).
		Select("email").
		Where("status <> ? OR updated_at > ?", "register_failed", cutoff)

	started := make([]models.AdobeRegistration, 0, count)
	// 临时邮箱自动模式（temp_mail_auto=1）：本批任务全部用全新一次性临时地址（一个地址一个号），
	// 不再从账号/邮箱池挑号；创建失败则回退普通邮箱池。
	if p.SettingOn("temp_mail_auto") {
		for i := 0; i < count; i++ {
			mb, terr := p.NewTempMailbox("临时邮箱（自动）")
			if terr != nil {
				break
			}
			reg, cerr := p.claimOne(mb.Email, mb.ID, fmt.Sprintf("临时邮箱 #%d，自动读取验证码", mb.ID))
			if cerr != nil {
				return started, false, cerr
			}
			started = append(started, *reg)
		}
		if len(started) > 0 {
			return started, false, nil
		}
	}
	// 优先用已注册 ChatGPT 账号（其邮箱已在邮箱池且可读验证码）。
	// 只取母号：裂变号是 +别名 邮箱，Adobe 视作同一邮箱，不能用来注册。
	var accounts []models.Registration
	if err := p.db.
		Where("status = ? AND mailbox_id <> 0 AND is_mother = ?", "registered", true).
		Where("email NOT IN (?)", blocked).
		Order("id asc").
		Limit(count).
		Find(&accounts).Error; err != nil {
		return nil, false, err
	}
	for _, acc := range accounts {
		reg, err := p.claimOne(acc.Email, acc.MailboxID,
			fmt.Sprintf("来源: ChatGPT账号 #%d，自动读取验证码", acc.ID))
		if err != nil {
			return started, false, err
		}
		started = append(started, *reg)
	}
	// 不足则从已验证邮箱池补齐。
	if len(started) < count {
		var mailboxes []models.Mailbox
		if err := p.db.
			Where("status = ?", "verified").
			Where("email NOT IN (?)", blocked).
			Order("id asc").
			Limit(count - len(started)).
			Find(&mailboxes).Error; err != nil {
			return started, false, err
		}
		for _, mb := range mailboxes {
			reg, err := p.claimOne(mb.Email, mb.ID,
				fmt.Sprintf("来源: 邮箱管理 #%d，自动读取验证码", mb.ID))
			if err != nil {
				return started, false, err
			}
			started = append(started, *reg)
		}
	}
	if len(started) > 0 {
		return started, false, nil
	}
	return started, p.hasCoolingFailure(cutoff), nil
}

// claimOne 把一个邮箱置为 registering：已有记录就复用（重试同一条），否则新建。
func (p *Producer) claimOne(email string, mailboxID uint, note string) (*models.AdobeRegistration, error) {
	reg := models.AdobeRegistration{
		Email:     email,
		MailboxID: mailboxID,
		Product:   "firefly",
		Password:  adobereg.GenPassword(16),
		Status:    "registering",
		Note:      note,
	}
	var existing models.AdobeRegistration
	if err := p.db.Where("email = ?", email).First(&existing).Error; err == nil {
		existing.MailboxID = mailboxID
		existing.Product = "firefly"
		existing.Status = "registering"
		existing.Shipped = false
		if strings.TrimSpace(existing.Password) == "" {
			existing.Password = reg.Password
		}
		existing.Note = note
		existing.Shot = nil
		// 历史 arp_failed 记录保留 auth_data，重试时恢复会话，不重复建号。
		if !existing.ARPFailed {
			existing.AuthData = ""
		}
		if err := p.db.Save(&existing).Error; err != nil {
			return nil, err
		}
		return &existing, nil
	}
	if err := p.db.Create(&reg).Error; err != nil {
		return nil, err
	}
	return &reg, nil
}

// hasCoolingFailure 是否还有失败邮箱只是没到冷却时间（此时值得等，而不是收工）。
func (p *Producer) hasCoolingFailure(cutoff time.Time) bool {
	var n int64
	p.db.Model(&models.AdobeRegistration{}).
		Where("status = ? AND updated_at > ?", "register_failed", cutoff).
		Count(&n)
	return n > 0
}

// retryCooldown 失败地址的重试冷却，跟设置页 retry_cooldown_min，0 = 不冷却。
func (p *Producer) retryCooldown() time.Duration {
	return p.SettingMinutes("retry_cooldown_min", defaultRetryCooldownMin)
}

// topUp 边跑边补：始终让在跑任务数维持在并发上限，直到本次生产拿到 count 个已注册
// 账号。失败的邮箱在冷却期内不会被重试，此时循环等待而不是提前收工。
func (p *Producer) topUp(count int, started []models.AdobeRegistration) {
	ctx, ok := p.beginTopUp()
	if !ok { // 已有补任务循环在跑，交给它继续
		return
	}
	defer p.endTopUp()

	tracked := p.trackedIDs()
	for {
		if !prodcore.Sleep(ctx, 5*time.Second) {
			return
		}
		running := p.runningNum()
		remaining := count - p.countRegistered(tracked) - running
		if remaining <= 0 {
			if running > 0 {
				continue // 等在跑的任务出结果，失败了再补
			}
			return
		}
		slots := p.MaxConcurrency() - running
		if slots <= 0 {
			continue
		}
		regs, cooling, err := p.claimTargets(min(remaining, slots))
		if err != nil {
			return
		}
		if len(regs) == 0 {
			if running > 0 {
				continue
			}
			if cooling && prodcore.Sleep(ctx, 60*time.Second) {
				continue // 等失败地址过冷却
			}
			return
		}
		p.trackRun(regs)
		tracked = p.trackedIDs()
		for _, reg := range regs {
			go p.run(reg.ID)
		}
	}
}

// beginRun 记录本次生产的目标与首批任务，供进度里的「待生产」计算剩余数量。
func (p *Producer) beginRun(count int, started []models.AdobeRegistration) {
	p.mu.Lock()
	p.runTarget = count
	p.runTracked = make([]uint, 0, count)
	for _, reg := range started {
		p.runTracked = append(p.runTracked, reg.ID)
	}
	p.mu.Unlock()
}

// trackRun 把补出来的任务并入本次生产。
func (p *Producer) trackRun(regs []models.AdobeRegistration) {
	p.mu.Lock()
	for _, reg := range regs {
		p.runTracked = append(p.runTracked, reg.ID)
	}
	p.mu.Unlock()
}

func (p *Producer) trackedIDs() []uint {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]uint(nil), p.runTracked...)
}

// beginTopUp 保证同一时间只有一个补任务循环；返回的 ctx 在 StopAll 时取消。
func (p *Producer) beginTopUp() (context.Context, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.topUpCancel != nil {
		return nil, false
	}
	ctx, cancel := context.WithCancel(context.Background())
	p.topUpCancel = cancel
	return ctx, true
}

func (p *Producer) endTopUp() {
	p.mu.Lock()
	p.runTarget = 0
	if p.topUpCancel != nil {
		p.topUpCancel()
		p.topUpCancel = nil
	}
	p.mu.Unlock()
}

func (p *Producer) runningNum() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.cancel)
}

// countRegistered 本次生产里已经注册成功的数量。
func (p *Producer) countRegistered(ids []uint) int {
	if len(ids) == 0 {
		return 0
	}
	var n int64
	p.db.Model(&models.AdobeRegistration{}).
		Where("id IN ? AND status = ?", ids, "registered").
		Count(&n)
	return int(n)
}

func (p *Producer) SubmitCode(id uint, code string) error {
	code = strings.TrimSpace(code)
	if code == "" {
		return fmt.Errorf("验证码不能为空")
	}
	p.mu.Lock()
	ch := p.waiters[id]
	p.mu.Unlock()
	if ch == nil {
		return fmt.Errorf("该任务当前不在等待验证码")
	}
	select {
	case ch <- code:
		p.appendLog(id, "已收到页面提交的验证码")
		return nil
	default:
		return fmt.Errorf("验证码已提交，请等待任务继续")
	}
}

func (p *Producer) Stop(id uint) {
	p.mu.Lock()
	cancel := p.cancel[id]
	p.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// StopAll 请求停止所有在跑的 Adobe 注册任务，并停掉失败重试的补任务循环。
func (p *Producer) StopAll() {
	p.endTopUp()
	p.mu.Lock()
	cancels := make([]context.CancelFunc, 0, len(p.cancel))
	for _, cancel := range p.cancel {
		cancels = append(cancels, cancel)
	}
	p.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

// Progress 生产进度快照，供 /api/adobe/produce/status 展示。
type Progress struct {
	Running    bool `json:"running"`
	Pending    int  `json:"pending"`
	RunningNum int  `json:"running_num"`
	Registered int  `json:"registered"`
	Failed     int  `json:"failed"`
}

func (p *Producer) Snapshot() Progress {
	p.mu.Lock()
	runningNum := len(p.cancel)
	topUp := p.topUpCancel != nil
	p.mu.Unlock()

	count := func(statuses ...string) int {
		var n int64
		p.db.Model(&models.AdobeRegistration{}).Where("status IN ?", statuses).Count(&n)
		return int(n)
	}
	return Progress{
		Running:    runningNum > 0 || topUp,
		Pending:    p.pendingRemaining(runningNum),
		RunningNum: runningNum,
		Registered: count("registered"),
		Failed:     count("register_failed"),
	}
}

// pendingRemaining 本次生产还差多少个：目标 − 已成功 − 在跑。没有在跑的生产时为 0。
func (p *Producer) pendingRemaining(runningNum int) int {
	p.mu.Lock()
	target := p.runTarget
	tracked := append([]uint(nil), p.runTracked...)
	p.mu.Unlock()
	if target <= 0 {
		return 0
	}
	remaining := target - p.countRegistered(tracked) - runningNum
	if remaining < 0 {
		return 0
	}
	return remaining
}

func (p *Producer) run(id uint) {
	ctx, cancel := context.WithCancel(context.Background())
	p.mu.Lock()
	p.cancel[id] = cancel
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		delete(p.waiters, id)
		delete(p.cancel, id)
		p.mu.Unlock()
	}()

	var reg models.AdobeRegistration
	if err := p.db.First(&reg, id).Error; err != nil {
		return
	}

	// 账号已建好、但本地会话（cookie）已经没了：这种号既不能重建（Adobe 会判
	// account_exists），也没法自动补采（补采必须注入 cookie）。直接进终态，
	// 不占并发、不烧代理和打码，等人工/后续手段处理。
	if reg.ARPFailed && len(cookiesFromAuthData(reg.AuthData)) == 0 {
		p.appendLog(id, "账号已建好但本地 Cookie 丢失，需要重新登录恢复会话")
		p.db.Model(&models.AdobeRegistration{}).Where("id = ?", id).Updates(map[string]any{
			"status": "account_exists",
			"note":   "账号已建好，但本地 Cookie 丢失，需要重新登录恢复会话",
		})
		return
	}

	if !p.acquireSlot(ctx, id) {
		p.appendLog(id, "已取消（排队等待空闲注册槽位时被停止）")
		p.db.Model(&models.AdobeRegistration{}).Where("id = ?", id).Updates(map[string]any{
			"status": "register_failed",
			"note":   "已取消",
		})
		return
	}
	defer p.ReleaseSlot()

	p.appendLog(id, "开始 Adobe 邮箱注册")
	var (
		res          *adobereg.Result
		err          error
		proxy        string
		proxyRetries int
		arkoseRolls  int
	)
retryLoop:
	for {
		res, proxy, err = p.registerOnce(ctx, id, reg)
		if err == nil || ctx.Err() != nil {
			break
		}
		switch {
		case errors.Is(err, adobereg.ErrArkoseChallenged):
			// Arkose 出题了：本次会话没碰到“免题”。账号还没创建，换一条代理重开再碰一次。
			arkoseRolls++
			if arkoseRolls >= maxArkoseRerolls {
				break retryLoop
			}
			p.appendLog(id, fmt.Sprintf("Arkose 出题，换一条代理重开再碰免题（%d/%d）", arkoseRolls, maxArkoseRerolls-1))
		case errors.Is(err, adobereg.ErrProxyUnusable):
			// 这条代理连第一个页面都打不开，Adobe 那边还什么都没提交：换一条代理重来，
			// 不把它记成这个邮箱的一次注册失败（否则它会白白进入失败冷却）。
			proxyRetries++
			if proxyRetries >= maxProxyAttempts {
				break retryLoop
			}
			p.appendLog(id, fmt.Sprintf("%v；换一条代理重试（%d/%d）", err, proxyRetries, maxProxyAttempts-1))
		default:
			break retryLoop
		}
	}
	if err != nil {
		if errors.Is(err, adobereg.ErrArkoseChallenged) {
			// 连续多次都被 Arkose 出题、没碰到免题：如实记为失败，等冷却后再试或换更干净的 IP。
			p.appendLog(id, "连续多次都被 Arkose 出题，没碰到免题放行，本轮放弃（稍后重试或换更干净的住宅 IP）")
			p.db.Model(&models.AdobeRegistration{}).Where("id = ?", id).Updates(map[string]any{
				"status": "register_failed",
				"note":   "【被风控(建议换IP)】 连续多次 Arkose 出题、未碰到免题放行，可稍后重试或换更干净的住宅 IP",
			})
			return
		}
		if errors.Is(err, adobereg.ErrAccountExists) {
			p.appendLog(id, "该邮箱已有 Adobe 账号，已跳过（不重复注册/不登录）")
			p.db.Model(&models.AdobeRegistration{}).Where("id = ?", id).Updates(map[string]any{
				"status": "account_exists",
				"note":   "Adobe 账号已存在，已跳过",
			})
			return
		}
		if errors.Is(err, adobereg.ErrSessionLanding) {
			// 账号建好了但 ims_sid 没落地，没有任何可用会话 → 不进重试队列
			// （重试只会被判 account_exists），标成待人工补采。
			p.appendLog(id, "账号已创建，但登录 Cookie 保存失败，需要重新登录恢复会话: "+err.Error())
			p.db.Model(&models.AdobeRegistration{}).Where("id = ?", id).Updates(map[string]any{
				"status":     "account_exists",
				"note":       "账号已建好，但 Cookie 保存失败，需要重新登录恢复会话",
				"arp_failed": true,
			})
			return
		}
		p.appendLog(id, "注册失败: "+err.Error())
		p.db.Model(&models.AdobeRegistration{}).Where("id = ?", id).Updates(map[string]any{
			"status": "register_failed",
			"note":   prodcore.Truncate("【"+prodcore.ClassifyFailure(err.Error())+"】 "+err.Error(), 500),
		})
		return
	}

	if res == nil || len(livecheck.CookiesFromAuthJSON(marshalAuth(res))) == 0 {
		p.appendLog(id, "注册未完成：没有取得登录 Cookie")
		p.db.Model(&models.AdobeRegistration{}).Where("id = ?", id).Updates(map[string]any{
			"status": "account_exists", "note": "账号已建好，但没有登录 Cookie，需要恢复会话",
			"arp_failed": true,
		})
		return
	}

	res.AuthJSON["proxy"] = proxy
	authBytes, _ := json.MarshalIndent(res.AuthJSON, "", "  ")
	p.appendLog(id, "Adobe 注册成功（已保存登录 Cookie，生图会话由下游维护）")
	p.db.Model(&models.AdobeRegistration{}).Where("id = ?", id).Updates(map[string]any{
		"status":     "registered",
		"auth_data":  string(authBytes),
		"note":       "",
		"arp_failed": false,
	})

	// 注册成功后立即用与下游一致的 cookie→token 交换自检：若被 Adobe 卡在
	// ride 身份核验（换不到 token），账号下游不可用，自动标记为失效（不删号）。
	p.selfCheckAdobeAlive(ctx, id, string(authBytes), proxy)
}

// registerOnce 用一条新代理完整跑一遍注册（历史 arp_failed 记录则是恢复会话），
// 返回结果与所用的代理。
func (p *Producer) registerOnce(ctx context.Context, id uint, reg models.AdobeRegistration) (*adobereg.Result, string, error) {
	lease, err := p.AcquireProxy(ctx)
	if err != nil {
		return nil, "", err
	}
	proxyCtx, cancelProxy := lease.Context(ctx)
	defer cancelProxy()
	runCtx, cancelRun := context.WithTimeout(proxyCtx, attemptTimeout)
	defer cancelRun()

	// Arkose 打码（YesCaptcha FunCaptcha）必须带代理；复用浏览器那条 sticky
	// 代理会和浏览器连接互相抢，实测会 ERROR_PROXY_READ_TIMEOUT。这里单独取
	// 一条代理给打码服务，浏览器与打码各走各的出口。
	captchaProxy := lease.Proxy
	if cl, cerr := p.AcquireProxy(ctx); cerr == nil && strings.TrimSpace(cl.Proxy) != "" {
		captchaProxy = cl.Proxy
	}
	since := time.Now().Add(-30 * time.Second)

	in := adobereg.Input{
		Email:    reg.Email,
		Password: reg.Password,
		Proxy:    lease.Proxy,
		// 引擎可切换：adobe_engine=browser 走真实 Chromium（Adobe 风控对纯协议
		// 普遍下发 Arkose、且协议拿到的是解不开的加密 blob，故默认协议不可用时切这里）。
		Engine:   p.Setting("adobe_engine"),
		Headless: p.SettingOn("adobe_headless"),
		Captcha:  p.captchaSolver(id, captchaProxy),
		// Arkose 出题时默认换代理重碰“免题”（实测比打码更快更稳）。想改回死磕打码：
		// 设置 adobe_arkose_reroll=0。
		RerollOnArkose: strings.TrimSpace(p.Setting("adobe_arkose_reroll")) != "0",
		Log: func(f string, a ...any) {
			p.appendLog(id, fmt.Sprintf(f, a...))
		},
		WaitCode: func(ctx context.Context) (string, error) {
			if reg.MailboxID != 0 {
				return p.fetchCode(ctx, id, reg.MailboxID, since)
			}
			return p.waitManualCode(ctx, id)
		},
		// 过 ride 身份核验前重置验证码基线，避免误取注册阶段旧码。
		ResetCodeBaseline: func() {
			// 只认核验页打开这一刻之后到达的邮件，避免把注册阶段的旧码当核验码。
			since = time.Now().Truncate(time.Second)
		},
		SaveShot: func(png []byte) {
			p.db.Model(&models.AdobeRegistration{}).Where("id = ?", id).Update("shot", png)
		},
	}
	if p.Trace != nil {
		in.Trace = func(f string, a ...any) { p.Trace(id, f, a...) }
	}

	if savedCookies := cookiesFromAuthData(reg.AuthData); reg.ARPFailed && len(savedCookies) > 0 {
		// 历史记录已经建号，验证原 Cookie；需要邮箱核验时才恢复浏览器。
		p.appendLog(id, "恢复已保存的 Cookie 会话（不会重复建号或采集 ARP）")
		var saved map[string]any
		if uerr := json.Unmarshal([]byte(reg.AuthData), &saved); uerr != nil {
			return nil, lease.Proxy, fmt.Errorf("读取保存的会话失败: %w", uerr)
		}
		fresh, aerr := adobereg.RestoreSession(runCtx, in, saved)
		if aerr != nil {
			return nil, lease.Proxy, aerr
		}
		return &adobereg.Result{AuthJSON: fresh}, lease.Proxy, nil
	}
	res, err := adobereg.Register(runCtx, in)
	return res, lease.Proxy, err
}

// Rescue 对一个已注册但被 ride 卡住的号，异步还原会话并自动过掉身份核验。
func (p *Producer) Rescue(id uint) error {
	var reg models.AdobeRegistration
	if err := p.db.First(&reg, id).Error; err != nil {
		return err
	}
	if strings.TrimSpace(reg.AuthData) == "" {
		return fmt.Errorf("该账号没有会话数据，无法救回")
	}
	p.mu.Lock()
	_, running := p.cancel[id]
	p.mu.Unlock()
	if running {
		return fmt.Errorf("该账号有任务正在进行中")
	}
	go p.runRescue(id)
	return nil
}

// RescueAllDead 对所有 alive=dead 且有会话数据的号逐个异步救回，返回已触发的 id 列表。
func (p *Producer) RescueAllDead() []uint {
	var regs []models.AdobeRegistration
	p.db.Select("id").
		Where("status = ? AND alive = ? AND auth_data <> ''", "registered", livecheck.StatusDead).
		Order("id asc").Find(&regs)
	ids := make([]uint, 0, len(regs))
	for _, r := range regs {
		if err := p.Rescue(r.ID); err == nil {
			ids = append(ids, r.ID)
		}
	}
	return ids
}

// runRescue 还原已注册号的会话、过掉 ride 身份核验、重采会话并复检 alive。
func (p *Producer) runRescue(id uint) {
	ctx, cancel := context.WithCancel(context.Background())
	p.mu.Lock()
	if _, exists := p.cancel[id]; exists {
		p.mu.Unlock()
		cancel()
		return
	}
	p.cancel[id] = cancel
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		delete(p.waiters, id)
		delete(p.cancel, id)
		p.mu.Unlock()
	}()

	var reg models.AdobeRegistration
	if err := p.db.First(&reg, id).Error; err != nil {
		return
	}
	var savedAuth map[string]any
	if json.Unmarshal([]byte(reg.AuthData), &savedAuth) != nil || len(cookiesFromAuthData(reg.AuthData)) == 0 {
		p.appendLog(id, "救回失败：无有效会话 cookie")
		return
	}

	if !p.acquireSlot(ctx, id) {
		p.appendLog(id, "救回已取消（排队等待空闲槽位时被停止）")
		return
	}
	defer p.ReleaseSlot()

	p.appendLog(id, "开始救回：还原会话并尝试过 Adobe 身份核验")
	lease, err := p.AcquireProxy(ctx)
	if err != nil {
		p.appendLog(id, "救回失败："+err.Error())
		return
	}
	leaseCtx, cancelProxy := lease.Context(ctx)
	defer cancelProxy()
	// 与注册一样设墙钟上限，页面卡死时任务也能收尾、释放并发槽位。
	proxyCtx, cancelRun := context.WithTimeout(leaseCtx, attemptTimeout)
	defer cancelRun()
	since := time.Now().Add(-15 * time.Second)
	in := adobereg.Input{
		Email:    reg.Email,
		Proxy:    lease.Proxy,
		Headless: p.SettingOn("adobe_headless"),
		Log: func(f string, a ...any) {
			p.appendLog(id, fmt.Sprintf(f, a...))
		},
		WaitCode: func(ctx context.Context) (string, error) {
			if reg.MailboxID != 0 {
				return p.fetchCode(ctx, id, reg.MailboxID, since)
			}
			return p.waitManualCode(ctx, id)
		},
		ResetCodeBaseline: func() {
			// 只认核验页打开这一刻之后到达的邮件，避免把注册阶段的旧码当核验码。
			since = time.Now().Truncate(time.Second)
		},
		SaveShot: func(png []byte) {
			p.db.Model(&models.AdobeRegistration{}).Where("id = ?", id).Update("shot", png)
		},
	}

	// 恢复 Cookie 登录会话，只有邮箱身份核验需要浏览器；不采集 ARP。
	freshAuth, err := adobereg.RestoreSession(proxyCtx, in, savedAuth)
	if err != nil {
		p.appendLog(id, "救回失败: "+err.Error())
		return
	}
	freshAuth["proxy"] = lease.Proxy
	authBytes, _ := json.MarshalIndent(freshAuth, "", "  ")
	p.db.Model(&models.AdobeRegistration{}).Where("id = ?", id).Updates(map[string]any{
		"auth_data": string(authBytes), "arp_failed": false, "status": "registered", "note": "",
	})
	// 复用注册后的自检判定 alive/dead。
	p.selfCheckAdobeAlive(proxyCtx, id, string(authBytes), lease.Proxy)
}

func marshalAuth(res *adobereg.Result) string {
	if res == nil {
		return ""
	}
	data, _ := json.Marshal(res.AuthJSON)
	return string(data)
}

// cookiesFromAuthData 从存库的 auth_data JSON 解析出 cookie 列表（供 cookie 注入用）。
func cookiesFromAuthData(authData string) []map[string]any {
	var parsed struct {
		Cookies []map[string]any `json:"cookies"`
	}
	if json.Unmarshal([]byte(authData), &parsed) != nil {
		return nil
	}
	return parsed.Cookies
}

// selfCheckAdobeAlive 用注册产出的 Cookie 做一次 cookie→token 交换，把结果写入
// alive 字段：alive=登录会话有效、dead=被拒、unknown=网络/限流不判死。
func (p *Producer) selfCheckAdobeAlive(ctx context.Context, id uint, authData, proxy string) {
	cookies := livecheck.CookiesFromAuthJSON(authData)
	if len(cookies) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 80*time.Second)
	defer cancel()
	items := []livecheck.AdobeItem{{ID: id, Cookies: cookies, Proxy: proxy}}
	alive := livecheck.CheckAdobe(ctx, items, nil)[id]
	// “未知”只说明这一次请求没成（网络抖动/限流），不是账号的结论。新号刚注册完就留个
	// “未知”，还得人工再点一次测活；隔几秒重试一次，仍然未知再如实记录。
	if (alive == "" || alive == livecheck.StatusUnknown) && prodcore.Sleep(ctx, 5*time.Second) {
		if again := livecheck.CheckAdobe(ctx, items, nil)[id]; again != "" {
			alive = again
		}
	}
	if alive == "" {
		alive = livecheck.StatusUnknown
	}
	now := time.Now()
	p.db.Model(&models.AdobeRegistration{}).Where("id = ?", id).Updates(map[string]any{
		"alive": alive, "alive_checked_at": now,
	})
	switch alive {
	case livecheck.StatusDead:
		p.appendLog(id, "自检：cookie→token 交换被拒（疑似 ride 身份核验），已标记为失效")
	case livecheck.StatusAlive:
		p.appendLog(id, "自检：Cookie 登录有效；模型权限、额度和生图会话由下游验证")
	default:
		p.appendLog(id, "自检：cookie→token 交换结果未知（网络/限流等），未改判")
	}
}

func (p *Producer) waitManualCode(ctx context.Context, id uint) (string, error) {
	ch := make(chan string, 1)
	p.mu.Lock()
	p.waiters[id] = ch
	p.mu.Unlock()
	p.db.Model(&models.AdobeRegistration{}).Where("id = ?", id).Update("status", "waiting_code")

	timer := time.NewTimer(codeWaitTimeout)
	defer timer.Stop()
	select {
	case code := <-ch:
		p.db.Model(&models.AdobeRegistration{}).Where("id = ?", id).Update("status", "registering")
		return code, nil
	case <-timer.C:
		return "", fmt.Errorf("等待验证码超时")
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func (p *Producer) fetchCode(ctx context.Context, id, mailboxID uint, since time.Time) (string, error) {
	var mb models.Mailbox
	if err := p.db.First(&mb, mailboxID).Error; err != nil {
		return "", fmt.Errorf("读取邮箱凭据失败: %w", err)
	}
	acc := mailfetch.Account{Email: mb.Email, ClientID: mb.ClientID, RefreshToken: mb.RefreshToken, Password: mb.Password, Provider: mb.Provider}
	deadline := time.Now().Add(codePollTimeout)
	p.appendLog(id, "开始自动读取 Adobe 邮件验证码")
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		msgs, err := p.mail.ListMessages(ctx, acc, 15)
		if err == nil {
			for _, m := range msgs {
				if m.ReceivedAt.Before(since) || !looksLikeAdobe(m) {
					continue
				}
				if code := extractAdobeCode(m.Subject); code != "" {
					p.appendLog(id, "已从邮件标题读取验证码并自动提交")
					return code, nil
				}
				full, gerr := p.mail.GetMessage(ctx, acc, m.ID)
				if gerr != nil {
					continue
				}
				if code := extractAdobeCode(full.Subject + " " + full.Text); code != "" {
					p.appendLog(id, "已从邮件正文读取验证码并自动提交")
					return code, nil
				}
			}
		} else {
			p.appendLog(id, "读取邮件暂时失败，继续重试: "+err.Error())
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(codePollInterval):
		}
	}
	return "", fmt.Errorf("超时未收到 Adobe 验证码邮件")
}

func extractAdobeCode(s string) string {
	if code := digitCodeRe.FindStringSubmatch(s); code != nil {
		return code[1]
	}
	return ""
}

func looksLikeAdobe(m mailfetch.Message) bool {
	s := strings.ToLower(m.From + " " + m.FromName + " " + m.Subject)
	return strings.Contains(s, "adobe") ||
		strings.Contains(s, "firefly") ||
		strings.Contains(s, "verification code") ||
		strings.Contains(s, "verify your") ||
		strings.Contains(s, "verify your identity") ||
		strings.Contains(s, "one-time")
}

func (p *Producer) appendLog(id uint, line string) {
	// 追加日志是“先读出来、拼上一行、再写回去”。取验证码的协程和主流程会同时写同一个
	// 账号的日志，不加锁的话两边读到同一份旧内容、后写的覆盖先写的，日志就丢行——而且
	// 偏偏丢在出问题的那一刻（两边同时报错）。
	p.logMu.Lock()
	defer p.logMu.Unlock()
	var reg models.AdobeRegistration
	if err := p.db.Select("log").First(&reg, id).Error; err != nil {
		return
	}
	p.db.Model(&models.AdobeRegistration{}).Where("id = ?", id).
		Update("log", prodcore.AppendLogLine(reg.Log, line, maxLogBytes))
}

// acquireSlot 阻塞直到拿到并发槽位；ctx 取消时返回 false。
func (p *Producer) acquireSlot(ctx context.Context, id uint) bool {
	return p.AcquireSlot(ctx, func() {
		p.appendLog(id, "并发已满，排队等待空闲注册槽位")
	})
}

// captchaSolver 按设置页的 2Captcha 配置返回打码器；未启用或没填 key 时返回 nil，
// 此时弹图形验证仍按失败处理。
func (p *Producer) captchaSolver(id uint, proxy string) adobereg.CaptchaSolver {
	if !p.SettingOn("captcha_enabled") {
		return nil
	}
	logf := func(f string, a ...any) {
		p.appendLog(id, fmt.Sprintf(f, a...))
	}
	captchaProxy := strings.TrimSpace(p.Setting("captcha_2captcha_proxy"))
	if captchaProxy == "" {
		captchaProxy = proxy
	}
	var yes adobereg.CaptchaSolver
	if key := strings.TrimSpace(p.Setting("captcha_yescaptcha_key")); key != "" {
		yes = &captcha.YesCaptcha{Key: key, Proxy: captchaProxy, Log: logf}
	}
	var two adobereg.CaptchaSolver
	if key := strings.TrimSpace(p.Setting("captcha_2captcha_key")); key != "" {
		two = &captcha.TwoCaptcha{Key: key, Proxy: captchaProxy, Log: logf}
	}
	// 用户要求优先 YesCaptcha；失败时自动回退 2Captcha + 公网代理。
	if yes != nil && two != nil {
		return newCaptchaFallback(yes, two, logf, &p.arkoseStats)
	}
	if yes != nil {
		return yes
	}
	if two != nil {
		return two
	}
	return nil
}
