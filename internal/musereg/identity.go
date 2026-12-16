package musereg

import (
	"fmt"
	"math/rand"
	"strconv"
	"strings"
)

// Months 月份名 → 两位数字（对应注册表单的下拉文案）。
var Months = map[string]string{
	"January": "01", "February": "02", "March": "03", "April": "04",
	"May": "05", "June": "06", "July": "07", "August": "08",
	"September": "09", "October": "10", "November": "11", "December": "12",
}

// identity 是一次注册用的随机身份（对应 Python rand_identity）。
type identity struct {
	First string
	Last  string
	Month string
	Day   string
	Year  string
}

var firstNames = []string{
	"Daniel", "Emily", "Michael", "Sarah", "James", "Olivia",
	"Ethan", "Chloe", "Ryan", "Grace", "Kevin", "Alice", "Noah", "Sophie",
}

var lastNames = []string{
	"Hayes", "Carter", "Miller", "Bennett", "Collins", "Foster",
	"Reed", "Walker", "Brooks", "Turner", "Parker", "Bailey",
}

// monthNames 覆盖 12 个月（原先漏了 December，随机身份永远选不到 12 月）。
var monthNames = []string{
	"January", "February", "March", "April", "May", "June",
	"July", "August", "September", "October", "November", "December",
}

func randIdentity() identity {
	return identity{
		First: firstNames[rand.Intn(len(firstNames))],
		Last:  lastNames[rand.Intn(len(lastNames))],
		Month: monthNames[rand.Intn(len(monthNames))],
		Day:   itoa(rand.Intn(27-3+1) + 3),
		Year:  itoa(rand.Intn(2003-1988+1) + 1988),
	}
}

// Birthday 返回 YYYY-MM-DD。
func (i identity) Birthday() string {
	day, _ := strconv.Atoi(i.Day)
	return fmt.Sprintf("%s-%s-%02d", i.Year, Months[i.Month], day)
}

// GenEmail 生成一个随机注册邮箱前缀：1 个小写字母 + 9 位小写字母数字（对应 Python rand_email）。
func GenEmail(domain string) string {
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	var b strings.Builder
	b.WriteByte(byte('a' + rand.Intn(26)))
	for i := 0; i < 9; i++ {
		b.WriteByte(alphabet[rand.Intn(len(alphabet))])
	}
	domain = strings.TrimSpace(domain)
	domain = strings.TrimPrefix(domain, "@")
	if domain == "" {
		return b.String()
	}
	return b.String() + "@" + domain
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var digits []byte
	for n > 0 {
		digits = append([]byte{byte('0' + n%10)}, digits...)
		n /= 10
	}
	return string(digits)
}
