//go:build windows

package ui

import (
	"testing"

	"github.com/lxn/walk"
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
	invokeOnLeftClick(walk.LeftButton, func() { clicks++ })
	if clicks != 1 {
		t.Fatal("left click did not invoke the info-label action")
	}
	invokeOnLeftClick(walk.RightButton, func() { clicks++ })
	if clicks != 1 {
		t.Fatalf("info-label action invoked %d times, want only once for the left click", clicks)
	}
}
