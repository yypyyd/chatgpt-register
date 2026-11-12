package adobeproducer

import (
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"chatgpt-register/internal/mailfetch"
	"chatgpt-register/internal/models"
	"chatgpt-register/internal/proxypool"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

// TestLiveRegister 用线上库的真实配置（代理、打码、邮箱）完整跑一次 Adobe 注册，并把
// 详细跟踪（接口返回、页面状态变化）打到标准输出，用来核对 Adobe 页面的真实行为。
//
// 走的就是生产代码路径 Producer.Start：注册成功的账号照常入库，不会白白浪费邮箱。
//
// 注意：这里故意不经过 db.Init。它启动时会把所有“注册中”的记录统一判成失败，
// 服务正在运行时调用会把在跑的任务全部打断。
//
//	$env:ADOBE_LIVE_DB="E:\CODE\MY\chatgpt-register\adskull.db"
//	$env:ADOBE_LIVE_ID="22"              # adobe_registrations.id，或改用 ADOBE_LIVE_EMAIL
//	$env:ADOBE_LIVE_SKIP_PRIMARY="1"     # 可选：直接从备用打码开始
//	go test ./internal/adobeproducer/ -run TestLiveRegister -v -count=1 -timeout 30m
func TestLiveRegister(t *testing.T) {
	path := strings.TrimSpace(os.Getenv("ADOBE_LIVE_DB"))
	if path == "" {
		t.Skip("未设置 ADOBE_LIVE_DB，跳过联网注册")
	}
	// 与 db.Init 相同的 pragma：WAL 下可与正在运行的服务并存，写冲突时排队而不是报错。
	q := url.Values{}
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "busy_timeout(30000)")
	q.Add("_pragma", "synchronous(NORMAL)")
	db, err := gorm.Open(sqlite.Open("file:"+strings.ReplaceAll(path, "\\", "/")+"?"+q.Encode()), &gorm.Config{})
	if err != nil {
		t.Fatalf("打开数据库失败: %v", err)
	}
	if sqlDB, derr := db.DB(); derr == nil {
		sqlDB.SetMaxOpenConns(1)
	}

	email := strings.TrimSpace(os.Getenv("ADOBE_LIVE_EMAIL"))
	if raw := strings.TrimSpace(os.Getenv("ADOBE_LIVE_ID")); raw != "" {
		id, perr := strconv.ParseUint(raw, 10, 64)
		if perr != nil {
			t.Fatalf("ADOBE_LIVE_ID 无效: %v", perr)
		}
		var row models.AdobeRegistration
		if err := db.Select("id", "email", "status").First(&row, id).Error; err != nil {
			t.Fatalf("读取记录 #%d 失败: %v", id, err)
		}
		email = row.Email
	}
	if email == "" {
		t.Skip("未设置 ADOBE_LIVE_ID / ADOBE_LIVE_EMAIL")
	}

	stamp := func() string { return time.Now().Format("15:04:05.000") }
	p := New(db, mailfetch.New(), proxypool.New(db))
	p.Trace = func(id uint, f string, a ...any) {
		fmt.Printf("%s      #%d %s\n", stamp(), id, fmt.Sprintf(f, a...))
	}
	// 模拟“服务已经跑了一阵、主打码的 token 已连续被拒”的状态：新进程里计数从零开始，
	// 不设这个的话每次诊断都要先白等一轮主打码。
	if os.Getenv("ADOBE_LIVE_SKIP_PRIMARY") != "" {
		for i := 0; i < demotePrimaryAfter; i++ {
			p.arkoseStats.primaryRejected()
		}
	}

	// 先记下已有日志的行数，之后只输出本次新增的行。
	var seen int
	var cur models.AdobeRegistration
	if err := db.Select("log").Where("email = ?", email).First(&cur).Error; err == nil && strings.TrimSpace(cur.Log) != "" {
		seen = len(strings.Split(strings.TrimRight(cur.Log, "\n"), "\n"))
	}

	reg, err := p.Start(email, "")
	if err != nil {
		t.Fatalf("启动注册失败: %v", err)
	}
	fmt.Printf("%s 已启动 #%d %s\n", stamp(), reg.ID, liveMask(email))

	deadline := time.Now().Add(28 * time.Minute)
	for {
		time.Sleep(time.Second)
		if err := db.Select("id", "status", "note", "log", "alive").First(&cur, reg.ID).Error; err == nil {
			lines := strings.Split(strings.TrimRight(cur.Log, "\n"), "\n")
			for ; seen < len(lines); seen++ {
				fmt.Printf("%s LOG  %s\n", stamp(), lines[seen])
			}
		}
		done := p.runningNum() == 0 && cur.Status != "registering" && cur.Status != "waiting_code"
		if done || time.Now().After(deadline) {
			break
		}
	}
	fmt.Printf("%s 结束 #%d 状态=%s 存活=%q 备注=%s\n", stamp(), cur.ID, cur.Status, cur.Alive, cur.Note)
	if cur.Status != "registered" {
		t.Errorf("注册未成功：状态=%s 备注=%s", cur.Status, cur.Note)
	}
}

// TestLiveRescue 对一个“已注册但被身份核验卡住”的号走一遍「救回」（与界面上的救回按钮
// 是同一条代码路径）：还原 Cookie 会话、过邮箱核验、重新采集会话并复检存活。
//
//	$env:ADOBE_LIVE_DB="E:\CODE\MY\chatgpt-register\adskull.db"
//	$env:ADOBE_LIVE_RESCUE_ID="16"
//	go test ./internal/adobeproducer/ -run TestLiveRescue -v -count=1 -timeout 30m
func TestLiveRescue(t *testing.T) {
	path := strings.TrimSpace(os.Getenv("ADOBE_LIVE_DB"))
	raw := strings.TrimSpace(os.Getenv("ADOBE_LIVE_RESCUE_ID"))
	if path == "" || raw == "" {
		t.Skip("未设置 ADOBE_LIVE_DB / ADOBE_LIVE_RESCUE_ID，跳过联网救回")
	}
	id64, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		t.Fatalf("ADOBE_LIVE_RESCUE_ID 无效: %v", err)
	}
	id := uint(id64)
	q := url.Values{}
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "busy_timeout(30000)")
	q.Add("_pragma", "synchronous(NORMAL)")
	db, err := gorm.Open(sqlite.Open("file:"+strings.ReplaceAll(path, "\\", "/")+"?"+q.Encode()), &gorm.Config{})
	if err != nil {
		t.Fatalf("打开数据库失败: %v", err)
	}
	if sqlDB, derr := db.DB(); derr == nil {
		sqlDB.SetMaxOpenConns(1)
	}

	stamp := func() string { return time.Now().Format("15:04:05.000") }
	var cur models.AdobeRegistration
	if err := db.Select("id", "status", "alive", "log").First(&cur, id).Error; err != nil {
		t.Fatalf("读取记录 #%d 失败: %v", id, err)
	}
	seen := 0
	if strings.TrimSpace(cur.Log) != "" {
		seen = len(strings.Split(strings.TrimRight(cur.Log, "\n"), "\n"))
	}
	fmt.Printf("%s 救回前 #%d 状态=%s 存活=%q\n", stamp(), id, cur.Status, cur.Alive)

	p := New(db, mailfetch.New(), proxypool.New(db))
	if err := p.Rescue(id); err != nil {
		t.Fatalf("启动救回失败: %v", err)
	}
	deadline := time.Now().Add(20 * time.Minute)
	started := false
	for {
		time.Sleep(time.Second)
		if err := db.Select("id", "status", "note", "log", "alive").First(&cur, id).Error; err == nil {
			lines := strings.Split(strings.TrimRight(cur.Log, "\n"), "\n")
			for ; seen < len(lines); seen++ {
				fmt.Printf("%s LOG  %s\n", stamp(), lines[seen])
			}
		}
		// 救回是异步启动的：先等它真正跑起来，再等它结束。
		if p.runningNum() > 0 {
			started = true
		}
		if (started && p.runningNum() == 0) || time.Now().After(deadline) {
			break
		}
	}
	fmt.Printf("%s 救回后 #%d 状态=%s 存活=%q\n", stamp(), cur.ID, cur.Status, cur.Alive)
	if cur.Alive != "alive" {
		t.Errorf("救回后仍未恢复：存活=%q", cur.Alive)
	}
}

func liveMask(email string) string {
	at := strings.Index(email, "@")
	if at <= 2 {
		return "***"
	}
	return email[:2] + strings.Repeat("*", at-2) + email[at:]
}
