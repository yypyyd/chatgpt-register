package adobereg

import (
	"context"
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"chatgpt-register/internal/models"
	"chatgpt-register/internal/proxypool"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

// openDiagDB 以只读方式打开线上库，不跑迁移、不改任何状态：db.Init 启动时会把
// "注册中"的记录统一判失败，诊断绝不能走那条路径去碰正在运行的服务。
func openDiagDB(t *testing.T) *gorm.DB {
	t.Helper()
	path := strings.TrimSpace(os.Getenv("ADOBE_DIAG_DB"))
	if path == "" {
		t.Skip("未设置 ADOBE_DIAG_DB，跳过联网诊断")
	}
	dsn := "file:" + strings.ReplaceAll(path, "\\", "/") + "?mode=ro&_pragma=busy_timeout(30000)"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("打开数据库失败: %v", err)
	}
	return db
}

func diagMask(email string) string {
	at := strings.Index(email, "@")
	if at <= 2 {
		return "***"
	}
	return email[:2] + strings.Repeat("*", at-2) + email[at:]
}

func diagIDs(t *testing.T) []uint {
	t.Helper()
	var ids []uint
	for _, part := range strings.Split(os.Getenv("ADOBE_DIAG_IDS"), ",") {
		if n, err := strconv.ParseUint(strings.TrimSpace(part), 10, 64); err == nil {
			ids = append(ids, uint(n))
		}
	}
	if len(ids) == 0 {
		t.Skip("未设置 ADOBE_DIAG_IDS")
	}
	return ids
}

// TestDiagSession 只读核对：已保存的登录会话在下游到底能不能用。做的是和下游一样的
// cookie→token 交换，并给出确切结果（能换到 token / 被 ride 身份核验拦住 / 请求失败），
// 不改数据库里的任何字段。
//
//	$env:ADOBE_DIAG_DB="E:\CODE\MY\chatgpt-register\adskull.db"
//	$env:ADOBE_DIAG_IDS="24"
//	go test ./internal/adobereg/ -run TestDiagSession -v -timeout 300s
func TestDiagSession(t *testing.T) {
	db := openDiagDB(t)
	ids := diagIDs(t)
	var regs []models.AdobeRegistration
	if err := db.Select("id", "email", "status", "alive", "auth_data").Where("id IN ?", ids).Order("id asc").Find(&regs).Error; err != nil {
		t.Fatalf("读取记录失败: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	lease, err := proxypool.New(db).Acquire(ctx, "adobe", time.Minute)
	if err != nil {
		t.Fatalf("分配 Adobe 代理失败: %v", err)
	}
	ctx, cancelLease := lease.Context(ctx)
	defer cancelLease()

	for _, reg := range regs {
		var auth map[string]any
		if json.Unmarshal([]byte(reg.AuthData), &auth) != nil {
			t.Logf("id=%-3d %-28s 没有可解析的会话数据（状态=%s）", reg.ID, diagMask(reg.Email), reg.Status)
			continue
		}
		cookie := cookieHeaderFromAuth(auth)
		hasSID := strings.Contains(cookie, "ims_sid=")
		verdict := ""
		switch jump, jerr := adobeRideJump(ctx, cookie, lease.Proxy); {
		case jerr != nil:
			verdict = "请求失败/被拒: " + jerr.Error()
		case jump != "":
			verdict = "被 ride 身份核验拦住（需过邮箱核验）"
		default:
			verdict = "能换到 token ←← 会话可用"
		}
		t.Logf("id=%-3d %-28s 库内存活=%-8q Cookie数=%d ims_sid=%t → %s",
			reg.ID, diagMask(reg.Email), reg.Alive, len(cookiesFromAuthMap(auth)), hasSID, verdict)
	}
}

// TestDiagAccountExists 只读核对：库里判成"注册失败"的邮箱，Adobe 那边是不是其实
// 已经建号了。用的是注册页输入邮箱时自己会调的查号接口，不创建、不修改任何东西。
//
//	$env:ADOBE_DIAG_DB="E:\CODE\MY\chatgpt-register\adskull.db"
//	$env:ADOBE_DIAG_IDS="11,19,23"
//	go test ./internal/adobereg/ -run TestDiagAccountExists -v -timeout 300s
func TestDiagAccountExists(t *testing.T) {
	db := openDiagDB(t)
	ids := diagIDs(t)
	var regs []models.AdobeRegistration
	if err := db.Select("id", "email", "status", "note").Where("id IN ?", ids).Order("id asc").Find(&regs).Error; err != nil {
		t.Fatalf("读取记录失败: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	lease, err := proxypool.New(db).Acquire(ctx, "adobe", time.Minute)
	if err != nil {
		t.Fatalf("分配 Adobe 代理失败: %v", err)
	}
	ctx, cancelLease := lease.Context(ctx)
	defer cancelLease()

	in := Input{Proxy: lease.Proxy, Log: func(f string, a ...any) { t.Logf(f, a...) }}
	c, err := newAdobeProtocolClient(in)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.bootstrap(ctx); err != nil {
		t.Fatalf("建立会话失败: %v", err)
	}
	if r, err := c.postJSON(ctx, "/signin/v1/passkey", map[string]any{}, nil); err != nil || r.Status != 200 || c.ivt == "" {
		t.Fatalf("获取身份 token 失败: %v", err)
	}

	exists := 0
	for _, reg := range regs {
		c.in.Email = reg.Email
		ok, err := c.checkAccount(ctx)
		state := "不存在"
		switch {
		case err != nil:
			state = "查询失败: " + err.Error()
		case ok:
			state = "已存在 ←← Adobe 已有该账号"
			exists++
		}
		t.Logf("id=%-3d 库内状态=%-16s %-28s Adobe: %s", reg.ID, reg.Status, diagMask(reg.Email), state)
		time.Sleep(700 * time.Millisecond)
	}
	t.Logf("共 %d 条，其中 Adobe 已有账号 %d 条", len(regs), exists)
}
