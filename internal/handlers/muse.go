package handlers

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"chatgpt-register/internal/models"

	"github.com/gin-gonic/gin"
)

type museStartInput struct {
	Email string `json:"email" binding:"required"`
	Note  string `json:"note"`
}

type museProduceInput struct {
	Count int `json:"count" binding:"required"`
}

type museCodeInput struct {
	Code string `json:"code" binding:"required"`
}

func (h *Handler) MuseList(c *gin.Context) {
	var regs []models.MuseRegistration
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
	q.Model(&models.MuseRegistration{}).Count(&total)
	if err := q.Offset((page - 1) * size).Limit(size).Find(&regs).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	// 列表不返回敏感数据：AuthData(json:"-") 与日志一律清空。
	for i := range regs {
		regs[i].AuthData = ""
		regs[i].Log = ""
	}
	c.JSON(http.StatusOK, gin.H{"data": regs, "total": total, "page": page, "size": size})
}

func (h *Handler) MuseStart(c *gin.Context) {
	var in museStartInput
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	reg, err := h.MuseProducer.Start(in.Email, in.Note)
	if err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusAccepted, reg)
}

func (h *Handler) MuseProduce(c *gin.Context) {
	var in museProduceInput
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	regs, err := h.MuseProducer.StartFromAccounts(in.Count)
	if err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusAccepted, gin.H{"ok": true, "started": len(regs), "data": regs})
}

// MuseProduceStatus 返回 Muse 生产进度（待生产/在跑/已注册/失败）。
func (h *Handler) MuseProduceStatus(c *gin.Context) {
	c.JSON(http.StatusOK, h.MuseProducer.Snapshot())
}

// MuseProduceStop 停止所有在跑的 Muse 注册任务。
func (h *Handler) MuseProduceStop(c *gin.Context) {
	h.MuseProducer.StopAll()
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func (h *Handler) MuseSubmitCode(c *gin.Context) {
	id64, _ := strconv.ParseUint(c.Param("id"), 10, 64)
	var in museCodeInput
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if err := h.MuseProducer.SubmitCode(uint(id64), in.Code); err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func (h *Handler) MuseStop(c *gin.Context) {
	id64, _ := strconv.ParseUint(c.Param("id"), 10, 64)
	h.MuseProducer.Stop(uint(id64))
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func (h *Handler) MuseDelete(c *gin.Context) {
	id64, _ := strconv.ParseUint(c.Param("id"), 10, 64)
	h.MuseProducer.Stop(uint(id64))
	if err := h.DB.Delete(&models.MuseRegistration{}, c.Param("id")).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func (h *Handler) MuseDeleteAll(c *gin.Context) {
	var regs []models.MuseRegistration
	h.DB.Select("id").Where("status IN ?", []string{"registering", "waiting_code"}).Find(&regs)
	for _, reg := range regs {
		h.MuseProducer.Stop(reg.ID)
	}
	r := h.DB.Where("1 = 1").Delete(&models.MuseRegistration{})
	if r.Error != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": r.Error.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"deleted": r.RowsAffected})
}

func (h *Handler) MuseLog(c *gin.Context) {
	var reg models.MuseRegistration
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

func (h *Handler) MuseShot(c *gin.Context) {
	var reg models.MuseRegistration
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

// MuseDownload 导出选中 Muse 账号的注册凭据（邮箱 + 姓名 + 生日 + 验证码），
// 仅对已注册的记录开放。
// 请求体：{ "ids": [1,2,3], "format": "string|json|array", "unshipped_only": false }。
// unshipped_only=true 时忽略 ids，导出全部已注册且未出库的账号。
//   - string：每行 `email|first|last|birthday|code|country`（单账号 .txt，多账号 .zip）
//   - json  ：单个 Muse 账号的凭据 JSON 对象（单账号 .json，多账号 .zip）
//   - array ：多个 Muse 账号批量的凭据数组，始终单个 .json 文件
func (h *Handler) MuseDownload(c *gin.Context) {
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
		c.JSON(http.StatusBadRequest, gin.H{"error": "未选择 Muse 账号"})
		return
	}
	if in.Format == "" {
		in.Format = "string"
	}
	if in.Format != "string" && in.Format != "json" && in.Format != "array" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "不支持的导出格式"})
		return
	}

	var regs []models.MuseRegistration
	q := h.DB.Where("status = ?", "registered")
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
			c.JSON(http.StatusBadRequest, gin.H{"error": "没有已注册未出库的 Muse 账号"})
			return
		}
		c.JSON(http.StatusBadRequest, gin.H{"error": "所选 Muse 账号没有可导出的注册记录"})
		return
	}

	ids := make([]uint, 0, len(regs))
	for _, r := range regs {
		ids = append(ids, r.ID)
	}
	// 导出即出库。
	h.DB.Model(&models.MuseRegistration{}).Where("id IN ?", ids).Update("shipped", true)

	stamp := time.Now().UTC().Format("20060102_150405")
	switch in.Format {
	case "string":
		if len(regs) == 1 {
			c.Header("Content-Disposition", `attachment; filename="muse-`+safeFileName(regs[0].Email)+`.txt"`)
			c.Data(http.StatusOK, "text/plain; charset=utf-8", []byte(museCredentialString(regs[0])))
			return
		}
		h.museZipEntries(c, "muse_accounts_"+stamp+".zip", regs, func(r models.MuseRegistration) (string, []byte) {
			return "muse-" + safeFileName(r.Email) + ".txt", []byte(museCredentialString(r))
		})
	case "json":
		if len(regs) == 1 {
			out, _ := json.MarshalIndent(museExportObject(regs[0]), "", "  ")
			c.Header("Content-Disposition", `attachment; filename="muse-`+safeFileName(regs[0].Email)+`.json"`)
			c.Data(http.StatusOK, "application/json; charset=utf-8", out)
			return
		}
		h.museZipEntries(c, "muse_accounts_"+stamp+".zip", regs, func(r models.MuseRegistration) (string, []byte) {
			out, _ := json.MarshalIndent(museExportObject(r), "", "  ")
			return "muse-" + safeFileName(r.Email) + ".json", out
		})
	case "array":
		arr := make([]map[string]any, 0, len(regs))
		for _, r := range regs {
			arr = append(arr, museExportObject(r))
		}
		out, _ := json.MarshalIndent(arr, "", "  ")
		c.Header("Content-Disposition", `attachment; filename="muse_accounts_array_`+stamp+`.json"`)
		c.Data(http.StatusOK, "application/json; charset=utf-8", out)
	}
}

func (h *Handler) museZipEntries(c *gin.Context, name string, regs []models.MuseRegistration, build func(models.MuseRegistration) (string, []byte)) {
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
	c.Header("Content-Disposition", `attachment; filename="`+name+"`")
	c.Data(http.StatusOK, "application/zip", buf.Bytes())
}

// museCredentialString 拼成一行凭据字符串：email|first|last|birthday|code|country
func museCredentialString(r models.MuseRegistration) string {
	return strings.Join([]string{r.Email, r.First, r.Last, r.Birthday, r.Code, r.Country}, "|")
}

// museExportObject 构造单个 Muse 账号的导出对象（凭据 JSON 对象 / 数组元素）。
func museExportObject(r models.MuseRegistration) map[string]any {
	return map[string]any{
		"email":      r.Email,
		"platform":   "muse",
		"first_name": r.First,
		"last_name":  r.Last,
		"birthday":   r.Birthday,
		"code":       r.Code,
		"country":    r.Country,
		"status":     r.Status,
	}
}
