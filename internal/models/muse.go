package models

import "time"

// MuseRegistration 是独立于其它账号池的 Muse (muse.ai) 注册记录。
// Muse 账号没有密码：注册凭据 = 邮箱 + 姓名 + 生日 + 验证码，全部落列方便导出。
// Status 取值：pending / registering / waiting_code / registered / waitlist /
// register_failed（landing 判定为 login/unknown 时按失败处理，note 里写明原因）。
type MuseRegistration struct {
	ID        uint   `gorm:"primaryKey" json:"id"`
	Email     string `gorm:"size:255;not null;uniqueIndex" json:"email"`
	MailboxID uint   `gorm:"index" json:"mailbox_id"`
	Status    string `gorm:"size:32;default:pending" json:"status"`
	Shipped   bool   `gorm:"default:false" json:"shipped"`

	// 注册落地资料（Python 版 accounts_hk.json 的字段）。
	First    string `gorm:"size:64" json:"first"`
	Last     string `gorm:"size:64" json:"last"`
	Birthday string `gorm:"size:16" json:"birthday"`
	Code     string `gorm:"size:16" json:"code"`
	Country  string `gorm:"size:16" json:"country"`
	// PageText 是落地页文字片段，用于人工复核 waitlist/unknown。
	PageText string `gorm:"size:255" json:"page_text"`

	AuthData string `gorm:"type:text" json:"-"`
	// Session 是浏览器会话快照 JSON（cookies / cookie_header / user_agent / 时区/屏幕等），
	// 供号池恢复登录态；Shifter 模式下 cookie 属 Shifter 域（mode 字段标明），复用价值有限。
	Session string `gorm:"type:text" json:"-"`
	Log     string `gorm:"type:text" json:"log,omitempty"`
	Shot    []byte `gorm:"type:blob" json:"-"`
	Note    string `gorm:"type:text" json:"note"`

	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// MuseExitIP 记录已经用过的出口 IP（一个出口只建一个号）。
// 走 Shifter 时记的是 Shifter 的出口；直连模式记的是渠道代理的出口——
// 两种情况下它都是 Meta 看到的 IP，所以都要查重。
type MuseExitIP struct {
	ID        uint      `gorm:"primaryKey" json:"id"`
	IP        string    `gorm:"size:64;not null;uniqueIndex" json:"ip"`
	Country   string    `gorm:"size:16" json:"country"`
	City      string    `gorm:"size:64" json:"city"`
	Org       string    `gorm:"size:128" json:"org"`
	Mode      string    `gorm:"size:16" json:"mode"`
	CreatedAt time.Time `json:"created_at"`
}
