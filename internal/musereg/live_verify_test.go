package musereg

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"
)

// TestLiveDryRun 用真实站点验证整条链路：守门 → 出口 IP → 填邮箱 → Continue 可用，
// 然后停在提交前（DryRun），不提交邮箱、不发验证码、不创建账号。
// 默认走 Shifter（与线上默认模式一致）；需要 MUSE_DIAG=1，会弹出一个浏览器窗口。
//
//	MUSE_DIAG=1 go test ./internal/musereg -run TestLiveDryRun -v -timeout 300s
func TestLiveDryRun(t *testing.T) {
	if os.Getenv("MUSE_DIAG") == "" {
		t.Skip("设置 MUSE_DIAG=1 才运行（会真实打开 muse 页面，但不提交）")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 240*time.Second)
	defer cancel()

	var logs []string
	country := os.Getenv("MUSE_COUNTRY")
	if country == "" {
		country = "hk"
	}
	res, err := Register(ctx, Input{
		Email:    "probe-dryrun@example.com",
		Country:  country,
		Headless: false,
		DryRun:   true,
		Log: func(f string, a ...any) {
			line := fmt.Sprintf(f, a...)
			logs = append(logs, line)
			fmt.Println("[log]", line)
		},
	})
	if err != nil {
		for _, l := range logs {
			t.Log(l)
		}
		t.Fatalf("演练失败: %v", err)
	}
	if res.Landing != "dry-run" {
		t.Fatalf("期望停在 dry-run，实际 landing=%q", res.Landing)
	}
	t.Logf("演练通过：mode=%s exit_ip=%s / %s / %s", res.Mode, res.ExitIP, res.ExitCity, res.ExitOrg)
}
