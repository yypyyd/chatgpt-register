package tempmail

import (
	"encoding/base64"
	"strings"
	"testing"
)

func TestExtractCode(t *testing.T) {
	cases := map[string]string{
		"Your ChatGPT code is 654321":                        "654321",
		"验证码：123456，10 分钟内有效":                                "123456",
		"Hello from test. Your verification code is 654321.": "654321",
		"Your code: 908172. Do not share.":                   "908172",
		"order 12345678 shipped":                             "",
		"no digits here":                                     "",
		"Your one-time code\n\n  771234  \n":                 "771234",
	}
	for in, want := range cases {
		if got := ExtractCode(in); got != want {
			t.Errorf("ExtractCode(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseRawPlain(t *testing.T) {
	raw := "From: ChatGPT <noreply@email.openai.com>\r\n" +
		"To: tmpabc@101792.xyz\r\n" +
		"Subject: Your ChatGPT code is 654321\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n" +
		"\r\n" +
		"Your ChatGPT code is 654321. It expires in 10 minutes.\r\n"
	sub, from, fromName, text, html := ParseRaw(raw)
	if sub != "Your ChatGPT code is 654321" {
		t.Errorf("subject = %q", sub)
	}
	if from != "noreply@email.openai.com" || fromName != "ChatGPT" {
		t.Errorf("from = %q / %q", from, fromName)
	}
	if !strings.Contains(text, "654321") || html != "" {
		t.Errorf("text = %q html = %q", text, html)
	}
	m := Message{Subject: sub, Text: text, HTML: html}
	if m.Code() != "654321" {
		t.Errorf("code = %q", m.Code())
	}
}

func TestParseRawBase64(t *testing.T) {
	body := "Your verification code is 112233"
	raw := "From: noreply@example.com\r\n" +
		"Subject: =?utf-8?B?" + base64.StdEncoding.EncodeToString([]byte("你的验证码 112233")) + "?=\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n" +
		"Content-Transfer-Encoding: base64\r\n" +
		"\r\n" +
		base64.StdEncoding.EncodeToString([]byte(body)) + "\r\n"
	sub, _, _, text, _ := ParseRaw(raw)
	if sub != "你的验证码 112233" {
		t.Errorf("subject = %q", sub)
	}
	if got := ExtractCode(text); got != "112233" {
		t.Errorf("text code = %q text=%q", got, text)
	}
}

func TestParseRawQuotedPrintable(t *testing.T) {
	raw := "From: noreply@example.com\r\n" +
		"Subject: Verify\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n" +
		"Content-Transfer-Encoding: quoted-printable\r\n" +
		"\r\n" +
		"Your code is 445566=\r\n and it expires soon.\r\n"
	_, _, _, text, _ := ParseRaw(raw)
	if !strings.Contains(text, "445566") || !strings.Contains(text, "expires soon") {
		t.Errorf("text = %q", text)
	}
}

func TestParseRawMultipart(t *testing.T) {
	raw := "From: \"Muse\" <noreply@muse.ai>\r\n" +
		"Subject: =?utf-8?Q?Confirm_your_email?=\r\n" +
		"Content-Type: multipart/alternative; boundary=\"b1_xyz\"\r\n" +
		"\r\n" +
		"--b1_xyz\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n" +
		"\r\n" +
		"Use code 778899 to finish signup.\r\n" +
		"--b1_xyz\r\n" +
		"Content-Type: text/html; charset=utf-8\r\n" +
		"\r\n" +
		"<html><body><p>Use code <b>778899</b></p></body></html>\r\n" +
		"--b1_xyz--\r\n"
	sub, from, fromName, text, html := ParseRaw(raw)
	if sub != "Confirm your email" {
		t.Errorf("subject = %q", sub)
	}
	if from != "noreply@muse.ai" || fromName != "Muse" {
		t.Errorf("from = %q / %q", from, fromName)
	}
	if !strings.Contains(text, "778899") {
		t.Errorf("text = %q", text)
	}
	if !strings.Contains(html, "<b>778899</b>") {
		t.Errorf("html = %q", html)
	}
	if got := ExtractCode(text); got != "778899" {
		t.Errorf("code = %q", got)
	}
}

func TestRandomName(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 200; i++ {
		n := RandomName(11)
		if len(n) != 11 || n[0] < 'a' || n[0] > 'z' {
			t.Fatalf("bad name %q", n)
		}
		if seen[n] {
			t.Fatalf("duplicate name %q", n)
		}
		seen[n] = true
		for _, c := range n {
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9') {
				t.Fatalf("bad char %q in %q", c, n)
			}
		}
	}
}
