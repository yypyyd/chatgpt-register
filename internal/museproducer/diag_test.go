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

// TestDiagListMessages 直接调用 mailfetch.ListMessages 看是否阻塞。
func TestDiagListMessages(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(`E:\CODE\MY\chatgpt-register\adskull.db`), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	var mb models.Mailbox
	if err := db.First(&mb, 6).Error; err != nil {
		t.Fatal(err)
	}
	fmt.Printf("mailbox=%s clientid=%s rtlen=%d\n", mb.Email, mb.ClientID, len(mb.RefreshToken))
	acc := mailfetch.Account{Email: mb.Email, ClientID: mb.ClientID, RefreshToken: mb.RefreshToken}
	c := mailfetch.New()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	start := time.Now()
	msgs, err := c.ListMessages(ctx, acc, 15)
	fmt.Printf("elapsed=%v err=%v n=%d\n", time.Since(start), err, len(msgs))
	for i, m := range msgs {
		if i < 5 {
			fmt.Printf("msg %d: id=%s from=%s subject=%q to=%q time=%v\n", i, m.ID, m.From, m.Subject, m.To, m.ReceivedAt)
		}
	}
}

func TestDiagRow3(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(`E:\CODE\MY\chatgpt-register\adskull.db`), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	var row struct {
		ID     uint
		Status string
		Note   string
		Log    string
	}
	if err := db.Table("muse_registrations").Select("id,status,note,log").Where("id = 3").Scan(&row).Error; err != nil {
		t.Fatal(err)
	}
	fmt.Printf("id=%d status=%s note=%q loglen=%d\n", row.ID, row.Status, row.Note, len(row.Log))
	fmt.Println("LOG TAIL:", row.Log[len(row.Log)-400:])
}

// TestDiagPollLoop 复现 fetchCode 的裸 ctx 轮询，看某次调用是否会卡死。
func TestDiagPollLoop(t *testing.T) {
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
	ctx := context.Background()
	deadline := time.Now().Add(150 * time.Second)
	for i := 0; time.Now().Before(deadline); i++ {
		start := time.Now()
		msgs, err := c.ListMessages(ctx, acc, 15)
		fmt.Printf("[%02d] elapsed=%v err=%v n=%d to0=%q\n", i, time.Since(start), err, len(msgs), first(msgs))
		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
		}
	}
	fmt.Println("LOOP DONE WITHOUT HANG")
}

func first(msgs []mailfetch.Message) string {
	if len(msgs) == 0 {
		return ""
	}
	return msgs[0].To
}

// TestDiagReg3 checks mailbox_id and status of id=3.
func TestDiagReg3(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(`E:\CODE\MY\chatgpt-register\adskull.db`), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	var reg models.MuseRegistration
	if err := db.First(&reg, 3).Error; err != nil {
		t.Fatal(err)
	}
	fmt.Printf("id=3 email=%s mailbox_id=%d status=%s\n", reg.Email, reg.MailboxID, reg.Status)
}
