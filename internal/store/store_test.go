package store

import "testing"

func TestNormalizeDeviceCode(t *testing.T) {
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"123456789", "123456789", true},
		{"123 456 789", "123456789", true},
		{"123-456-789", "123456789", true},
		{" 123456789 ", "123456789", true},
		{"12345678", "", false},
		{"1234567890", "", false},
		{"12345678a", "", false},
		{"", "", false},
	}
	for _, c := range cases {
		got, ok := NormalizeDeviceCode(c.in)
		if got != c.want || ok != c.ok {
			t.Fatalf("NormalizeDeviceCode(%q) = %q,%v；期望 %q,%v", c.in, got, ok, c.want, c.ok)
		}
	}
}

func TestNewDeviceCode(t *testing.T) {
	seen := make(map[string]bool)
	for i := 0; i < 64; i++ {
		code := NewDeviceCode()
		if norm, ok := NormalizeDeviceCode(code); !ok || norm != code {
			t.Fatalf("NewDeviceCode() = %q，不是合法的 9 位设备码", code)
		}
		if seen[code] {
			t.Fatalf("NewDeviceCode() 重复生成 %q", code)
		}
		seen[code] = true
	}
}

func TestGroupDeviceCode(t *testing.T) {
	if got := GroupDeviceCode("123456789"); got != "123 456 789" {
		t.Fatalf("GroupDeviceCode = %q；期望 123 456 789", got)
	}
	if got := GroupDeviceCode("abc"); got != "abc" {
		t.Fatalf("非法设备码应原样返回，实际 %q", got)
	}
}
