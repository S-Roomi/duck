//go:build windows

package main

import (
	"syscall"
	"testing"
)

func TestWordStart(t *testing.T) {
	cases := []struct {
		text  string
		caret int
		want  string // what is left before the caret
	}{
		{"game.exe", 8, "game."},
		{"game.", 5, "game"},
		{"game", 4, ""},
		{"my game  ", 9, "my "},
		{"500", 3, ""},
		{"abc def", 3, ""}, // caret in the middle
		{"", 0, ""},
		{"   ", 3, ""},
		{"a_b-c", 5, "a_b-"},
	}
	for _, c := range cases {
		u := syscall.StringToUTF16(c.text)
		u = u[:len(u)-1]
		got := syscall.UTF16ToString(u[:wordStart(u, c.caret)])
		if got != c.want {
			t.Errorf("wordStart(%q, %d) leaves %q, want %q", c.text, c.caret, got, c.want)
		}
	}
}
