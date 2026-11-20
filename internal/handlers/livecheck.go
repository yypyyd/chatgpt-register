package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"sync"
	"time"

	"chatgpt-register/internal/chatgptauth"
	"chatgpt-register/internal/livecheck"
	"chatgpt-register/internal/models"

	"github.com/gin-gonic/gin"
)

// liveCheckReq 批量测活请求体：ids 为空表示测活全部"已注册且有会话数据"的账号，
// 否则只测选中的这些账号。
type liveCheckReq struct {
	IDs []uint `json:"ids"`
}

// liveRunner 跟踪单个平台一次批量测活任务的进度（只在内存里，供页面轮询展示）。
// 每个平台一个 runner，同一平台同一时刻只允许一个批量任务在跑。
type liveRunner struct {
	mu      sync.Mutex
	running bool
	total   int
	done    int
	alive   int
	dead    int
	unknown int
	message string
}

func newLiveRunners() map[string]*liveRunner {
	return map[string]*liveRunner{
		"devin":     {},
		"chatgpt":  {},
		"grok":     {},
		"adobe":    {},
		"leonardo": {},
		"lovart":   {},
	}
}

// tryStart 尝试占用 runner；已有任务在跑则返回 false。
func (r *liveRunner) tryStart() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.running {
		return false
	}
	r.running = true
	r.total, r.done, r.alive, r.dead, r.unknown = 0, 0, 0, 0, 0
	r.message = "测活中..."
	return true
}

func (r *liveRunner) setTotal(n int) {
	r.mu.Lock()
	r.total = n
	r.mu.Unlock()
}

func (r *liveRunner) tally(status string) {
	r.mu.Lock()
	r.done++
	switch status {
	case livecheck.StatusAlive:
		r.alive++
	case livecheck.StatusDead:
		r.dead++
	default:
		r.unknown++
	}
	r.mu.Unlock()
}

func (r *liveRunner) finish(msg string) {
	r.mu.Lock()
	r.running = false
	if msg != "" {
		r.message = msg
	} else {
		r.message = "测活完成"
	}
	r.mu.Unlock()
}

func (r *liveRunner) snapshot() gin.H {
	r.mu.Lock()
	defer r.mu.Unlock()
	return gin.H{
		"running": r.running,
		"total":   r.total,
		"done":    r.done,
		"alive":   r.alive,
		"dead":    r.dead,
		"unknown": r.unknown,
		"message": r.message,
	}
}

func (h *Handler) liveRunnerFor(platform string) *liveRunner {
	if h.Live == nil {
		return &liveRunner{}
	}
	if r, ok := h.Live[platform]; ok {
		return r
	}
	return &liveRunner{}
}

/* ===================== ChatGPT ===================== */

func (h *Handler) LiveCheckStart(c *gin.Context) {
	var in liveCheckReq
	_ = c.ShouldBindJSON(&in)
	runner := h.liveRunnerFor("chatgpt")
	if !runner.tryStart() {
		c.JSON(http.StatusConflict, gin.H{"error": "已有测活任务进行中"})
		return
	}
	regs, err := h.loadCGRegistrations(in.IDs)
	if err != nil {
		runner.finish("加载账号失败")
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if len(regs) == 0 {
		runner.finish("没有可测活的账号")
		c.JSON(http.StatusBadRequest, gin.H{"error": "没有可测活的账号（需已注册且有会话数据）"})
		return
	}
	runner.setTotal(len(regs))
	go func() {
		defer runner.finish("")
		ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
		defer cancel()
		result := h.runGPTCredentialBatch(ctx, regs)
		for _, out := range result.Outcomes {
			runner.tally(credentialOutcomeAlive(out))
		}
	}()
	c.JSON(http.StatusOK, gin.H{"ok": true, "total": len(regs)})
}

func (h *Handler) settingValue(key string) string {
	var s models.Setting
	if err := h.DB.Where("key = ?", key).First(&s).Error; err != nil {
		return ""
	}
	return s.Value
}

func (h *Handler) LiveCheckStatus(c *gin.Context) {
	c.JSON(http.StatusOK, h.liveRunnerFor("chatgpt").snapshot())
}

func (h *Handler) LiveCheckOne(c *gin.Context) {
	id64, _ := strconv.ParseUint(c.Param("id"), 10, 64)
	var reg models.Registration
	if err := h.DB.Select("id").Where("status = ?", "registered").First(&reg, uint(id64)).Error; err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "该账号不是可检测的已注册账号"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 2*time.Minute)
	defer cancel()
	result := h.runGPTCredentialBatch(ctx, []models.Registration{reg})
	out := result.Outcomes[0]
	updated := out.Registration
	c.JSON(http.StatusOK, gin.H{
		"id": reg.ID, "alive": credentialOutcomeAlive(out),
		"account_credential_status": updated.AccountCredentialStatus,
		"access_token_status":       updated.AccessTokenStatus,
		"token_last_verified_at":    updated.TokenLastVerifiedAt,
		"token_last_error_code":     updated.TokenLastErrorCode,
		"needs_relogin":             updated.NeedsRelogin,
		"category":                  out.Category,
	})
}

func (h *Handler) loadCGRegistrations(ids []uint) ([]models.Registration, error) {
	var regs []models.Registration
	q := h.DB.Select("id").Where("status = ?", "registered")
	if len(ids) > 0 {
		q = q.Where("id IN ?", ids)
	}
	if err := q.Find(&regs).Error; err != nil {
		return nil, err
	}
	return regs, nil
}

func credentialOutcomeAlive(out chatgptauth.Outcome) string {
	if out.Exportable {
		return livecheck.StatusAlive
	}
	switch out.Category {
	case chatgptauth.CategoryTokenRevoked, chatgptauth.CategoryNeedsRelogin:
		return livecheck.StatusDead
	default:
		return livecheck.StatusUnknown
	}
}

/* ===================== Grok ===================== */

func (h *Handler) GrokLiveCheckStart(c *gin.Context) {
	var in liveCheckReq
	_ = c.ShouldBindJSON(&in)
	runner := h.liveRunnerFor("grok")
	if !runner.tryStart() {
		c.JSON(http.StatusConflict, gin.H{"error": "已有测活任务进行中"})
		return
	}
	items, err := h.loadGrokItems(in.IDs)
	if err != nil {
		runner.finish("加载账号失败")
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if len(items) == 0 {
		runner.finish("没有可测活的账号")
		c.JSON(http.StatusBadRequest, gin.H{"error": "没有可测活的 Grok 账号（需已注册且有会话数据）"})
		return
	}
	runner.setTotal(len(items))
	go func() {
		defer runner.finish("")
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
		defer cancel()
		livecheck.CheckGrok(ctx, items, func(chunk map[uint]livecheck.GrokResult) {
			for id, res := range chunk {
				h.applyGrokAlive(id, res)
				runner.tally(res.Status)
			}
		})
	}()
	c.JSON(http.StatusOK, gin.H{"ok": true, "total": len(items)})
}

func (h *Handler) GrokLiveCheckStatus(c *gin.Context) {
	c.JSON(http.StatusOK, h.liveRunnerFor("grok").snapshot())
}

func (h *Handler) GrokLiveCheckOne(c *gin.Context) {
	id64, _ := strconv.ParseUint(c.Param("id"), 10, 64)
	item, ok := h.loadGrokItem(uint(id64))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "该 Grok 账号没有可测活的会话数据"})
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	res := livecheck.CheckGrok(ctx, []livecheck.GrokItem{item}, nil)[item.ID]
	if res.Status == "" {
		res.Status = livecheck.StatusUnknown
	}
	now := h.applyGrokAlive(item.ID, res)
	c.JSON(http.StatusOK, gin.H{"id": item.ID, "alive": res.Status, "console_quota": res.Quota, "checked_at": now})
}

// applyGrokAlive 写回测活结果；额度只在本次拿到时覆盖，避免 unknown 抹掉旧值。
func (h *Handler) applyGrokAlive(id uint, res livecheck.GrokResult) time.Time {
	now := time.Now()
	fields := map[string]any{"alive": res.Status, "alive_checked_at": now}
	if res.Quota != "" {
		fields["console_quota"] = res.Quota
	}
	h.DB.Model(&models.GrokRegistration{}).Where("id = ?", id).Updates(fields)
	return now
}

func (h *Handler) loadGrokItems(ids []uint) ([]livecheck.GrokItem, error) {
	var regs []models.GrokRegistration
	q := h.DB.Select("id", "auth_data").Where("auth_data <> ''")
	if len(ids) > 0 {
		q = q.Where("id IN ?", ids)
	} else {
		q = q.Where("status = ?", "registered")
	}
	if err := q.Find(&regs).Error; err != nil {
		return nil, err
	}
	items := make([]livecheck.GrokItem, 0, len(regs))
	for _, r := range regs {
		items = append(items, grokLiveItem(r))
	}
	return items, nil
}

func (h *Handler) loadGrokItem(id uint) (livecheck.GrokItem, bool) {
	var r models.GrokRegistration
	if err := h.DB.Select("id", "auth_data").First(&r, id).Error; err != nil {
		return livecheck.GrokItem{}, false
	}
	if r.AuthData == "" {
		return livecheck.GrokItem{}, false
	}
	return grokLiveItem(r), true
}

// grokLiveItem 组装测活所需凭据：sso token（Console 探测）+ cpa 刷新凭据（回退）。
func grokLiveItem(r models.GrokRegistration) livecheck.GrokItem {
	refresh, endpoint, clientID := grokRefreshCreds(r.AuthData)
	return livecheck.GrokItem{
		ID: r.ID, SSO: grokSSOToken(r.AuthData),
		RefreshToken: refresh, TokenEndpoint: endpoint, ClientID: clientID,
	}
}

// grokRefreshCreds 从 AuthData.cpa_xai 取出 refresh_token / token 端点 / client_id。
func grokRefreshCreds(authData string) (refresh, endpoint, clientID string) {
	var m map[string]any
	if json.Unmarshal([]byte(authData), &m) != nil {
		return "", "", ""
	}
	cpa, _ := m["cpa_xai"].(map[string]any)
	if cpa == nil {
		return "", "", ""
	}
	refresh, _ = cpa["refresh_token"].(string)
	endpoint, _ = cpa["token_endpoint"].(string)
	clientID, _ = cpa["client_id"].(string)
	return refresh, endpoint, clientID
}

/* ===================== Adobe ===================== */

func (h *Handler) AdobeLiveCheckStart(c *gin.Context) {
	var in liveCheckReq
	_ = c.ShouldBindJSON(&in)
	runner := h.liveRunnerFor("adobe")
	if !runner.tryStart() {
		c.JSON(http.StatusConflict, gin.H{"error": "已有测活任务进行中"})
		return
	}
	items, err := h.loadAdobeItems(in.IDs)
	if err != nil {
		runner.finish("加载账号失败")
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if len(items) == 0 {
		runner.finish("没有可测活的账号")
		c.JSON(http.StatusBadRequest, gin.H{"error": "没有可测活的 Adobe 账号（需已注册且有会话数据）"})
		return
	}
	runner.setTotal(len(items))
	go func() {
		defer runner.finish("")
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
		defer cancel()
		livecheck.CheckAdobe(ctx, items, func(chunk map[uint]string) {
			for id, st := range chunk {
				h.applyAdobeAlive(id, st)
				runner.tally(st)
			}
		})
	}()
	c.JSON(http.StatusOK, gin.H{"ok": true, "total": len(items)})
}

func (h *Handler) AdobeLiveCheckStatus(c *gin.Context) {
	c.JSON(http.StatusOK, h.liveRunnerFor("adobe").snapshot())
}

func (h *Handler) AdobeLiveCheckOne(c *gin.Context) {
	id64, _ := strconv.ParseUint(c.Param("id"), 10, 64)
	item, ok := h.loadAdobeItem(uint(id64))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "该 Adobe 账号没有可测活的会话数据"})
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	res := livecheck.CheckAdobe(ctx, []livecheck.AdobeItem{item}, nil)
	st := res[item.ID]
	if st == "" {
		st = livecheck.StatusUnknown
	}
	now := h.applyAdobeAlive(item.ID, st)
	c.JSON(http.StatusOK, gin.H{"id": item.ID, "alive": st, "checked_at": now})
}

func (h *Handler) applyAdobeAlive(id uint, st string) time.Time {
	now := time.Now()
	h.DB.Model(&models.AdobeRegistration{}).Where("id = ?", id).
		Updates(map[string]any{"alive": st, "alive_checked_at": now})
	// 旧版仅因 ARP 失败挡住的库存，必须经真实 Cookie 验证通过后才能恢复。
	if st == livecheck.StatusAlive {
		h.DB.Model(&models.AdobeRegistration{}).
			Where("id = ? AND arp_failed = ? AND status IN ? AND auth_data <> ''", id, true, []string{"register_failed", "account_exists"}).
			Updates(map[string]any{"status": "registered", "arp_failed": false, "note": "Cookie 登录已验证，生图会话由下游维护"})
	}
	return now
}

func (h *Handler) loadAdobeItems(ids []uint) ([]livecheck.AdobeItem, error) {
	var regs []models.AdobeRegistration
	q := h.DB.Select("id", "auth_data").Where("auth_data <> ''")
	if len(ids) > 0 {
		q = q.Where("id IN ?", ids)
	} else {
		q = q.Where("status = ?", "registered")
	}
	if err := q.Find(&regs).Error; err != nil {
		return nil, err
	}
	items := make([]livecheck.AdobeItem, 0, len(regs))
	for _, r := range regs {
		items = append(items, livecheck.AdobeItem{ID: r.ID, Cookies: adobeLiveCookies(r.AuthData)})
	}
	return items, nil
}

func (h *Handler) loadAdobeItem(id uint) (livecheck.AdobeItem, bool) {
	var r models.AdobeRegistration
	if err := h.DB.Select("id", "auth_data").First(&r, id).Error; err != nil {
		return livecheck.AdobeItem{}, false
	}
	if r.AuthData == "" {
		return livecheck.AdobeItem{}, false
	}
	return livecheck.AdobeItem{ID: r.ID, Cookies: adobeLiveCookies(r.AuthData)}, true
}

// adobeLiveCookies 把 AuthData 里的 Cookie 列表转成测活所需结构。
func adobeLiveCookies(authData string) []livecheck.AdobeCookie {
	raw := adobeCookies(authData)
	out := make([]livecheck.AdobeCookie, 0, len(raw))
	for _, m := range raw {
		name, _ := m["name"].(string)
		if name == "" {
			continue
		}
		out = append(out, livecheck.AdobeCookie{
			Name:     name,
			Value:    asString(m["value"]),
			Domain:   asString(m["domain"]),
			Path:     asString(m["path"]),
			Secure:   asBool(m["secure"]),
			HTTPOnly: asBool(m["httpOnly"]),
			Expires:  asFloat(m["expires"]),
			SameSite: asString(m["sameSite"]),
		})
	}
	return out
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

func asBool(v any) bool {
	b, _ := v.(bool)
	return b
}

func asFloat(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case int:
		return float64(n)
	case json.Number:
		f, _ := n.Float64()
		return f
	default:
		return 0
	}
}
