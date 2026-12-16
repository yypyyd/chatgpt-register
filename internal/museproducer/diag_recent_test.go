package museproducer

import (
	"context"
	"fmt"
	"testing"
	"time"

	"chatgpt-register/internal/mailfetch"
	"chatgpt-register/internal/models"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

// TestDiagRecentMails 看 20:00 之后 mailbox 6 收到的所有邮件。
func TestDiagRecentMails(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(`E:\CODE\MY\chatgpt-register\adskull.db`), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	var mb models.Mailbox
	if err := db.First(&mb, 6).Error; err != nil {
		t.Fatal(err)
	}
	acc := mailfetch.Account{Email: mb.Email, ClientID: mb.ClientID, RefreshToken: mb.RefreshToken}
	c := mailfetch.New()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	msgs, err := c.ListMessages(ctx, acc, 30)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	since := time.Date(2026, 12, 15, 20, 0, 0, 0, time.Local)
	fmt.Printf("total=%d\n", len(msgs))
	for _, m := range msgs {
		flag := ""
		if m.ReceivedAt.After(since) {
			flag = " <== NEW"
		}
		fmt.Printf("%v | %s | %s | to=%s%s\n", m.ReceivedAt.Local().Format("15:04:05"), m.From, m.Subject, m.To, flag)
	}
}
