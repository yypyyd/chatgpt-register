package models

import "time"

// DevinRegistration 是 app.devin.ai 的邮箱验证码注册记录，独立建表。
// Devin 没有密码注册，Password 字段保留但为空；AuthData 保存 auth1 token 与站点 Cookie。
type DevinRegistration struct {
	ID        uint   `gorm:"primaryKey" json:"id"`
	Email     string `gorm:"size:255;not null;uniqueIndex" json:"email"`
	MailboxID uint   `gorm:"index" json:"mailbox_id"`
	Password  string `gorm:"size:255" json:"-"`
	Status    string `gorm:"size:32;default:pending" json:"status"`
	Shipped   bool   `gorm:"default:false" json:"shipped"`
	AuthData  string `gorm:"type:text" json:"-"`
	Log       string `gorm:"type:text" json:"log,omitempty"`
	Shot      []byte `gorm:"type:blob" json:"-"`
	Note      string `gorm:"type:text" json:"note"`

	// 手动测活结果：alive / dead / unknown（空=未测），unknown 不判死。
	Alive          string     `gorm:"size:16;default:''" json:"alive"`
	AliveCheckedAt *time.Time `json:"alive_checked_at,omitempty"`

	// HasSession 仅用于列表展示：是否已拿到 CLI 会话 token（CPA 能否直接用）。
	// 不落库，避免影响表结构。
	HasSession bool `gorm:"-" json:"has_session"`

	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}
