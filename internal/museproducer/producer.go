// Package museproducer 把 musereg 的全自动注册流程接到生产队列上：
// 取邮箱 → 排并发槽位 → 跑一遍 musereg.Register → 按落地判定写状态。
// 出口走 Shifter 网页代理（musereg 内部处理），本包不做代理池分配。
package museproducer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"chatgpt-register/internal/mailfetch"
	"chatgpt-register/internal/models"
	"chatgpt-register/internal/musereg"
	"chatgpt-register/internal/prodcore"
	"chatgpt-register/internal/proxypool"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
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

	// defaultCountry Muse 默认注册地区。日本实测注册后直接到 disclosure（不触发年龄验证），
	// 是目前唯一能产出可用号的地区；默认走 jp。台湾区已明确排除（见 museBlockedCountries）。
	defaultCountry = "jp"
	defaultBitAPI  = "http://127.0.0.1:54345"

	// maxIPAttempts 直连模式下出口 IP 撞车/代理抖动时最多换几个代理重试。
	maxIPAttempts = 4
	// refusalStopThreshold 连续多少个账号被风控拒绝后停批。
	refusalStopThreshold = 2
)

// museBlockedCountries 明确排除、不再用于 Muse 注册的地区。
// 目前为空：台湾区于 2026-12-16 重新放开——落地到等候名单时不点 Join waitlist，
// 改为换 Shifter 出口重试（见 musereg.retryWaitlist）。
var museBlockedCountries = map[string]string{}

// museBlockedReason 返回该地区被排除的原因；没被排除返回空串。
func museBlockedReason(country string) string {
	return museBlockedCountries[strings.ToLower(strings.TrimSpace(country))]
}

// 抽码正则链：先找「code/验证码/verification」附近的数字，再退到 6 位独立数字，
// 最后兜底 4-8 位独立数字。全部作用在去 HTML 标签后的文本上。
var (
	codeWordRe = regexp.MustCompile(`(?i)(?:code|验证码|verification)[^0-9]{0,20}(\d{4,8})`)
	sixCodeRe  = regexp.MustCompile(`\b(\d{6})\b`)
	anyCodeRe  = regexp.MustCompile(`\b(\d{4,8})\b`)
	htmlTagRe  = regexp.MustCompile(`<[^>]+>`)
)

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

	// refusalStreak 连续被风控拒绝的账号数；到阈值就停批，避免把整批出口 IP 烧掉。
	refusalStreak int
}

func New(db *gorm.DB, mail *mailfetch.Client, managers ...*proxypool.Manager) *Producer {
	return &Producer{
		Core:    prodcore.New(db, "muse", managers...),
		db:      db,
		mail:    mail,
		waiters: map[uint]chan string{},
		cancel:  map[uint]context.CancelFunc{},
	}
}

func (p *Producer) Start(email, note string) (*models.MuseRegistration, error) {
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

	var existing models.MuseRegistration
	if err := p.db.Where("email = ?", email).First(&existing).Error; err == nil {
		if existing.Status == "registering" || existing.Status == "waiting_code" {
			return nil, fmt.Errorf("该邮箱的 Muse 注册正在进行中")
		}
		existing.Status = "registering"
		existing.Note = note
		existing.MailboxID = mailboxID
		existing.AuthData = ""
		existing.Shot = nil
		existing.Shipped = false
		if err := p.db.Save(&existing).Error; err != nil {
			return nil, err
		}
		go p.run(existing.ID)
		return &existing, nil
	}

	reg := models.MuseRegistration{Email: email, MailboxID: mailboxID, Status: "registering", Note: note}
	if err := p.db.Create(&reg).Error; err != nil {
		return nil, err
	}
	go p.run(reg.ID)
	return &reg, nil
}

// StartFromAccounts 从账号管理 / 邮箱管理取号开工，并在后台补任务：注册失败的邮箱
// 过了「失败重试冷却」(retry_cooldown_min，默认 30 分钟) 会被重新拿来重试，直到本次
// 拿到 count 个已注册的账号，或者再也没有可用邮箱。
func (p *Producer) StartFromAccounts(count int) ([]models.MuseRegistration, error) {
	if count < 1 {
		return nil, fmt.Errorf("数量必须 >= 1")
	}
	// 开工前清一次比特浏览器的旧 profile，释放免费额度（不可达时返回 0，直接跳过）。
	_ = musereg.NewBitClient(p.bitAPI()).CleanupProfiles()
	// 首批只按并发数取号，跑完一条再补一条，避免一次把上百个邮箱全标成注册中。
	started, cooling, err := p.claimTargets(min(count, p.MaxConcurrency()))
	if err != nil {
		return nil, err
	}
	if len(started) == 0 {
		if cooling {
			return nil, fmt.Errorf("可重试的邮箱都还在失败冷却中，请稍后再试")
		}
		return nil, fmt.Errorf("账号管理和邮箱管理里都没有可用于 Muse 注册的账号")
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
func (p *Producer) claimTargets(count int) ([]models.MuseRegistration, bool, error) {
	cutoff := time.Now().Add(-p.retryCooldown())
	// 已注册/在跑的邮箱要排除；失败的邮箱过了冷却才允许重试；
	// 但「已被 Meta 挂起、需人工验证」的失败（challenge/checkpoint）是终态，不再重试。
	deadCond, deadArgs := deadRetryCond()
	blocked := p.db.Model(&models.MuseRegistration{}).
		Select("email").
		Where("(status <> ? OR updated_at > ?) OR "+deadCond, append([]any{"register_failed", cutoff}, deadArgs...)...)

	started := make([]models.MuseRegistration, 0, count)
	// 临时邮箱：Meta 对一次性邮箱域名风控很严（2026-12-18 实测：临时邮箱 4/4 被 registrationBlocked，
	// 同时段 Outlook 对照 2 次里 1 次成功），所以 Muse 默认不走临时邮箱（连池里的临时邮箱也会被跳过），
	// 除非单独显式打开 muse_temp_mail=1 才允许自动新建临时地址。
	if p.SettingOn("muse_temp_mail") {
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
	// 只取母号：裂变号是 +别名 邮箱，Muse 视作同一邮箱，不能用来注册。
	var accounts []models.Registration
	if err := p.db.
		Where("status = ? AND mailbox_id <> 0 AND is_mother = ?", "registered", true).
		Where("mailbox_id NOT IN (?)", p.db.Model(&models.Mailbox{}).Select("id").Where("provider = ?", "temp-mail")).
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
			Where("COALESCE(provider, '') <> ?", "temp-mail").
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
func (p *Producer) claimOne(email string, mailboxID uint, note string) (*models.MuseRegistration, error) {
	reg := models.MuseRegistration{
		Email:     email,
		MailboxID: mailboxID,
		Status:    "registering",
		Note:      note,
	}
	var existing models.MuseRegistration
	if err := p.db.Where("email = ?", email).First(&existing).Error; err == nil {
		existing.MailboxID = mailboxID
		existing.Status = "registering"
		existing.Shipped = false
		existing.Note = note
		existing.AuthData = ""
		existing.Shot = nil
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
	deadCond, deadArgs := deadRetryCond()
	var n int64
	p.db.Model(&models.MuseRegistration{}).
		Where("status = ? AND updated_at > ? AND NOT ("+deadCond+")", append([]any{"register_failed", cutoff}, deadArgs...)...).
		Count(&n)
	return n > 0
}

// deadRetryNotes 是「账号被 Meta 挂起、需人工处理」的失败 note 前缀：重试只会再撞一次，
// 不参与失败重试（claimTargets / hasCoolingFailure 都排除）。
var deadRetryNotes = []string{
	"账号已创建但 Meta 要求确认真人（challenge）",
	"账号已创建但被 Meta 要求安全验证（checkpointRequired",
}

// deadRetryCond 生成 SQL 条件：note 属于 deadRetryNotes 里的终态失败（challenge/checkpoint）。
func deadRetryCond() (string, []any) {
	parts := make([]string, 0, len(deadRetryNotes))
	args := make([]any, 0, len(deadRetryNotes))
	for _, pre := range deadRetryNotes {
		parts = append(parts, "note LIKE ?")
		args = append(args, pre+"%")
	}
	return "(" + strings.Join(parts, " OR ") + ")", args
}

// retryCooldown 失败地址的重试冷却，跟设置页 retry_cooldown_min，0 = 不冷却。
func (p *Producer) retryCooldown() time.Duration {
	return p.SettingMinutes("retry_cooldown_min", defaultRetryCooldownMin)
}

// topUp 边跑边补：始终让在跑任务数维持在并发上限，直到本次生产拿到 count 个已注册
// 账号。失败的邮箱在冷却期内不会被重试，此时循环等待而不是提前收工。
func (p *Producer) topUp(count int, started []models.MuseRegistration) {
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
func (p *Producer) beginRun(count int, started []models.MuseRegistration) {
	p.mu.Lock()
	p.runTarget = count
	p.runTracked = make([]uint, 0, count)
	for _, reg := range started {
		p.runTracked = append(p.runTracked, reg.ID)
	}
	p.mu.Unlock()
}

// trackRun 把补出来的任务并入本次生产。
func (p *Producer) trackRun(regs []models.MuseRegistration) {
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
	p.db.Model(&models.MuseRegistration{}).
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

// StopAll 请求停止所有在跑的 Muse 注册任务，并停掉失败重试的补任务循环。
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

// Progress 生产进度快照，供 /api/muse/produce/status 展示。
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
		p.db.Model(&models.MuseRegistration{}).Where("status IN ?", statuses).Count(&n)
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

// country Shifter 出口国家代码，跟设置页 muse_country，空串按 hk。
func (p *Producer) country() string {
	if v := strings.TrimSpace(p.Setting("muse_country")); v != "" {
		return v
	}
	return defaultCountry
}

// bitAPI 比特浏览器本地 API 地址，跟设置页 muse_bitbrowser_api。
func (p *Producer) bitAPI() string {
	if v := strings.TrimSpace(p.Setting("muse_bitbrowser_api")); v != "" {
		return v
	}
	return defaultBitAPI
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

	var reg models.MuseRegistration
	if err := p.db.First(&reg, id).Error; err != nil {
		return
	}

	if !p.acquireSlot(ctx, id) {
		p.appendLog(id, "已取消（排队等待空闲注册槽位时被停止）")
		p.db.Model(&models.MuseRegistration{}).Where("id = ?", id).Updates(map[string]any{
			"status": "register_failed",
			"note":   "已取消",
		})
		return
	}
	defer p.ReleaseSlot()

	// 黑名单地区（台湾等）直接拒绝，不建浏览器、不烧邮箱/出口。
	if reason := museBlockedReason(p.country()); reason != "" {
		p.appendLog(id, "注册地区被排除："+reason+"，本次不注册")
		p.db.Model(&models.MuseRegistration{}).Where("id = ?", id).Updates(map[string]any{
			"status": "register_failed",
			"note":   "【地区已排除】" + reason,
		})
		return
	}

	// 直连模式：不经 Shifter，用 Muse 渠道代理直连 muse.ai。
	// 走 Shifter 时出口是 Shifter 的共享 IP，浏览器里配什么代理都没用；
	// 只有直连时住宅代理才是 Meta 真正看到的出口。没配代理则自动回退 Shifter。
	direct := p.SettingOn("muse_direct")
	var lease proxypool.Lease
	if direct {
		l, lerr := p.pickMuseLease(ctx, id)
		if lerr != nil {
			p.appendLog(id, "直连模式取渠道代理失败（"+lerr.Error()+"），本次回退 Shifter 网页代理")
			direct = false
		} else {
			lease = l
			p.appendLog(id, "直连模式：出口走 Muse 渠道代理（"+musereg.ProxyLabel(l.Proxy)+"）")
		}
	}

	p.appendLog(id, "开始 Muse 网页注册（出口 "+p.country()+"）")
	// 全协议模式（需直连 + 渠道代理）：不走浏览器，net/http 直调注册接口。
	protoMode := p.SettingOn("muse_proto") && direct
	if protoMode {
		p.appendLog(id, "Muse 全协议模式（不经浏览器，直连代理出口）")
	}

	// 注册邮箱：设置了 muse_mail_domain 就用随机前缀@域名，否则用账号自带邮箱。
	regEmail := strings.TrimSpace(reg.Email)
	if domain := strings.TrimSpace(p.Setting("muse_mail_domain")); domain != "" {
		regEmail = musereg.GenEmail(domain)
		p.appendLog(id, "注册邮箱: "+regEmail)
	}
	since := time.Now().Add(-30 * time.Second)

	// 邀请：本次注册若成功激活，会兑一个「还有名额」的推荐码（双方各 +1B token）。
	// 这里一次选定并预占名额，避免换代理重试时重复占用。
	refEmail, refCode := p.pickReferrer(id)

	// 出口 IP 查重：一个出口只建一个号。直连模式下重复时换一个代理重试。
	store := exitIPStore{db: p.db}
	// 失败可重试的错误都发生在提交邮箱之前（代理/跳转/IP 查重），整轮重来不会丢邮箱状态；
	// 直连模式撞 IP 或代理抖动时会换出口重跑。
	attempts := maxIPAttempts
	var res *musereg.Result
	var err error
	for attempt := 1; attempt <= attempts; attempt++ {
		runCtx, cancelRun := ctx, context.CancelFunc(func() {})
		if direct {
			runCtx, cancelRun = lease.Context(ctx)
		}
		in := musereg.Input{
			Email:         regEmail,
			Country:       p.country(),
			BitAPI:        p.bitAPI(),
			Headless:      p.SettingOn("muse_headless"),
			Direct:        direct,
			Proxy:         lease.Proxy,
			ExitIPs:       store,
			ReferrerCode:  refCode,
			ReferrerEmail: refEmail,
			Log: func(f string, a ...any) {
				p.appendLog(id, fmt.Sprintf(f, a...))
			},
			WaitCode: func(c context.Context) (string, error) {
				if reg.MailboxID != 0 {
					code, err := p.fetchCode(c, id, reg.MailboxID, since, regEmail)
					if err != nil {
						return "", err
					}
					// 同一次注册里可能多次收码（等候名单换出口后重新登录）：把 since 推到该码
					// 邮件之后，避免下次又取到已经用过的旧码。
					if at := p.codeMailTime(c, reg.MailboxID, regEmail, code); !at.IsZero() {
						since = at.Add(time.Second)
					}
					return code, nil
				}
				return p.waitManualCode(c, id)
			},
			SaveShot: func(png []byte) {
				p.db.Model(&models.MuseRegistration{}).Where("id = ?", id).Update("shot", png)
			},
		}
		if protoMode {
			res, err = musereg.RegisterProto(runCtx, in)
		} else {
			res, err = musereg.Register(runCtx, in)
		}
		cancelRun()
		retryable := errors.Is(err, musereg.ErrIPReused) ||
			errors.Is(err, musereg.ErrProxyUnreachable) ||
			errors.Is(err, musereg.ErrProxyNavigation) ||
			errors.Is(err, musereg.ErrAuthRedirect) ||
			errors.Is(err, musereg.ErrRequestTransient)
		if err == nil || !retryable || attempt == attempts {
			break
		}
		reason := "出口 IP 已被用过"
		switch {
		case errors.Is(err, musereg.ErrProxyUnreachable):
			reason = "渠道代理不可用"
		case errors.Is(err, musereg.ErrProxyNavigation):
			reason = "代理访问页面失败"
		case errors.Is(err, musereg.ErrAuthRedirect):
			reason = "被跳转到 auth.meta.com"
		case errors.Is(err, musereg.ErrRequestTransient):
			reason = "页面提示请求未完成"
		}
		p.appendLog(id, fmt.Sprintf("%s，换一个代理重试（第 %d/%d 次）", reason, attempt, attempts-1))
		if !direct {
			// Shifter 模式没有可换的渠道代理；整轮重来会重提交同一邮箱（Meta 不会重发验证码），
			// 所以中段错误不重试，直接按失败记录。
			p.appendLog(id, "Shifter 模式无法中途换出口，不重试")
			break
		}
		next, aerr := p.pickMuseLease(ctx, id)
		if aerr != nil || strings.TrimSpace(next.Proxy) == "" {
			p.appendLog(id, "没有更多可用代理，放弃重试")
			break
		}
		lease = next
	}
	if err != nil {
		p.appendLog(id, "注册失败: "+err.Error())
		p.db.Model(&models.MuseRegistration{}).Where("id = ?", id).Updates(map[string]any{
			"status": "register_failed",
			"note":   prodcore.Truncate("【"+prodcore.ClassifyFailure(err.Error())+"】 "+err.Error(), 500),
		})
		// 预占的推荐名额没用上，还回去。
		p.releaseReferrer(refEmail)
		// 连续被风控拒绝就停批：继续打只会把整批出口 IP 都烧掉。
		if musereg.IsRefusal(err) {
			p.noteRefusal(id)
		} else {
			p.resetRefusal()
		}
		return
	}
	p.resetRefusal()

	// musereg 已经把 email/first/last/birthday/code/country/page/exit_*/ts
	// 打包进 AuthJSON，直接落列即可。
	authBytes, _ := json.MarshalIndent(res.AuthJSON, "", "  ")
	fields := map[string]any{
		"first":     res.First,
		"last":      res.Last,
		"birthday":  res.Birthday,
		"code":      res.Code,
		"country":   res.Country,
		"page_text": prodcore.Truncate(res.PageText, 255),
		"auth_data": string(authBytes),
		// 邀请 / token：自己的邀请码与被兑次数；本次是否兑了推荐码（+1B token）。
		"invite_code":     res.InviteCode,
		"invite_link":     res.InviteLink,
		"invite_max_uses": res.InviteMaxUses,
		"invite_redeemed": res.InviteRedeemed,
	}
	if res.ReferredBy != "" {
		fields["referred_by"] = res.ReferredBy
	}
	// 浏览器会话快照（cookies / cookie_header / UA / 时区 / 屏幕）：号池恢复登录态用。
	if len(res.Session) > 0 {
		if sb, serr := json.MarshalIndent(res.Session, "", " "); serr == nil {
			fields["session"] = string(sb)
		}
	}

	switch res.Landing {
	case "ready", "waitlist":
		// ready = 账号已建成；waitlist = 进了候补队列，同样按成功产出保存资料。
		// 注意：UI 与导出只认 registered（canDownload 判断 status === 'registered'），
		// 所以 ready 必须落成 registered，不能直接写 res.Landing。
		status := res.Landing
		if status == "ready" {
			status = "registered"
		}
		if status == "registered" {
			p.appendLog(id, "Muse 注册成功（落地判定: "+res.Landing+"）")
		} else {
			p.appendLog(id, "Muse 落地 waitlist：换出口重试后仍在等候名单，未成功")
		}
		fields["status"] = status
		fields["note"] = ""
		p.db.Model(&models.MuseRegistration{}).Where("id = ?", id).Updates(fields)
	case "challenge":
		// 账号已创建，但 Meta 要求"确认是真人"才能使用（邮件：Action needed on your
		// Meta account / Confirm that you're human to use your profile，30 天内有效）。
		// 资料已落库，先把状态标成 register_failed 并写清原因，人工可据此跟进。
		note := fmt.Sprintf("账号已创建但 Meta 要求确认真人（challenge）: %s", res.PageText)
		p.appendLog(id, "落地判定 challenge：账号已创建但需 Meta 确认真人，按待处理记录")
		fields["status"] = "register_failed"
		fields["note"] = prodcore.Truncate(note, 500)
		p.db.Model(&models.MuseRegistration{}).Where("id = ?", id).Updates(fields)
	case "checkpoint":
		// 账号已创建，但 Meta 要求先在网页完成安全验证（accept-tos 403 checkpointRequired：
		// "This account must complete a security checkpoint on the web."）。
		// 记失败并写清原因；这类 note 属终态，不参与失败重试（见 deadRetryNotes）。
		note := fmt.Sprintf("账号已创建但被 Meta 要求安全验证（checkpointRequired，需网页人工完成）: %s", res.PageText)
		p.appendLog(id, "落地判定 checkpoint：账号已创建但需完成安全验证，按待处理记录（不再自动重试）")
		fields["status"] = "register_failed"
		fields["note"] = prodcore.Truncate(note, 500)
		p.db.Model(&models.MuseRegistration{}).Where("id = ?", id).Updates(fields)
	case "unactivated":
		// 账号已创建，但工作区没激活/验收没过（auth/check 非 200 ok:true，或 /api/session 不是
		// status:"assigned"）。这种号导进号池会被判 activation 无效，不能算注册成功。
		note := fmt.Sprintf("账号已创建但工作区未激活（未通过 auth/check + /api/session 验收）: %s", res.ActivationDetail)
		p.appendLog(id, "工作区未激活/验收未通过，按失败记录（不导出，可重试）")
		fields["status"] = "register_failed"
		fields["note"] = prodcore.Truncate(note, 500)
		p.db.Model(&models.MuseRegistration{}).Where("id = ?", id).Updates(fields)
	default:
		// login/unknown/failed：账号没建成，note 记落地判定和页面文字片段。
		note := fmt.Sprintf("落地判定 %s: %s", res.Landing, res.PageText)
		p.appendLog(id, "落地判定 "+res.Landing+"，按注册失败记录")
		fields["status"] = "register_failed"
		fields["note"] = prodcore.Truncate(note, 500)
		p.db.Model(&models.MuseRegistration{}).Where("id = ?", id).Updates(fields)
	}

	// 邀请：API 回读的 use_count 可能比预占值大（别人兑了本号的码），只增不减。
	if res.InviteUseCount > 0 {
		p.db.Model(&models.MuseRegistration{}).Where("id = ? AND invite_use_count < ?", id, res.InviteUseCount).
			Update("invite_use_count", res.InviteUseCount)
	}
	// 预占的推荐名额没用上（没激活 / 没兑成）就还回去。
	if refCode != "" && (res.Landing != "ready" || !res.InviteRedeemed) {
		p.releaseReferrer(refEmail)
	}
}

// pickReferrer 给本次注册挑一个「还有名额」的推荐人（邀请码）：
// 优先用名额被兑得最少的号（均匀铺开），并预占 1 个名额避免并发超用。
// 返回 (推荐人邮箱, 邀请码)；没有可用码时都为空（本次不兑邀请码，只揭示自己的码）。
func (p *Producer) pickReferrer(selfID uint) (string, string) {
	var rows []models.MuseRegistration
	if err := p.db.Where("status = ? AND invite_code <> '' AND invite_max_uses > 0 AND invite_use_count < invite_max_uses AND id <> ?",
		"registered", selfID).
		Order("invite_use_count asc, id asc").Limit(1).Find(&rows).Error; err != nil || len(rows) == 0 {
		return "", ""
	}
	ref := rows[0]
	res := p.db.Model(&models.MuseRegistration{}).
		Where("id = ? AND invite_use_count < invite_max_uses", ref.ID).
		Update("invite_use_count", gorm.Expr("invite_use_count + 1"))
	if res.Error != nil || res.RowsAffected == 0 {
		return "", ""
	}
	return ref.Email, ref.InviteCode
}

// releaseReferrer 回滚预占的推荐名额（注册失败 / 没兑成时）。
func (p *Producer) releaseReferrer(email string) {
	if strings.TrimSpace(email) == "" {
		return
	}
	p.db.Model(&models.MuseRegistration{}).
		Where("email = ? AND invite_use_count > 0", email).
		Update("invite_use_count", gorm.Expr("invite_use_count - 1"))
}

func (p *Producer) waitManualCode(ctx context.Context, id uint) (string, error) {
	ch := make(chan string, 1)
	p.mu.Lock()
	p.waiters[id] = ch
	p.mu.Unlock()
	p.db.Model(&models.MuseRegistration{}).Where("id = ?", id).Update("status", "waiting_code")

	timer := time.NewTimer(codeWaitTimeout)
	defer timer.Stop()
	select {
	case code := <-ch:
		p.db.Model(&models.MuseRegistration{}).Where("id = ?", id).Update("status", "registering")
		return code, nil
	case <-timer.C:
		return "", fmt.Errorf("等待验证码超时")
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// fetchCode 轮询邮箱取验证码：To 含注册邮箱的邮件优先匹配，兜底看
// from/subject 是否像 Muse 的验证码邮件。2 秒一轮，最长 4 分钟。
func (p *Producer) fetchCode(ctx context.Context, id, mailboxID uint, since time.Time, email string) (string, error) {
	var mb models.Mailbox
	if err := p.db.First(&mb, mailboxID).Error; err != nil {
		return "", fmt.Errorf("读取邮箱凭据失败: %w", err)
	}
	acc := mailfetch.Account{Email: mb.Email, ClientID: mb.ClientID, RefreshToken: mb.RefreshToken, Password: mb.Password, Provider: mb.Provider}
	target := strings.ToLower(strings.TrimSpace(email))
	deadline := time.Now().Add(codePollTimeout)
	p.appendLog(id, "开始自动读取 Muse 邮件验证码")
	round := 0
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		// 每轮单独限时：mailfetch 内部有 15s 的 HTTP 超时，这里再兜一层，
		// 避免某次请求卡死把整条注册流程拖住。
		roundCtx, roundCancel := context.WithTimeout(ctx, 45*time.Second)
		msgs, err := p.mail.ListMessages(roundCtx, acc, 15)
		roundCancel()
		if err == nil {
			// 收件人精确匹配：To 里含注册邮箱的才是发给本账号的信。
			for _, m := range msgs {
				if m.ReceivedAt.Before(since) || !strings.Contains(strings.ToLower(m.To), target) {
					continue
				}
				if code, ok := p.readCode(ctx, id, acc, m); ok {
					return code, nil
				}
			}
			// 兜底：To 匹配不上时按发件人/主题判断。
			for _, m := range msgs {
				if m.ReceivedAt.Before(since) || !looksLikeMuse(m) {
					continue
				}
				if code, ok := p.readCode(ctx, id, acc, m); ok {
					return code, nil
				}
			}
		} else {
			p.appendLog(id, "读取邮件暂时失败，继续重试: "+err.Error())
		}
		round++
		if round%15 == 0 {
			p.appendLog(id, fmt.Sprintf("已轮询 %d 轮，仍未收到 Muse 验证码邮件（最新邮件 %d 封）", round, len(msgs)))
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(codePollInterval):
		}
	}
	return "", fmt.Errorf("超时未收到 Muse 验证码邮件")
}

// codeMailTime 找到含该验证码邮件的收件时间，用于把下一次取码的 since 往后推
// （同一次注册里换出口后重新登录会再收一次码，不能让旧码被复用）。
func (p *Producer) codeMailTime(ctx context.Context, mailboxID uint, email, code string) time.Time {
	var mb models.Mailbox
	if err := p.db.First(&mb, mailboxID).Error; err != nil {
		return time.Time{}
	}
	acc := mailfetch.Account{Email: mb.Email, ClientID: mb.ClientID, RefreshToken: mb.RefreshToken, Password: mb.Password, Provider: mb.Provider}
	target := strings.ToLower(strings.TrimSpace(email))
	roundCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	msgs, err := p.mail.ListMessages(roundCtx, acc, 15)
	if err != nil {
		return time.Time{}
	}
	for _, m := range msgs {
		if !strings.Contains(strings.ToLower(m.To), target) {
			continue
		}
		// id=0：readCode 里的日志会因找不到记录而静默跳过，不产生噪音日志。
		if c, ok := p.readCode(ctx, 0, acc, m); ok && c == code {
			return m.ReceivedAt
		}
	}
	return time.Time{}
}

// readCode 先试邮件标题，再取正文抽码；取到码返回 true。
func (p *Producer) readCode(ctx context.Context, id uint, acc mailfetch.Account, m mailfetch.Message) (string, bool) {
	if code := extractMuseCode(m.Subject); code != "" {
		p.appendLog(id, "已从邮件标题读取验证码并自动提交")
		return code, true
	}
	full, gerr := p.mail.GetMessage(ctx, acc, m.ID)
	if gerr != nil {
		return "", false
	}
	if code := extractMuseCode(full.Subject + " " + full.Text); code != "" {
		p.appendLog(id, "已从邮件正文读取验证码并自动提交")
		return code, true
	}
	return "", false
}

// extractMuseCode 对去 HTML 标签的文本跑抽码正则链。
func extractMuseCode(s string) string {
	text := htmlTagRe.ReplaceAllString(s, " ")
	for _, re := range []*regexp.Regexp{codeWordRe, sixCodeRe, anyCodeRe} {
		if m := re.FindStringSubmatch(text); m != nil {
			return m[1]
		}
	}
	return ""
}

// exitIPStore 用数据库记录已用过的出口 IP（一个出口只建一个号）。
// 查库失败时不拦截（返回 false），避免一次 DB 抖动让整条注册完全跑不动。
type exitIPStore struct{ db *gorm.DB }

func (s exitIPStore) Used(ip string) bool {
	if strings.TrimSpace(ip) == "" {
		return false
	}
	var n int64
	if err := s.db.Model(&models.MuseExitIP{}).Where("ip = ?", ip).Count(&n).Error; err != nil {
		return false
	}
	return n > 0
}

func (s exitIPStore) Record(rec musereg.ExitIP) error {
	if strings.TrimSpace(rec.IP) == "" {
		return nil
	}
	row := models.MuseExitIP{
		IP: rec.IP, Country: rec.Country, City: rec.City, Org: rec.Org, Mode: rec.Mode,
	}
	return s.db.Clauses(clause.OnConflict{DoNothing: true}).Create(&row).Error
}

// noteRefusal 记录一次风控拒绝；连续到阈值就停掉「补新任务」，让正在跑的任务自然完成。
// 注意：不改用 StopAll——那会把并发中的其它任务中途掐断，留下半成品/误报超时。
func (p *Producer) noteRefusal(id uint) {
	p.mu.Lock()
	p.refusalStreak++
	streak := p.refusalStreak
	p.mu.Unlock()
	if streak < refusalStopThreshold {
		return
	}
	p.appendLog(id, fmt.Sprintf(
		"连续 %d 个账号被风控拒绝，停止补新任务（在跑的照常完成；请换 IP / 换邮箱域名 / 冷却后再试）",
		streak))
	p.endTopUp()
}

// resetRefusal 成功或普通失败后清零连续拒绝计数。
func (p *Producer) resetRefusal() {
	p.mu.Lock()
	p.refusalStreak = 0
	p.mu.Unlock()
}

func looksLikeMuse(m mailfetch.Message) bool {
	s := strings.ToLower(m.From + " " + m.FromName + " " + m.Subject)
	return strings.Contains(s, "muse") || strings.Contains(s, "verification code")
}

func (p *Producer) appendLog(id uint, line string) {
	var reg models.MuseRegistration
	if err := p.db.Select("log").First(&reg, id).Error; err != nil {
		return
	}
	p.db.Model(&models.MuseRegistration{}).Where("id = ?", id).
		Update("log", prodcore.AppendLogLine(reg.Log, line, maxLogBytes))
}

// acquireSlot 阻塞直到拿到并发槽位；ctx 取消时返回 false。
func (p *Producer) acquireSlot(ctx context.Context, id uint) bool {
	return p.AcquireSlot(ctx, func() {
		p.appendLog(id, "并发已满，排队等待空闲注册槽位")
	})
}

// pickMuseLease 取一个"干净"的 Muse 渠道出口：先探测 ipinfo，跳过移动运营商与地区不符的
// 出口（这类 IP 在 Meta 建号风控里风险更高），最多试 6 个。
func (p *Producer) pickMuseLease(ctx context.Context, id uint) (proxypool.Lease, error) {
	wantCountry := strings.ToUpper(strings.TrimSpace(p.country()))
	var lastErr error
	for i := 0; i < 6; i++ {
		if ctx.Err() != nil {
			return proxypool.Lease{}, ctx.Err()
		}
		l, err := p.AcquireProxy(ctx)
		if err != nil {
			return proxypool.Lease{}, err
		}
		if strings.TrimSpace(l.Proxy) == "" {
			return proxypool.Lease{}, fmt.Errorf("未启用 Muse 渠道代理（设置→渠道代理→Muse）")
		}
		info, perr := musereg.ProbeProxy(l.Proxy, 12*time.Second)
		if perr != nil {
			lastErr = fmt.Errorf("出口探活失败: %v", perr)
			p.appendLog(id, "代理出口探活失败，换一个")
			continue
		}
		if musereg.RiskyEgress(info.Org) {
			lastErr = fmt.Errorf("出口 %s (%s) 是移动运营商/机房，已跳过", info.IP, info.Org)
			p.appendLog(id, fmt.Sprintf("代理出口 %s（%s）是移动运营商/机房，风险高，换一个", info.IP, info.Org))
			continue
		}
		if wantCountry != "" && info.Country != "" && !strings.EqualFold(info.Country, wantCountry) {
			lastErr = fmt.Errorf("出口地区 %s 与设定 %s 不符，已跳过", info.Country, wantCountry)
			p.appendLog(id, fmt.Sprintf("代理出口地区 %s 与设定 %s 不符，换一个", info.Country, wantCountry))
			continue
		}
		return l, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("没有可用代理")
	}
	return proxypool.Lease{}, lastErr
}
