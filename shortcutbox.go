//go:build windows

package main

import (
	"log"
	"strings"
	"syscall"
)

// Shortcut boxes on the settings window's Shortcuts page. Each is a read-only
// EDIT control whose window procedure is replaced (subclassed) so the keys
// pressed while it has the focus become the shortcut. This only sees keys sent
// to Duck's own window: it is not a keyboard hook.
//
// The box never shows a caret or selected text: focus and mouse clicks are
// handled here instead of by the EDIT control, and while it records it is
// tinted (WM_CTLCOLORSTATIC in settings.go) so it is clear it is listening.

var (
	pSetWindowLongPtrW = user32.NewProc("SetWindowLongPtrW")
	pCallWindowProcW   = user32.NewProc("CallWindowProcW")
	pGetKeyState       = user32.NewProc("GetKeyState")
	pSetFocus          = user32.NewProc("SetFocus")
	pSetCursor         = user32.NewProc("SetCursor")
	pInvalidateRect    = user32.NewProc("InvalidateRect")
	pCreateSolidBrush  = gdi32.NewProc("CreateSolidBrush")
)

const (
	esReadOnly = 0x0800
	esCenter   = 0x0001

	wmSetFocus      = 0x0007
	wmKillFocus     = 0x0008
	wmSetCursor     = 0x0020
	wmContextMenu   = 0x007B
	wmGetDlgCode    = 0x0087
	wmKeyDown       = 0x0100
	wmKeyUp         = 0x0101
	wmChar          = 0x0102
	wmSysKeyDown    = 0x0104
	wmSysKeyUp      = 0x0105
	wmSysChar       = 0x0106
	wmLButtonDown   = 0x0201
	wmLButtonDblClk = 0x0203
	wmPaste         = 0x0302
	dlgcWantAll     = 0x0004 // the box gets Enter and Esc instead of the window
	dlgcHasSetSel   = 0x0008 // the dialog would select all text on Tab: not wanted
	vkBack          = 0x08
	vkTab           = 0x09
	vkShift         = 0x10
	vkControl       = 0x11
	vkMenu          = 0x12 // Alt
	vkEscape        = 0x1B
	vkLWin          = 0x5B
	vkRWin          = 0x5C
	keyDownBit      = 0x8000
	gwlpWndProcArg  = -4
	recordingColor  = 0x00FBF1E5 // BGR of a light blue, the box while it records
)

// shortcutLabels name the shortcuts, in hotkeySlots order.
var shortcutLabels = [len(hotkeySlots)]string{"Pause / Resume", "Keep taskbar hidden"}

var (
	// shortcutEditProc is the EDIT class's own window procedure, which the
	// boxes pass everything else on to. Set when the first box is made.
	shortcutEditProc uintptr
	recordingBrush   uintptr // made once, kept for the life of the process
)

// gwlpWndProc is gwlpWndProcArg as a variable: a negative constant cannot be
// converted to uintptr, a variable can (it wraps, as Win32 expects).
var gwlpWndProc = gwlpWndProcArg

// shortcutBox makes the box for shortcut i.
func (s *settingsWin) shortcutBox(page, i, x, y, w, id int) uintptr {
	c := s.edit(page, shortcutDisplay(*s.shortcut(i)), esReadOnly|esCenter, x, y, w, id)
	old, _, _ := pSetWindowLongPtrW.Call(c, uintptr(gwlpWndProc), shortcutBoxProc)
	shortcutEditProc = old
	if recordingBrush == 0 {
		recordingBrush, _, _ = pCreateSolidBrush.Call(recordingColor)
	}
	return c
}

// shortcut returns the saved shortcut text for slot i.
func (s *settingsWin) shortcut(i int) *string {
	if i == 0 {
		return &s.cfg.Hotkey
	}
	return &s.cfg.HideHotkey
}

// shortcutDisplay shows a config shortcut the way the box shows it.
func shortcutDisplay(text string) string {
	if strings.TrimSpace(text) == "" {
		return "None"
	}
	if h, err := parseHotkey(text); err == nil {
		return h.name
	}
	return text // not valid; the line under the box says why
}

// recordingBox returns the box that is recording, or 0.
func (s *settingsWin) recordingBox() uintptr {
	if s.hkRecording && s.hkFocus >= 0 {
		return s.hkBox[s.hkFocus]
	}
	return 0
}

// setRecording starts or stops recording in box i and repaints it in the
// matching colour.
func (s *settingsWin) setRecording(i int, on bool) {
	s.hkRecording = on
	pInvalidateRect.Call(s.hkBox[i], 0, 1)
	s.refresh()
}

// shortcutBoxProc must be created exactly once (syscall.NewCallback slots are never freed).
var shortcutBoxProc = syscall.NewCallback(func(hwnd, msg, wParam, lParam uintptr) uintptr {
	s := sw
	i := -1
	if s != nil {
		for j, b := range s.hkBox {
			if b == hwnd {
				i = j
			}
		}
	}
	if i < 0 || s.closing {
		r, _, _ := pCallWindowProcW.Call(shortcutEditProc, hwnd, msg, wParam, lParam)
		return r
	}
	switch msg {
	case wmGetDlgCode:
		r, _, _ := pCallWindowProcW.Call(shortcutEditProc, hwnd, msg, wParam, lParam)
		r &^= dlgcHasSetSel
		// Asking for all keys also takes Tab from the window, so leave Tab
		// (the key is down while the window asks) to move between controls.
		if tab, _, _ := pGetKeyState.Call(vkTab); s.hkRecording && s.hkFocus == i && tab&keyDownBit == 0 {
			r |= dlgcWantAll
		}
		return r
	case wmSetFocus:
		// Not passed on: the EDIT control would show a blinking caret.
		// Nothing is registered while recording, so Duck's own shortcuts can
		// be pressed here without toggling anything.
		holdHotkeys(true)
		s.hkFocus, s.hkMsg[i] = i, ""
		s.setRecording(i, true)
		return 0
	case wmKillFocus:
		s.hkFocus, s.hkMsg[i] = -1, ""
		s.setRecording(i, false)
		setText(hwnd, shortcutDisplay(*s.shortcut(i)))
		holdHotkeys(false)
		return 0
	case wmLButtonDown, wmLButtonDblClk:
		// Not passed on, so a click never places a caret or selects text.
		if s.hkFocus != i {
			pSetFocus.Call(hwnd)
		} else if !s.hkRecording {
			s.hkMsg[i] = ""
			s.setRecording(i, true)
		}
		return 0
	case wmSetCursor:
		arrow, _, _ := pLoadCursorW.Call(0, idcArrow) // not the text I-beam
		pSetCursor.Call(arrow)
		return 1
	case wmKeyDown, wmSysKeyDown:
		if !s.hkRecording {
			s.setRecording(i, true)
		}
		s.recordKey(i, wParam)
		return 0
	case wmKeyUp, wmSysKeyUp:
		if s.hkRecording {
			s.showHeld(i)
		}
		return 0
	case wmChar, wmSysChar, wmContextMenu, wmPaste:
		return 0 // no typing, pasting or menu: keys only
	}
	r, _, _ := pCallWindowProcW.Call(shortcutEditProc, hwnd, msg, wParam, lParam)
	return r
})

// heldModifiers returns the modifier keys held now, in config spelling.
func heldModifiers() []string {
	down := func(vk uintptr) bool {
		r, _, _ := pGetKeyState.Call(vk)
		return r&keyDownBit != 0
	}
	var mods []string
	if down(vkControl) {
		mods = append(mods, "ctrl")
	}
	if down(vkMenu) {
		mods = append(mods, "alt")
	}
	if down(vkShift) {
		mods = append(mods, "shift")
	}
	if down(vkLWin) || down(vkRWin) {
		mods = append(mods, "win")
	}
	return mods
}

func isModifierKey(vk uintptr) bool {
	switch vk {
	case vkShift, vkControl, vkMenu, vkLWin, vkRWin,
		0xA0, 0xA1, 0xA2, 0xA3, 0xA4, 0xA5: // left/right Shift, Ctrl, Alt
		return true
	}
	return false
}

// showHeld shows the modifiers held so far ("Ctrl+Alt+..."), or the saved
// shortcut once they are all released.
func (s *settingsWin) showHeld(i int) {
	mods := heldModifiers()
	if len(mods) == 0 {
		setText(s.hkBox[i], shortcutDisplay(*s.shortcut(i)))
		return
	}
	names := make([]string, len(mods))
	for j, m := range mods {
		names[j] = strings.ToUpper(m[:1]) + m[1:]
	}
	setText(s.hkBox[i], strings.Join(names, "+")+"+...")
}

// recordKey handles a key pressed in box i. Any key, with or without
// modifiers, becomes the shortcut, except Esc and Backspace on their own,
// which cancel and turn the shortcut off.
func (s *settingsWin) recordKey(i int, vk uintptr) {
	mods := heldModifiers()
	switch {
	case isModifierKey(vk):
		s.showHeld(i)
		return
	case vk == vkEscape && len(mods) == 0:
		s.hkMsg[i] = ""
		setText(s.hkBox[i], shortcutDisplay(*s.shortcut(i)))
		s.setRecording(i, false)
		return
	case vk == vkBack && len(mods) == 0:
		s.setShortcut(i, "")
		return
	}
	key, _ := hotkeyKeyName(uint32(vk))
	text := strings.Join(append(mods, key), "+")
	if _, err := parseHotkey(text); err != nil { // not expected: every key has a name
		s.hkMsg[i] = "Not valid: " + err.Error()
		s.refresh()
		return
	}
	s.setShortcut(i, text)
}

// setShortcut saves text ("" turns it off) as shortcut i and stops recording;
// pressing a key in the box again starts over.
func (s *settingsWin) setShortcut(i int, text string) {
	s.hkMsg[i] = ""
	if cur := s.shortcut(i); text != *cur {
		*cur = text
		s.save(hotkeySlots[i].key, text)
	} else {
		log.Printf("settings: %s unchanged", hotkeySlots[i].key)
	}
	setText(s.hkBox[i], shortcutDisplay(text))
	if s.hkFocus == i {
		s.setRecording(i, false)
	} else {
		s.refresh()
	}
}
