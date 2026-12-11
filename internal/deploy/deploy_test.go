//go:build windows

package deploy

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestNewAgentKeyNameIsUniquePerPush(t *testing.T) {
	first, err := newAgentKeyName()
	if err != nil {
		t.Fatal(err)
	}
	second, err := newAgentKeyName()
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatalf("generated colliding key filenames %q", first)
	}
	for _, name := range []string{first, second} {
		if filepath.Base(name) != name || !strings.HasPrefix(name, "agent-") || filepath.Ext(name) != ".key" {
			t.Errorf("unexpected key filename %q", name)
		}
	}
}
