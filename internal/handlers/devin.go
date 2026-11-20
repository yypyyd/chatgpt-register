package handlers

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"chatgpt-register/internal/devinreg"
	"chatgpt-register/internal/livecheck"
	"chatgpt-register/internal/models"

	"github.com/gin-gonic/gin"
)

type devinStartInput struct {
	Email string `json:"email" binding:"required"`
	Note  string `json:"note"`
}

type devinProduceInput struct {
	Count int `json:"count" binding:"required"`
}

type devinCodeInput struct {
	Code string `json:"code" binding:"required"`
}

func (h *Handler) DevinList(c *gin.Context) {
	var regs []models.DevinRegistration
	q := h.DB.Order("updated_at desc, id desc")
	if s := c.Query("status"); s != "" {
		q = q.Where("status = ?", s)
	}
	if kw := c.Query("q"); kw != "" {
		like := "%" + kw + "%"
		q = q.Where("email LIKE ? OR note LIKE ?", like, like)
	}

	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	size, _ := strconv.Atoi(c.DefaultQuery("size", "20"))
	if page < 1 {
		page = 1
	}
	if size < 1 || size > 100 {
		size = 20
	}

	var total int64
	q.Model(&models.DevinRegistration{}).Count(&total)
	if err := q.Offset((page - 1) * size).Limit(size).Find(&regs).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	// 列表不返回敏感数据：AuthData(json:"-") 与日志一律清空。
	// 但要把「是否已有 CLI 会话」透出来，前端才知道该不该显示补会话按钮。
	for i := range regs {
		regs[i].HasSession = strings.Contains(regs[i].AuthData, `"session_token"`)
		regs[i].AuthData = ""
		regs[i].Log = ""
	}
	c.JSON(http.StatusOK, gin.H{"data": regs, "total": total, "page": page, "size": size})
}

func (h *Handler) DevinStart(c *gin.Context) {
	var in devinStartInput
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	reg, err := h.DevinProducer.Start(in.Email, in.Note)
	if err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusAccepted, reg)
}

func (h *Handler) DevinProduce(c *gin.Context) {
	var in devinProduceInput
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	regs, err := h.DevinProducer.StartFromAccounts(in.Count)
	if err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusAccepted, gin.H{"ok": true, "started": len(regs), "data": regs})
}

// DevinProduceStatus 返回 Devin 生产进度（待生产/在跑/已注册/失败）。
func (h *Handler) DevinProduceStatus(c *gin.Context) {
	c.JSON(http.StatusOK, h.DevinProducer.Snapshot())
}

// DevinProduceStop 停止所有在跑的 Devin 注册任务。
func (h *Handler) DevinProduceStop(c *gin.Context) {
	h.DevinProducer.StopAll()
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func (h *Handler) DevinSubmitCode(c *gin.Context) {
	id64, _ := strconv.ParseUint(c.Param("id"), 10, 64)
	var in devinCodeInput
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if err := h.DevinProducer.SubmitCode(uint(id64), in.Code); err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func (h *Handler) DevinStop(c *gin.Context) {
	id64, _ := strconv.ParseUint(c.Param("id"), 10, 64)
	h.DevinProducer.Stop(uint(id64))
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func (h *Handler) DevinDelete(c *gin.Context) {
	id64, _ := strconv.ParseUint(c.Param("id"), 10, 64)
	h.DevinProducer.Stop(uint(id64))
	if err := h.DB.Delete(&models.DevinRegistration{}, c.Param("id")).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func (h *Handler) DevinDeleteAll(c *gin.Context) {
	var regs []models.DevinRegistration
	h.DB.Select("id").Where("status IN ?", []string{"registering", "waiting_code"}).Find(&regs)
	for _, reg := range regs {
		h.DevinProducer.Stop(reg.ID)
	}
	r := h.DB.Where("1 = 1").Delete(&models.DevinRegistration{})
	if r.Error != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": r.Error.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"deleted": r.RowsAffected})
}

func (h *Handler) DevinLog(c *gin.Context) {
	var reg models.DevinRegistration
	if err := h.DB.First(&reg, c.Param("id")).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"email": reg.Email, "status": reg.Status,
		"note": reg.Note, "log": reg.Log,
		"has_shot": len(reg.Shot) > 0,
	})
}

func (h *Handler) DevinShot(c *gin.Context) {
	var reg models.DevinRegistration
	if err := h.DB.First(&reg, c.Param("id")).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}
	if len(reg.Shot) == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "暂无异常截图"})
		return
	}
	c.Data(http.StatusOK, "image/png", reg.Shot)
}

// DevinDownload 导出选中 Devin 账号的登录 token 与站点 Cookie，
// 仅对已注册且有会话数据的记录开放。
// 请求体：{ "ids": [1,2,3], "format": "string|json|array|cpa", "unshipped_only": false }。
// unshipped_only=true 时忽略 ids，导出全部已注册且未出库的账号。
//   - string：Bearer token（单账号 .txt，多账号 .zip）
//   - json  ：单个 Devin 的凭据 JSON 对象（单账号 .json，多账号 .zip）
//   - array ：多个 Devin 批量的凭据数组，始终单个 .json 文件
//   - cpa   ：CLIProxyAPI auth-dir 的 Devin 凭证（每账号一个 devin-<邮箱>.json，
//     单账号直接返 JSON，多账号返 ZIP）
//   - account：每行「邮箱----密码」的纯文本账号表，多账号合并成同一个 .txt
func (h *Handler) DevinDownload(c *gin.Context) {
	var in struct {
		IDs           []uint `json:"ids"`
		Format        string `json:"format"`
		UnshippedOnly bool   `json:"unshipped_only"`
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if len(in.IDs) == 0 && !in.UnshippedOnly {
		c.JSON(http.StatusBadRequest, gin.H{"error": "未选择 Devin 账号"})
		return
	}
	if in.Format == "" {
		in.Format = "string"
	}
	if in.Format != "string" && in.Format != "json" && in.Format != "array" && in.Format != "cpa" &&
		in.Format != "account" && in.Format != "account_oauth" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "不支持的导出格式"})
		return
	}

	var regs []models.DevinRegistration
	q := h.DB.Where("status = ?", "registered")
	// 账号密码表不依赖登录凭据，没抓到 auth_data 的成功账号也要能导出。
	if in.Format != "account" && in.Format != "account_oauth" {
		q = q.Where("auth_data <> ''")
	}
	if in.UnshippedOnly {
		q = q.Where("shipped = ?", false)
	} else {
		q = q.Where("id IN ?", in.IDs)
	}
	if err := q.Find(&regs).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if len(regs) == 0 {
		if in.UnshippedOnly {
			c.JSON(http.StatusBadRequest, gin.H{"error": "没有已注册未出库的 Devin 账号"})
			return
		}
		c.JSON(http.StatusBadRequest, gin.H{"error": "所选 Devin 账号没有可导出的数据"})
		return
	}

	ids := make([]uint, 0, len(regs))
	for _, r := range regs {
		ids = append(ids, r.ID)
	}
	// 导出即出库。
	h.DB.Model(&models.DevinRegistration{}).Where("id IN ?", ids).Update("shipped", true)

	stamp := time.Now().UTC().Format("20060102_150405")
	switch in.Format {
	case "string":
		if len(regs) == 1 {
			c.Header("Content-Disposition", `attachment; filename="devin-`+safeFileName(regs[0].Email)+`.txt"`)
			c.Data(http.StatusOK, "text/plain; charset=utf-8", []byte(devinToken(regs[0].AuthData)))
			return
		}
		h.devinZipEntries(c, "devin_tokens_"+stamp+".zip", regs, func(r models.DevinRegistration) (string, []byte) {
			return "devin-" + safeFileName(r.Email) + ".txt", []byte(devinToken(r.AuthData))
		})
	case "json":
		if len(regs) == 1 {
			out, _ := json.MarshalIndent(devinExportObject(regs[0]), "", "  ")
			c.Header("Content-Disposition", `attachment; filename="devin-`+safeFileName(regs[0].Email)+`.json"`)
			c.Data(http.StatusOK, "application/json; charset=utf-8", out)
			return
		}
		h.devinZipEntries(c, "devin_tokens_"+stamp+".zip", regs, func(r models.DevinRegistration) (string, []byte) {
			out, _ := json.MarshalIndent(devinExportObject(r), "", "  ")
			return "devin-" + safeFileName(r.Email) + ".json", out
		})
	case "array":
		arr := make([]map[string]any, 0, len(regs))
		for _, r := range regs {
			arr = append(arr, devinExportObject(r))
		}
		out, _ := json.MarshalIndent(arr, "", "  ")
		c.Header("Content-Disposition", `attachment; filename="devin_tokens_array_`+stamp+`.json"`)
		c.Data(http.StatusOK, "application/json; charset=utf-8", out)
	case "cpa":
		files := make([]exportFile, 0, len(regs))
		for _, r := range regs {
			out, _ := json.MarshalIndent(devinCPACredential(r), "", "  ")
			files = append(files, exportFile{name: "devin-" + safeFileName(r.Email) + ".json", data: out})
		}
		writeExportFiles(c, files, "devin-cpa.zip")
	case "account", "account_oauth":
		// 每行一个账号，多账号合并进同一个 txt，便于批量导入 vwdevin-switch。
		withOAuth := in.Format == "account_oauth"
		name := "devin_accounts_" + stamp + ".txt"
		if len(regs) == 1 {
			name = "devin-" + safeFileName(regs[0].Email) + "-account.txt"
		}
		c.Header("Content-Disposition", `attachment; filename="`+name+`"`)
		c.Data(http.StatusOK, "text/plain; charset=utf-8", []byte(strings.Join(h.devinAccountLines(regs, withOAuth), "\n")))
	}
}

// devinCPACredential 构造 CLIProxyAPI auth-dir 里的 Devin 凭证文件。
//
// 字段对齐 CLIProxyAPI 的 internal/auth/devin（type/api_key/session_token/
// user_name/user_id/org_id/base_url/auth_kind），上游推理走 server.codeium.com。
//
// api_key 与 session_token 都必须是 devin-session-token$<JWT>：
// CLIProxyAPI 的 CreateAuthRecord 把两者都写成 FormatSessionToken(token)，
// 而 /v3/self、server.codeium.com 只认带前缀的鉴权头。注册时拿到的
// auth1_xxx 只够开网页，填进来会得到上游 400 invalid api key。
//
// 老记录没有 CLI 会话时退回 auth1 token，并标记 cpa_ready=false，
// 免得整批导出看起来正常却全是坏号。
func devinCPACredential(r models.DevinRegistration) map[string]any {
	var auth map[string]any
	_ = json.Unmarshal([]byte(r.AuthData), &auth)

	token := devinToken(r.AuthData)
	userID, _ := auth["user_id"].(string)
	orgID, _ := auth["org_id"].(string)
	userName, _ := auth["user_name"].(string)

	sessionToken, _ := auth["session_token"].(string)
	sessionToken = devinFormatSessionToken(sessionToken)
	ready := sessionToken != ""
	if !ready {
		// 没有 CLI 会话，退回 auth1 token；下游会 400，所以显式标注。
		sessionToken = token
	}

	obj := map[string]any{
		"type":          "devin",
		"api_key":       sessionToken,
		"session_token": sessionToken,
		// auth1_token 是网页会话 token，CLIProxyAPI 不认也不用（它有 api_key 就够），
		// 但 vwdevin-switch 这类换登插件只认它：能直接换 IDE 登录码。
		// 只带 session_token 的话插件会 403 "not accessible with a Windsurf session token"。
		"auth1_token": token,
		"email":       r.Email,
		"base_url":    "https://server.codeium.com",
		"auth_kind":   "oauth",
		"user_id":     userID,
		"org_id":      orgID,
		"cpa_ready":   ready,
		"exported_at": time.Now().UTC().Format(time.RFC3339),
	}
	if userName != "" {
		obj["user_name"] = userName
	}
	if webapp, ok := auth["webapp_host"].(string); ok && webapp != "" {
		obj["webapp_host"] = webapp
	}
	if cookies := devinCookies(r.AuthData); len(cookies) > 0 {
		obj["cookies"] = cookies
		obj["cookie_string"] = devinCookieString(r.AuthData)
	}
	if v, ok := auth["proxy"]; ok {
		obj["proxy"] = v
	}
	return obj
}

// devinFormatSessionToken 给 JWT 补 devin-session-token$ 前缀，已带前缀则原样返回。
// 与 internal/devinreg.FormatSessionToken 保持一致的语义（此处不引用以避免包循环）。
func devinFormatSessionToken(raw string) string {
	t := strings.TrimSpace(raw)
	const prefix = "devin-session-token$"
	if t == "" || strings.HasPrefix(t, prefix) {
		return t
	}
	return prefix + t
}

func (h *Handler) devinZipEntries(c *gin.Context, name string, regs []models.DevinRegistration, build func(models.DevinRegistration) (string, []byte)) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, r := range regs {
		fname, data := build(r)
		entry, err := zw.Create(fname)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "创建压缩包失败"})
			return
		}
		if _, err = entry.Write(data); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "写入压缩包失败"})
			return
		}
	}
	if err := zw.Close(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "完成压缩包失败"})
		return
	}
	c.Header("Content-Disposition", `attachment; filename="`+name+`"`)
	c.Data(http.StatusOK, "application/zip", buf.Bytes())
}

// devinCookies 从 AuthData 里解析出 Cookie 列表（含元数据）。
func devinCookies(authData string) []map[string]any {
	var auth map[string]any
	_ = json.Unmarshal([]byte(authData), &auth)
	raw, _ := auth["cookies"].([]any)
	out := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		if m, ok := item.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

// devinCookieString 拼成浏览器 Cookie 头字符串：k=v; k=v; ...
func devinCookieString(authData string) string {
	var parts []string
	for _, ck := range devinCookies(authData) {
		name, _ := ck["name"].(string)
		if strings.TrimSpace(name) == "" {
			continue
		}
		value, _ := ck["value"].(string)
		parts = append(parts, name+"="+value)
	}
	return strings.Join(parts, "; ")
}

// devinToken 从 AuthData 里取出 auth1 Bearer token。
func devinToken(authData string) string {
	var auth map[string]any
	_ = json.Unmarshal([]byte(authData), &auth)
	token, _ := auth["token"].(string)
	return strings.TrimSpace(token)
}

// devinAccountLines 生成「邮箱----密码」格式的账号行。
//
// Devin 走邮箱验证码注册，记录上的 Password 一直是空的；密码列回退到
// 邮箱池（mailboxes）里同一邮箱的密码——vwdevin-switch 正是用这个邮箱密码
// 现场换 Microsoft Graph token 收 Devin 的 6 位验证码，所以必须是邮箱密码。
// 两处都为空时保留空密码位，格式不破。
//
// withOAuth=true 时追加 client_id 与 refresh_token（4 段：
// 邮箱----密码----client_id----refresh_token），扩展会优先用 refresh_token
// 免登录换 Graph token，邮箱改密/风控时更稳。
func (h *Handler) devinAccountLines(regs []models.DevinRegistration, withOAuth bool) []string {
	type mailboxCred struct {
		password     string
		clientID     string
		refreshToken string
	}
	cred := make(map[string]mailboxCred, len(regs))
	emails := make([]string, 0, len(regs))
	for _, r := range regs {
		emails = append(emails, r.Email)
	}
	if len(emails) > 0 {
		var mbs []models.Mailbox
		if err := h.DB.Select("email", "password", "client_id", "refresh_token").
			Where("email IN ?", emails).Find(&mbs).Error; err == nil {
			for _, mb := range mbs {
				cred[mb.Email] = mailboxCred{
					password:     strings.TrimSpace(mb.Password),
					clientID:     strings.TrimSpace(mb.ClientID),
					refreshToken: strings.TrimSpace(mb.RefreshToken),
				}
			}
		}
	}

	lines := make([]string, 0, len(regs))
	for _, r := range regs {
		c := cred[r.Email]
		p := strings.TrimSpace(r.Password)
		if p == "" {
			p = c.password
		}
		line := r.Email + "----" + p
		if withOAuth {
			line += "----" + c.clientID + "----" + c.refreshToken
		}
		lines = append(lines, line)
	}
	return lines
}

// devinExportObject 构造单个 Devin 账号的导出对象（凭据 JSON 对象 / 数组元素）。
func devinExportObject(r models.DevinRegistration) map[string]any {
	var auth map[string]any
	_ = json.Unmarshal([]byte(r.AuthData), &auth)

	cookies := devinCookies(r.AuthData)
	cookieMap := map[string]string{}
	for _, ck := range cookies {
		name, _ := ck["name"].(string)
		if strings.TrimSpace(name) == "" {
			continue
		}
		value, _ := ck["value"].(string)
		cookieMap[name] = value
	}
	obj := map[string]any{
		"email":         r.Email,
		"platform":      "devin",
		"token":         devinToken(r.AuthData),
		"cookie_string": devinCookieString(r.AuthData),
		"cookies_map":   cookieMap,
		"cookies":       cookies,
	}
	for _, key := range []string{
		"user_id", "signup_consent", "captured_at", "proxy",
	} {
		if v, ok := auth[key]; ok {
			obj[key] = v
		}
	}
	return obj
}

/* ===================== 测活 ===================== */

func (h *Handler) DevinLiveCheckStart(c *gin.Context) {
	var in liveCheckReq
	_ = c.ShouldBindJSON(&in)
	runner := h.liveRunnerFor("devin")
	if !runner.tryStart() {
		c.JSON(http.StatusConflict, gin.H{"error": "已有测活任务进行中"})
		return
	}
	items, err := h.loadDevinItems(in.IDs)
	if err != nil {
		runner.finish("加载账号失败")
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if len(items) == 0 {
		runner.finish("没有可测活的账号")
		c.JSON(http.StatusBadRequest, gin.H{"error": "没有可测活的 Devin 账号（需已注册且有会话数据）"})
		return
	}
	runner.setTotal(len(items))
	go func() {
		defer runner.finish("")
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
		defer cancel()
		livecheck.CheckDevin(ctx, items, func(chunk map[uint]string) {
			for id, st := range chunk {
				h.applyDevinAlive(id, st)
				runner.tally(st)
			}
		})
	}()
	c.JSON(http.StatusOK, gin.H{"ok": true, "total": len(items)})
}

func (h *Handler) DevinLiveCheckStatus(c *gin.Context) {
	c.JSON(http.StatusOK, h.liveRunnerFor("devin").snapshot())
}

func (h *Handler) DevinLiveCheckOne(c *gin.Context) {
	id64, _ := strconv.ParseUint(c.Param("id"), 10, 64)
	item, ok := h.loadDevinItem(uint(id64))
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "该 Devin 账号没有可测活的会话数据"})
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	st := livecheck.CheckDevin(ctx, []livecheck.DevinItem{item}, nil)[item.ID]
	if st == "" {
		st = livecheck.StatusUnknown
	}
	now := h.applyDevinAlive(item.ID, st)
	c.JSON(http.StatusOK, gin.H{"id": item.ID, "alive": st, "checked_at": now})
}

// DevinRefreshCLISession 给已注册但缺少 CLI 会话的老账号补一份 session token。
//
// 早期版本只保存了 auth1 token，导出的 CPA 凭据被上游 400 invalid api key 拒掉。
// 这里用保存的 auth1 token 重新走 post-auth → PKCE → cli/token，把结果写回
// auth_data，不需要重新注册，也不消耗邮箱验证码。
func (h *Handler) DevinRefreshCLISession(c *gin.Context) {
	id64, _ := strconv.ParseUint(c.Param("id"), 10, 64)
	var reg models.DevinRegistration
	if err := h.DB.First(&reg, uint(id64)).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "账号不存在"})
		return
	}
	var auth map[string]any
	if err := json.Unmarshal([]byte(reg.AuthData), &auth); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "该账号没有可用的登录凭据"})
		return
	}
	token, _ := auth["token"].(string)
	if strings.TrimSpace(token) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "该账号没有 auth1 token"})
		return
	}
	proxy, _ := auth["proxy"].(string)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	sess, err := devinreg.FetchCLISession(ctx, token, proxy, nil)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
		return
	}

	auth["session_token"] = sess.Prefixed
	auth["cli_token"] = sess.Token
	auth["org_id"] = sess.OrgID
	if sess.OrgName != "" {
		auth["org_name"] = sess.OrgName
	}
	if sess.UserName != "" {
		auth["user_name"] = sess.UserName
	}
	if sess.WebappHost != "" {
		auth["webapp_host"] = sess.WebappHost
	}
	raw, _ := json.MarshalIndent(auth, "", "  ")
	if err := h.DB.Model(&models.DevinRegistration{}).Where("id = ?", reg.ID).
		Update("auth_data", string(raw)).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "保存凭据失败"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"id": reg.ID, "org_id": sess.OrgID, "session_token": sess.Prefixed})
}

func (h *Handler) applyDevinAlive(id uint, st string) time.Time {
	now := time.Now()
	h.DB.Model(&models.DevinRegistration{}).Where("id = ?", id).
		Updates(map[string]any{"alive": st, "alive_checked_at": now})
	return now
}

func (h *Handler) loadDevinItems(ids []uint) ([]livecheck.DevinItem, error) {
	var regs []models.DevinRegistration
	q := h.DB.Select("id", "auth_data").Where("auth_data <> ''")
	if len(ids) > 0 {
		q = q.Where("id IN ?", ids)
	} else {
		q = q.Where("status = ?", "registered")
	}
	if err := q.Find(&regs).Error; err != nil {
		return nil, err
	}
	items := make([]livecheck.DevinItem, 0, len(regs))
	for _, r := range regs {
		items = append(items, devinItemFromAuth(r.ID, r.AuthData))
	}
	return items, nil
}

func (h *Handler) loadDevinItem(id uint) (livecheck.DevinItem, bool) {
	var r models.DevinRegistration
	if err := h.DB.Select("id", "auth_data").First(&r, id).Error; err != nil {
		return livecheck.DevinItem{}, false
	}
	if r.AuthData == "" {
		return livecheck.DevinItem{}, false
	}
	item := devinItemFromAuth(r.ID, r.AuthData)
	if item.Token == "" {
		return livecheck.DevinItem{}, false
	}
	return item, true
}

func devinItemFromAuth(id uint, authData string) livecheck.DevinItem {
	var meta struct {
		Proxy string `json:"proxy"`
	}
	_ = json.Unmarshal([]byte(authData), &meta)
	return livecheck.DevinItemFromAuthJSON(id, authData, meta.Proxy)
}
