//go:build windows

package main

import (
	"syscall"
	"unicode"
	"unsafe"
)

// Text boxes in the settings window delete the word before the caret on
// Ctrl+Backspace, as most of Windows does. A plain EDIT control types a box
// character instead (Ctrl+Backspace arrives as WM_CHAR 0x7F), so the boxes
// are subclassed (SetWindowLongPtrW, one package-level callback) to handle
// that character; everything else goes to the EDIT control as usual. The
// shortcut boxes are read-only and have their own subclass (shortcutbox.go).

const (
	chCtrlBack   = 0x7F // the character Ctrl+Backspace types
	emGetSel     = 0x00B0
	emReplaceSel = 0x00C2
)

// textBoxProc is the EDIT class's own window procedure. Set when the first
// text box is made.
var textBoxProc uintptr

// wordDeleteBox makes text box c delete a word on Ctrl+Backspace.
func wordDeleteBox(c uintptr) {
	old, _, _ := pSetWindowLongPtrW.Call(c, uintptr(gwlpWndProc), textBoxWndProc)
	textBoxProc = old
}

// textBoxWndProc must be created exactly once (syscall.NewCallback slots are never freed).
var textBoxWndProc = syscall.NewCallback(func(hwnd, msg, wParam, lParam uintptr) uintptr {
	if msg == wmChar && wParam == chCtrlBack {
		deleteWordBack(hwnd)
		return 0 // no box character (and no "unacceptable character" tip in number boxes)
	}
	r, _, _ := pCallWindowProcW.Call(textBoxProc, hwnd, msg, wParam, lParam)
	return r
})

// deleteWordBack deletes the selection if there is one, else the word before
// the caret along with the spaces after it. A word is a run of letters and
// digits, or a run of other characters, so "game.exe" loses "exe", then ".".
func deleteWordBack(c uintptr) {
	var start, end uint32
	pSendMessageW.Call(c, emGetSel, uintptr(unsafe.Pointer(&start)), uintptr(unsafe.Pointer(&end)))
	if start == end {
		text := syscall.StringToUTF16(getText(c))
		start = uint32(wordStart(text[:len(text)-1], int(end))) // without the closing 0
		if start == end {
			return // nothing before the caret
		}
		pSendMessageW.Call(c, emSetSel, uintptr(start), uintptr(end))
	}
	pSendMessageW.Call(c, emReplaceSel, 1, uintptr(unsafe.Pointer(utf16(""))))
}

// wordStart returns where the word before caret starts in text (UTF-16):
// spaces before the caret are skipped first, then one run of word units or
// one run of other characters.
func wordStart(text []uint16, caret int) int {
	i := max(0, min(caret, len(text)))
	for i > 0 && unicode.IsSpace(rune(text[i-1])) {
		i--
	}
	if i > 0 {
		word := isWordUnit(text[i-1])
		for i > 0 && !unicode.IsSpace(rune(text[i-1])) && isWordUnit(text[i-1]) == word {
			i--
		}
	}
	return i
}

// isWordUnit says whether a UTF-16 unit belongs to a word: letters, digits,
// underscores, and the halves of characters outside the basic plane.
func isWordUnit(u uint16) bool {
	r := rune(u)
	return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) || (r >= 0xD800 && r <= 0xDFFF)
}
