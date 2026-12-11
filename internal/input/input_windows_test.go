//go:build windows

package input

import (
	"testing"
	"unsafe"
)

func TestReleaseInputsBalancesHeldKeysAndButtons(t *testing.T) {
	batch := releaseInputs(
		map[uint16]bool{0x41: false, 0x11: true},
		map[int]bool{ButtonLeft: true, ButtonRight: true},
	)
	if len(batch) != 4 {
		t.Fatalf("release batch length = %d, want 4", len(batch))
	}

	keys := map[uint16]uint32{}
	buttons := map[uint32]bool{}
	for i := range batch {
		item := &batch[i]
		switch item.typ {
		case inputKeyboard:
			key := (*keybdInput)(unsafe.Pointer(&item.union[0]))
			keys[key.wVk] = key.dwFlags
		case inputMouse:
			mouse := (*mouseInput)(unsafe.Pointer(&item.union[0]))
			buttons[mouse.dwFlags] = true
		}
	}
	if keys[0x41] != keyUp || keys[0x11] != keyUp|keyExtended {
		t.Fatalf("unexpected key releases: %#v", keys)
	}
	if !buttons[mouseLeftUp] || !buttons[mouseRightUp] {
		t.Fatalf("unexpected mouse releases: %#v", buttons)
	}
}
