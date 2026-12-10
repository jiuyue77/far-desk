//go:build windows

package agent

import (
	"regexp"
	"testing"
)

func TestNormalizeDeviceCode(t *testing.T) {
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"ab-12", "AB-12", true},
		{"  X1Y2  ", "X1Y2", true},
		{"ABC", "", false},
		{"中文码", "", false},
		{"A B C D", "", false},
		{"1234567890123456789012345", "", false},
	}
	for _, c := range cases {
		got, ok := normalizeDeviceCode(c.in)
		if ok != c.ok || got != c.want {
			t.Fatalf("normalizeDeviceCode(%q) = %q,%v；期望 %q,%v", c.in, got, ok, c.want, c.ok)
		}
	}
}

func TestGenerateDeviceCode(t *testing.T) {
	code := generateDeviceCode()
	if code == "" {
		t.Fatal("主机名可用时应生成设备码")
	}
	if !regexp.MustCompile(`^[0-9A-HJKMNP-TV-Z]{4}-[0-9A-HJKMNP-TV-Z]{4}$`).MatchString(code) {
		t.Fatalf("设备码格式不符: %q", code)
	}
	if again := generateDeviceCode(); again != code {
		t.Fatalf("同一台机器生成的设备码应稳定: %q != %q", code, again)
	}
}
