//go:build windows

package main

import "testing"

func TestParseHotkey(t *testing.T) {
	ok := []struct{ in, name string }{
		{"ctrl+alt+h", "Ctrl+Alt+H"},
		{"Win+Shift+P", "Win+Shift+P"},
		{"h", "H"},
		{"f13", "F13"},
		{"space", "Space"},
		{"ctrl+num5", "Ctrl+Num 5"},
		{"alt+backslash", `Alt+\`},
		{"vke2", "VK E2"},
		{"", ""},
	}
	for _, c := range ok {
		h, err := parseHotkey(c.in)
		if err != nil {
			t.Errorf("parseHotkey(%q): %v", c.in, err)
			continue
		}
		if h.name != c.name {
			t.Errorf("parseHotkey(%q).name = %q, want %q", c.in, h.name, c.name)
		}
	}
	for _, in := range []string{"ctrl+", "ctrl+alt", "foo", "ctrl+a+b", "alt+alt+x"} {
		if _, err := parseHotkey(in); err == nil {
			t.Errorf("parseHotkey(%q): want an error", in)
		}
	}
}

// Every key the shortcut box can record must read back as the same key.
func TestHotkeyKeyNameRoundTrip(t *testing.T) {
	for vk := uint32(1); vk < 0xFF; vk++ {
		name, _ := hotkeyKeyName(vk)
		h, err := parseHotkey("ctrl+" + name)
		if err != nil || h.vk != vk {
			t.Errorf("vk %#x: name %q parses to %#x, %v", vk, name, h.vk, err)
		}
	}
}
