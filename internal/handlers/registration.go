package handlers

import (
	"net/http"
	"strconv"

	"chatgpt-register/internal/adobeproducer"
	"chatgpt-register/internal/auth"
	"chatgpt-register/internal/browserboot"
	"chatgpt-register/internal/chatgptauth"
	"chatgpt-register/internal/devinproducer"
	"chatgpt-register/internal/gmailproducer"
	"chatgpt-register/internal/grokproducer"
	"chatgpt-register/internal/leonardoproducer"
	"chatgpt-register/internal/lovartproducer"
	"chatgpt-register/internal/mailfetch"
	"chatgpt-register/internal/mailverify"
	"chatgpt-register/internal/models"
	"chatgpt-register/internal/museproducer"
	"chatgpt-register/internal/producer"
	"chatgpt-register/internal/proxypool"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

type Handler struct {
	DB               *gorm.DB
	Mail             *mailfetch.Client
	Auth             *auth.Service
	Producer         *producer.Producer
	GrokProducer     *grokproducer.Producer
	AdobeProducer    *adobeproducer.Producer
	LeonardoProducer *leonardoproducer.Producer
	MuseProducer     *museproducer.Producer
	LovartProducer   *lovartproducer.Producer
	DevinProducer    *devinproducer.Producer
	GmailProducer    *gmailproducer.Producer
	Browser          *browserboot.Manager
	MailboxVerifier  *mailverify.Service
	GPTCredentials   *chatgptauth.Service
	Proxies          *proxypool.Manager
	// Live 保存支持测活的平台的批量检测进度（仅内存）。
	Live map[string]*liveRunner
}

func New(db *gorm.DB, authSvc *auth.Service, browser *browserboot.Manager) (*Handler, error) {
	mail := mailfetch.New()
	verifier := mailverify.New(db, mail, mailverify.DefaultConcurrency)
	if err := verifier.Start(); err != nil {
		return nil, err
	}
	proxies := proxypool.New(db)
	h := &Handler{DB: db, Mail: mail, Auth: authSvc, Producer: producer.New(db, mail, proxies), GrokProducer: grokproducer.New(db, mail, proxies), AdobeProducer: adobeproducer.New(db, mail, proxies), LeonardoProducer: leonardoproducer.New(db, mail, proxies), MuseProducer: museproducer.New(db, mail, proxies), LovartProducer: lovartproducer.New(db, mail, proxies), DevinProducer: devinproducer.New(db, mail, proxies), GmailProducer: gmailproducer.New(db, proxies), Browser: browser, MailboxVerifier: verifier, Live: newLiveRunners(), GPTCredentials: chatgptauth.New(db), Proxies: proxies}
	h.startGPTCredentialMigration()
	return h, nil
}

type registrationInput struct {
	Email    string `json:"email" binding:"required"`
	Password string `json:"password"`
	Username string `json:"username"`
	Status   string `json:"status"`
	Note     string `json:"note"`
}

func validStatus(s string) bool {
	return s == "" || s == "pending" || s == "registering" ||
		s == "registered" || s == "register_failed" || s == "already_registered"
}

func (h *Handler) List(c *gin.Context) {
	var regs []models.Registration
	q := h.DB.Order("updated_at desc, id desc")

	if s := c.Query("status"); s != "" {
		q = q.Where("status = ?", s)
	}
	if kw := c.Query("q"); kw != "" {
		like := "%" + kw + "%"
		q = q.Where("email LIKE ? OR username LIKE ? OR note LIKE ?", like, like, like)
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
	q.Model(&models.Registration{}).Count(&total)
	if err := q.Offset((page - 1) * size).Limit(size).Find(&regs).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	// 列表不返回 auth_data / log（含私钥、体积大），仅在下载/日志接口按需返回
	for i := range regs {
		regs[i].AuthData = ""
		regs[i].Log = ""
		regs[i].Password = ""
	}
	c.JSON(http.StatusOK, gin.H{"data": regs, "total": total, "page": page, "size": size})
}

func (h *Handler) Get(c *gin.Context) {
	var reg models.Registration
	if err := h.DB.First(&reg, c.Param("id")).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}
	// 不在通用接口返回私钥/完整 auth，仅下载接口按需返回
	reg.AuthData = ""
	reg.Password = ""
	reg.Log = ""
	c.JSON(http.StatusOK, reg)
}

func (h *Handler) Create(c *gin.Context) {
	var in registrationInput
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if !validStatus(in.Status) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid status"})
		return
	}
	reg := models.Registration{
		Email:    in.Email,
		Password: in.Password,
		Username: in.Username,
		Status:   in.Status,
		Note:     in.Note,
	}
	if reg.Status == "" {
		reg.Status = "pending"
	}
	if err := h.DB.Create(&reg).Error; err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		return
	}
	reg.Password = ""
	c.JSON(http.StatusCreated, reg)
}

func (h *Handler) Update(c *gin.Context) {
	var reg models.Registration
	if err := h.DB.First(&reg, c.Param("id")).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}
	var in registrationInput
	if err := c.ShouldBindJSON(&in); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if !validStatus(in.Status) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid status"})
		return
	}
	reg.Email = in.Email
	reg.Password = in.Password
	reg.Username = in.Username
	if in.Status != "" {
		reg.Status = in.Status
	}
	reg.Note = in.Note
	if err := h.DB.Save(&reg).Error; err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		return
	}
	reg.Password = ""
	reg.AuthData = ""
	reg.Log = ""
	c.JSON(http.StatusOK, reg)
}

func (h *Handler) Delete(c *gin.Context) {
	if err := h.DB.Delete(&models.Registration{}, c.Param("id")).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func (h *Handler) DeleteAll(c *gin.Context) {
	if snap := h.Producer.Snapshot(); snap.Running || snap.RunningNum > 0 {
		c.JSON(http.StatusConflict, gin.H{"error": "生产任务运行中，不能删除全部账户"})
		return
	}
	r := h.DB.Where("1 = 1").Delete(&models.Registration{})
	if r.Error != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": r.Error.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"deleted": r.RowsAffected})
}
