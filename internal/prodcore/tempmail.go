package prodcore

import (
	"context"
	"fmt"
	"strings"
	"time"

	"chatgpt-register/internal/models"
	"chatgpt-register/internal/tempmail"

	"gorm.io/gorm"
)

// NewTempMailbox 用「临时邮箱」设置（temp_mail_api / temp_mail_domain）新建一个随机地址并入库：
// Provider=temp-mail、ClientID=实际 API 基址、RefreshToken=地址 JWT、Status=verified。
// temp_mail_api / temp_mail_domain 都支持逗号分隔的多个值（多个 Worker / 多个域名随机轮换）；
// 域名留空则用各 Worker 的全部默认域名。
// 各渠道在 temp_mail_auto=1 时用它为每个任务自动补一个一次性邮箱（一个地址只出一个号）。
// setting 是读设置项的函数（*Core 用 c.Setting，GPT producer 用自己的 getSetting）。
func NewTempMailbox(db *gorm.DB, setting func(string) string, note string) (models.Mailbox, error) {
	if setting == nil {
		return models.Mailbox{}, fmt.Errorf("缺少设置读取函数")
	}
	apis := tempmail.ParseList(setting("temp_mail_api"))
	if len(apis) == 0 {
		return models.Mailbox{}, fmt.Errorf("未配置临时邮箱 API 地址（temp_mail_api）")
	}
	domains := tempmail.ParseList(setting("temp_mail_domain"))
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	addr, err := tempmail.NewAddressAny(ctx, apis, domains)
	if err != nil {
		return models.Mailbox{}, err
	}
	mb := models.Mailbox{
		Email: addr.Email, Provider: "temp-mail", ClientID: addr.API, RefreshToken: addr.JWT,
		Status: "verified", Note: note,
	}
	if err := db.Create(&mb).Error; err != nil {
		return models.Mailbox{}, err
	}
	return mb, nil
}

// NewTempMailbox 是 Core 上的便捷包装（用 Core 的 db 与 Setting）。
func (c *Core) NewTempMailbox(note string) (models.Mailbox, error) {
	return NewTempMailbox(c.db, c.Setting, note)
}

// TempMailAuto 是否开启「临时邮箱自动注册」（系统设置 temp_mail_auto）。
func (c *Core) TempMailAuto() bool {
	switch strings.ToLower(strings.TrimSpace(c.Setting("temp_mail_auto"))) {
	case "1", "true", "on", "yes":
		return true
	}
	return false
}
