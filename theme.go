//go:build windows

package main

import (
	"log"
	"syscall"
	"unsafe"
)

// The settings window's theme: "system" follows the Windows app mode
// (Settings > Personalization > Colors), "light" and "dark" pick one.

var (
	pSetWindowTheme = syscall.NewLazyDLL("uxtheme.dll").NewProc("SetWindowTheme")
	pRedrawWindow   = user32.NewProc("RedrawWindow")
)

const (
	dwmwaDarkMode   = 20 // Windows 10 20H1 and later: dark title bar text and buttons
	wmSettingChange = 0x001A
	wmSetRedraw     = 0x000B

	rdwInvalidate  = 0x0001
	rdwErase       = 0x0004
	rdwUpdateNow   = 0x0100
	rdwAllChildren = 0x0080
	rdwFrame       = 0x0400

	personalizeKey = `Software\Microsoft\Windows\CurrentVersion\Themes\Personalize`
)

// themes are the theme config values, in the order of the buttons.
var themes = [...]string{"system", "light", "dark"}

type palette struct {
	bg, card, cardBorder, navSel, text, text2, accent, accentDown, onAccent,
	field, fieldLine, button, buttonDown, buttonBorder, switchOff,
	errorCol, good, warn, idle, recording rgb
}

var lightPalette = palette{
	bg: 0xF3F3F3, card: 0xFBFBFB, cardBorder: 0xE5E5E5, navSel: 0xEAEAEA,
	text: 0x1B1B1B, text2: 0x5D5D5D, // 6:1 on the cards
	accent: 0x005FB8, accentDown: 0x004A91, onAccent: 0xFFFFFF,
	field: 0xFFFFFF, fieldLine: 0x868686,
	button: 0xFDFDFD, buttonDown: 0xF3F3F3, buttonBorder: 0xD1D1D1,
	switchOff: 0x5D5D5D,
	errorCol:  0xC42B1C, good: 0x0F7B0F, warn: 0x9D5D00, idle: 0x8A8A8A,
	recording: 0xE5F1FB,
}

var darkPalette = palette{
	bg: 0x202020, card: 0x2B2B2B, cardBorder: 0x1D1D1D, navSel: 0x2D2D2D,
	text: 0xFFFFFF, text2: 0xCFCFCF,
	accent: 0x60CDFF, accentDown: 0x4AB3E3, onAccent: 0x000000,
	field: 0x1F1F1F, fieldLine: 0x9A9A9A,
	button: 0x373737, buttonDown: 0x2A2A2A, buttonBorder: 0x454545,
	switchOff: 0xCFCFCF,
	errorCol:  0xFF99A4, good: 0x6CCB5F, warn: 0xFCE100, idle: 0x9A9A9A,
	recording: 0x1B3A50,
}

// normTheme returns the theme config value, with anything unknown as "system".
func normTheme(theme string) string {
	for _, t := range themes {
		if t == theme {
			return t
		}
	}
	return "system"
}

// themeIsDark says whether the theme config value means dark colours.
func themeIsDark(theme string) bool {
	switch theme {
	case "dark":
		return true
	case "light":
		return false
	}
	return systemDark()
}

// systemDark reads the Windows app mode. Missing (older Windows) means light.
func systemDark() bool {
	var k syscall.Handle
	if syscall.RegOpenKeyEx(syscall.HKEY_CURRENT_USER, utf16(personalizeKey), 0, syscall.KEY_QUERY_VALUE, &k) != nil {
		return false
	}
	defer syscall.RegCloseKey(k)
	var v, typ, n uint32 = 1, 0, 4
	if syscall.RegQueryValueEx(k, utf16("AppsUseLightTheme"), nil, &typ, (*byte)(unsafe.Pointer(&v)), &n) != nil {
		return false
	}
	return v == 0
}

// applyPalette sets the col* colours.
func applyPalette(dark bool) {
	p := lightPalette
	if dark {
		p = darkPalette
	}
	colBg, colCard, colCardBorder, colNavSel = p.bg, p.card, p.cardBorder, p.navSel
	colText, colText2 = p.text, p.text2
	colAccent, colAccentDown, colOnAccent = p.accent, p.accentDown, p.onAccent
	colField, colFieldLine = p.field, p.fieldLine
	colButton, colButtonDown, colButtonBorder = p.button, p.buttonDown, p.buttonBorder
	colSwitchOff = p.switchOff
	colError, colGood, colWarn, colIdle = p.errorCol, p.good, p.warn, p.idle
	colRecording = p.recording
}

// applyTheme sets the colours for the configured theme, themes the title bar
// and the standard controls to match, and repaints the whole window.
func (s *settingsWin) applyTheme() {
	dark := themeIsDark(s.cfg.Theme)
	if s.dark == dark && s.themed {
		return
	}
	s.dark, s.themed = dark, true
	applyPalette(dark)

	// Title bar: light or dark text and buttons, and the window's own colour
	// (Windows 11) so it reads as one surface. Older Windows ignores these.
	var on uint32
	if dark {
		on = 1
	}
	pDwmSetWindowAttribute.Call(s.hwnd, dwmwaDarkMode, uintptr(unsafe.Pointer(&on)), 4)
	capColor := uint32(colBg.ref())
	pDwmSetWindowAttribute.Call(s.hwnd, dwmwaCaptionColor, uintptr(unsafe.Pointer(&capColor)), 4)

	// Scroll bars of the lists and the combo box's button and drop-down. The
	// colours inside come from WM_CTLCOLOR*. Light removes the dark theme again.
	for _, c := range s.themedCtls {
		if dark {
			name := "DarkMode_Explorer"
			if c == s.alwaysCombo {
				name = "DarkMode_CFD"
			}
			pSetWindowTheme.Call(c, uintptr(unsafe.Pointer(utf16(name))), 0)
		} else {
			pSetWindowTheme.Call(c, 0, 0)
		}
	}

	s.statusDot = 0 // recomputed by refresh in the new colours
	if s.built {
		s.refresh()
	}
	pRedrawWindow.Call(s.hwnd, 0, 0, rdwInvalidate|rdwErase|rdwAllChildren|rdwFrame)
	log.Printf("settings: %s theme", map[bool]string{false: "light", true: "dark"}[dark])
}
