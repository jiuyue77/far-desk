package agent

// 配对密码：连接方输入、被连接方校验的固定口令。
// 与设备码不同，它既是身份凭证也是唯一秘密，因此只允许字母数字与连字符，
// 统一大写存储，避免大小写差异导致同一密码校验失败。

import (
	"crypto/rand"
	"strings"
)

const (
	// pairKeyAlphabet 去掉易混淆的 I/L/O/U/0/1，便于人工输入。
	pairKeyAlphabet = "23456789ABCDEFGHJKMNPQRSTVWXYZ"
	pairKeyLength   = 8
)

// NewPairKey 生成一个便于人工输入和口头告知的随机配对密码。
func NewPairKey() string {
	buf := make([]byte, pairKeyLength)
	if _, err := rand.Read(buf); err != nil {
		return ""
	}
	out := make([]byte, pairKeyLength)
	for i, b := range buf {
		out[i] = pairKeyAlphabet[int(b)%len(pairKeyAlphabet)]
	}
	return string(out)
}

// NormalizePairKey 规范化并校验配对密码：去空格、统一大写，4–32 位字母数字或连字符。
func NormalizePairKey(key string) (string, bool) {
	key = strings.ToUpper(strings.TrimSpace(key))
	if len(key) < 4 || len(key) > 32 {
		return "", false
	}
	for _, r := range key {
		if r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' {
			continue
		}
		return "", false
	}
	return key, true
}
