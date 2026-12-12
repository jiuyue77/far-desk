//go:build windows

package ui

import (
	"syscall"
	"testing"

	"github.com/lxn/win"
)

func TestSessionPasswordStaysStableAcrossReconnect(t *testing.T) {
	s := &sessionView{}
	s.connMu.Lock()
	first := s.sessionPasswordLocked()
	second := s.sessionPasswordLocked()
	s.connMu.Unlock()

	if first == "" {
		t.Fatal("session password was not generated")
	}
	if second != first {
		t.Fatalf("session password changed across reconnect: %q != %q", second, first)
	}
}

func TestClickableInfoLabelOpensDetailsOnLeftClick(t *testing.T) {
	clicks := 0
	h := syscall.Handle(0x1234)
	labelClickMu.Lock()
	labelClicks[h] = &labelClick{fn: func() { clicks++ }}
	labelClickMu.Unlock()
	defer func() {
		labelClickMu.Lock()
		delete(labelClicks, h)
		labelClickMu.Unlock()
	}()

	if got := labelClickWndProc(h, win.WM_LBUTTONUP, 0, 0); got != 0 {
		t.Fatalf("WM_LBUTTONUP 返回值 = %d，期望 0", got)
	}
	if clicks != 1 {
		t.Fatalf("左键未触发信息栏动作，clicks=%d", clicks)
	}
	labelClickWndProc(h, win.WM_MOUSEMOVE, 0, 0)
	if clicks != 1 {
		t.Fatalf("鼠标移动不应触发动作，clicks=%d", clicks)
	}
}
