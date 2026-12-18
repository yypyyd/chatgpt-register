package mailfetch

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"chatgpt-register/internal/tempmail"
)

// 临时邮箱（Cloudflare cloudflare_temp_email 等）在 mailboxes 表里的存法：
//
//	Provider     = "temp-mail"
//	ClientID     = API 基址（如 https://temp-email-api.101792.xyz）
//	RefreshToken = 该地址的 JWT（永久有效，用它调 /api/mails 读信）
//
// 识别逻辑兼容老调用方（有的只传 Email/ClientID/RefreshToken，不带 Provider）：
// 只要 ClientID 是 http(s) 链接且 RefreshToken 非空就按临时邮箱处理。

// IsTempMail 判断这个账号是否走临时邮箱通道。
func IsTempMail(acc Account) bool {
	p := strings.ToLower(strings.TrimSpace(acc.Provider))
	if p == "temp-mail" || p == "tempmail" || p == "temp_mail" || strings.Contains(p, "临时") {
		return true
	}
	cid := strings.TrimSpace(acc.ClientID)
	return (strings.HasPrefix(cid, "http://") || strings.HasPrefix(cid, "https://")) && strings.TrimSpace(acc.RefreshToken) != ""
}

func tempMailAccount(acc Account) (*tempmail.Client, string, error) {
	api := strings.TrimSpace(acc.ClientID)
	jwt := strings.TrimSpace(acc.RefreshToken)
	if api == "" || jwt == "" {
		return nil, "", ErrMissingCreds
	}
	return tempmail.New(api), jwt, nil
}

func tempMessageToMessage(m tempmail.Message, fallbackTo string) Message {
	to := m.To
	if to == "" {
		to = fallbackTo
	}
	return Message{
		ID: m.ID, From: m.From, FromName: m.FromName, To: to,
		Subject: m.Subject, ReceivedAt: m.ReceivedAt, HTML: m.HTML, Text: m.Text,
	}
}

func (c *Client) verifyTempMail(ctx context.Context, acc Account) error {
	cl, jwt, err := tempMailAccount(acc)
	if err != nil {
		return err
	}
	if err := cl.Verify(ctx, jwt); err != nil {
		if errors.Is(err, tempmail.ErrTempMailAuth) {
			return fmt.Errorf("%w: %v", ErrAuthFailed, err)
		}
		return fmt.Errorf("%w: %v", ErrAuthTemporary, err)
	}
	return nil
}

func (c *Client) listTempMessages(ctx context.Context, acc Account, limit int) ([]Message, error) {
	cl, jwt, err := tempMailAccount(acc)
	if err != nil {
		return nil, err
	}
	msgs, err := cl.List(ctx, jwt, limit)
	if err != nil {
		if errors.Is(err, tempmail.ErrTempMailAuth) {
			return nil, fmt.Errorf("%w: %v", ErrAuthFailed, err)
		}
		return nil, fmt.Errorf("%w: %v", ErrAuthTemporary, err)
	}
	out := make([]Message, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, tempMessageToMessage(m, acc.Email))
	}
	return sortAndLimit(out, limit), nil
}

func (c *Client) getTempMessage(ctx context.Context, acc Account, msgID string) (Message, error) {
	cl, jwt, err := tempMailAccount(acc)
	if err != nil {
		return Message{}, err
	}
	msgs, err := cl.List(ctx, jwt, 50)
	if err != nil {
		if errors.Is(err, tempmail.ErrTempMailAuth) {
			return Message{}, fmt.Errorf("%w: %v", ErrAuthFailed, err)
		}
		return Message{}, fmt.Errorf("%w: %v", ErrAuthTemporary, err)
	}
	for _, m := range msgs {
		if m.ID == msgID {
			return tempMessageToMessage(m, acc.Email), nil
		}
	}
	return Message{}, fmt.Errorf("临时邮箱里找不到邮件 %s（可能已过期/被清理）", msgID)
}
