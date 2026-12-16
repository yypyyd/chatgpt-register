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

// TestDiagMetaMail 看 20:03:15 那封 "为你的新 Meta 账户验证邮箱" 的正文。
func TestDiagMetaMail(t *testing.T) {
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
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	msgs, err := c.ListMessages(ctx, acc, 30)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	for _, m := range msgs {
		if m.From == "security@account.meta.com" {
			fmt.Printf("FOUND id=%s subject=%q to=%q\n", m.ID, m.Subject, m.To)
			full, gerr := c.GetMessage(ctx, acc, m.ID)
			if gerr != nil {
				t.Fatalf("get: %v", gerr)
			}
			fmt.Printf("TEXT: %.2000s\n", full.Text)
			fmt.Printf("HTML: %.1000s\n", full.HTML)
			return
		}
	}
	fmt.Println("not found")
}
