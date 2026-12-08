//go:build windows

package main

import (
	"math"
	"strings"
	"syscall"
	"unsafe"
)

// App pickers (Apps and Hide for Apps): a text box with an arrow button in a
// painted frame, and a list of the running apps that Duck draws itself in a
// popup window. The standard combo box's drop-down slides open and fills in
// row by row, and scrolls a few rows at a time; this list is painted whole
// before it is shown (off-screen, then one copy) and scrolls smoothly.
//
// The popup never takes the focus: it is shown without activating and the
// text box keeps the keyboard. The settings window's message loop passes the
// list keys (Up, Down, Page Up/Down, Enter, Esc) to it while it is open
// (pickerKey). It holds the mouse capture while open, so a click anywhere
// else closes it, as a drop-down list does.

var (
	pSetCapture        = user32.NewProc("SetCapture")
	pReleaseCapture    = user32.NewProc("ReleaseCapture")
	pGetCapture        = user32.NewProc("GetCapture")
	pClientToScreen    = user32.NewProc("ClientToScreen")
	pSetWindowPos      = user32.NewProc("SetWindowPos")
	pKillTimer         = user32.NewProc("KillTimer")
	pIntersectClipRect = gdi32.NewProc("IntersectClipRect")
)

const (
	pickerClassName = "Duck.PickerList"
	glyphChevron    = "" // ChevronDown, in Segoe Fluent Icons and MDL2 Assets

	pickerRowH     = 32 // logical pixels
	pickerPad      = 4  // above the first row and below the last
	pickerArrowW   = 28
	pickerVisible  = 8 // rows shown before the list scrolls
	pickerScrollW  = 14
	pickerTimerID  = 1
	pickerTimerMs  = 15
	pickerWheelRow = 3 // rows per wheel notch, eased in over a few frames

	csDropShadow                = 0x00020000
	wsPopup                     = 0x80000000
	wsExNoActivate              = 0x08000000
	swpNoActivate               = 0x0010
	swpShowWindow               = 0x0040
	wmMouseMove                 = 0x0200
	wmMouseWheel                = 0x020A
	wmCaptureChanged            = 0x0215
	wmMouseActivate             = 0x0021
	wmActivate                  = 0x0006
	wmMove                      = 0x0003
	maNoActivate                = 3
	enChange                    = 0x0300
	emSetSel                    = 0x00B1
	vkReturn                    = 0x0D
	vkPrior                     = 0x21 // Page Up
	vkNext                      = 0x22 // Page Down
	vkUp                        = 0x26
	vkDown                      = 0x28
	vkF4                        = 0x73
	dwmwaWindowCornerPreference = 33 // Windows 11
	dwmwaBorderColor            = 34 // Windows 11
	dwmwcpRoundSmall            = 3
)

// picker is one app picker: its text box and arrow button, and where its
// frame is (logical pixels, window client coordinates).
type picker struct {
	edit, arrow uintptr
	x, y, w     int
}

// pickerState is the popup list, while a picker's list is open.
type pickerState struct {
	hwnd     uintptr  // the popup window, made on first use
	open     *picker  // nil while closed
	all      []string // running apps, when it opened
	items    []string // all, filtered by what is typed
	hover    int      // highlighted row, -1 for none
	off, aim float64  // scroll offset in pixels, and where it is easing to
	mouseY   int32    // last mouse position over the list
	down     int      // row the mouse went down on
	drag     bool     // dragging the scroll bar
	dragY    int32
	dragOff  float64
	quiet    bool // text set by Duck, not typed: don't open or filter
}

// newPicker makes a picker whose frame is at x, y, w.
func (s *settingsWin) newPicker(page, x, y, w, editID, arrowID int) *picker {
	e := s.add(page, "EDIT", "", esLowercase|esAutoHScroll|wsTabStop|wsGroup, 0,
		x+10, y+6, w-20-pickerArrowW, fieldH-11, editID)
	pSendMessageW.Call(e, emSetLimitText, 260, 0)
	wordDeleteBox(e) // Ctrl+Backspace (textbox.go)
	pSendMessageW.Call(e, emSetCueBanner, 0, uintptr(unsafe.Pointer(utf16("Pick a running app or type e.g. game.exe"))))
	s.frames = append(s.frames, frame{e, page, x, y, w, fieldH, false})
	a := s.add(page, "BUTTON", "", bsOwnerDraw, 0, x+w-pickerArrowW-4, y+4, pickerArrowW, fieldH-8, arrowID)
	s.od[a] = &odCtl{kind: odChevron, bg: &colField}
	p := &picker{edit: e, arrow: a, x: x, y: y, w: w}
	s.pickers = append(s.pickers, p)
	return p
}

// pickerOf returns the picker whose text box or arrow is c, or nil.
func (s *settingsWin) pickerOf(c uintptr) *picker {
	for _, p := range s.pickers {
		if p.edit == c || p.arrow == c {
			return p
		}
	}
	return nil
}

func registerPickerClass(hInst, cursor uintptr) {
	wc := wndClassEx{
		Style:         csDropShadow,
		LpfnWndProc:   pickerWndProc,
		HInstance:     hInst,
		HCursor:       cursor,
		LpszClassName: utf16(pickerClassName),
	}
	wc.CbSize = uint32(unsafe.Sizeof(wc))
	pRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))
}

// openPicker shows p's list of running apps under its frame (above it if
// there is no room below).
func (s *settingsWin) openPicker(p *picker, filter bool) {
	ps := &s.pick
	if ps.hwnd == 0 {
		hInst, _, _ := pGetModuleHandleW.Call(0)
		ps.hwnd, _, _ = pCreateWindowExW.Call(wsExToolWindow|wsExNoActivate,
			uintptr(unsafe.Pointer(utf16(pickerClassName))), 0, wsPopup,
			0, 0, 0, 0, s.hwnd, 0, hInst, 0)
		if ps.hwnd == 0 {
			return
		}
		pref := uint32(dwmwcpRoundSmall)
		pDwmSetWindowAttribute.Call(ps.hwnd, dwmwaWindowCornerPreference, uintptr(unsafe.Pointer(&pref)), 4)
	}
	if ps.open != nil && ps.open != p {
		s.closePicker()
	}
	ps.open, ps.all = p, runningApps()
	ps.off, ps.aim, ps.mouseY, ps.drag = 0, 0, -1, false
	s.filterPicker(filter)
	border := uint32(colCardBorder.ref())
	pDwmSetWindowAttribute.Call(ps.hwnd, dwmwaBorderColor, uintptr(unsafe.Pointer(&border)), 4)
	s.placePicker()
	if c, _, _ := pGetCapture.Call(); c != ps.hwnd {
		pSetCapture.Call(ps.hwnd)
	}
	pInvalidateRect.Call(p.arrow, 0, 0)
}

// filterPicker shows the apps whose name contains what is typed (filter), or
// all of them with the typed one highlighted.
func (s *settingsWin) filterPicker(filter bool) {
	ps := &s.pick
	typed := strings.ToLower(strings.TrimSpace(getText(ps.open.edit)))
	ps.items, ps.hover = ps.all, -1
	if filter && typed != "" {
		ps.items = nil
		for _, a := range ps.all {
			if strings.Contains(a, typed) {
				ps.items = append(ps.items, a)
			}
		}
		if len(ps.items) > 0 {
			ps.hover = 0
		}
	} else {
		for i, a := range ps.items {
			if a == appName(typed) {
				ps.hover = i
			}
		}
	}
	ps.off, ps.aim = 0, 0
	if ps.hover >= 0 {
		s.scrollToRow(ps.hover, false)
	}
}

// placePicker sizes the popup for its rows and puts it under (or over) the
// frame, then paints it whole before it shows.
func (s *settingsWin) placePicker() {
	ps := &s.pick
	p := ps.open
	rows := len(ps.items)
	if rows == 0 {
		rows = 1 // "No apps"
	}
	rows = min(rows, pickerVisible)
	w, h := int32(s.px(p.w)), int32(s.px(rows*pickerRowH+2*pickerPad))
	below := struct{ X, Y int32 }{int32(s.px(p.x)), int32(s.px(p.y + fieldH + 4))}
	pClientToScreen.Call(s.hwnd, uintptr(unsafe.Pointer(&below)))
	var mi monitorInfo
	mi.CbSize = uint32(unsafe.Sizeof(mi))
	pGetMonitorInfoW.Call(monitorOf(s.hwnd), uintptr(unsafe.Pointer(&mi)))
	y := below.Y
	if y+h > mi.RcWork.Bottom {
		y = below.Y - int32(s.px(fieldH+8)) - h // above the frame
	}
	pSetWindowPos.Call(ps.hwnd, 0, uintptr(below.X), uintptr(y), uintptr(w), uintptr(h), swpNoActivate|swpShowWindow)
	pInvalidateRect.Call(ps.hwnd, 0, 0)
}

// closePicker hides the list.
func (s *settingsWin) closePicker() {
	ps := &s.pick
	p := ps.open
	if p == nil {
		return
	}
	ps.open, ps.drag = nil, false
	pKillTimer.Call(ps.hwnd, pickerTimerID)
	pShowWindow.Call(ps.hwnd, swHide)
	if c, _, _ := pGetCapture.Call(); c == ps.hwnd {
		pReleaseCapture.Call() // WM_CAPTURECHANGED finds it closed already
	}
	pInvalidateRect.Call(p.arrow, 0, 0)
}

// choosePicker puts row i in the text box and closes the list.
func (s *settingsWin) choosePicker(i int) {
	ps := &s.pick
	p := ps.open
	if p == nil || i < 0 || i >= len(ps.items) {
		return
	}
	name := ps.items[i]
	s.closePicker()
	ps.quiet = true
	setText(p.edit, name)
	ps.quiet = false
	pSetFocus.Call(p.edit)
	n := uintptr(len(name))
	pSendMessageW.Call(p.edit, emSetSel, n, n) // caret at the end, nothing selected
}

// pickerKey handles a key for an open list, or opens it (Alt+Down, F4) from
// a picker's text box. It reports whether the key was used.
func (s *settingsWin) pickerKey(m *msg) bool {
	if m.Message != wmKeyDown && m.Message != wmSysKeyDown {
		return false
	}
	ps := &s.pick
	vk := m.WParam
	alt := m.Message == wmSysKeyDown
	if ps.open == nil {
		p := s.pickerOf(m.Hwnd)
		if p != nil && m.Hwnd == p.edit && (vk == vkF4 || (alt && vk == vkDown)) {
			s.openPicker(p, false)
			return true
		}
		return false
	}
	n := len(ps.items)
	move := func(to int) {
		if n == 0 {
			return
		}
		ps.hover = max(0, min(n-1, to))
		s.scrollToRow(ps.hover, true)
		pInvalidateRect.Call(ps.hwnd, 0, 0)
	}
	switch {
	case vk == vkDown && !alt:
		move(ps.hover + 1)
	case vk == vkUp && !alt:
		move(ps.hover - 1)
	case vk == vkNext:
		move(ps.hover + pickerVisible - 1)
	case vk == vkPrior:
		move(ps.hover - (pickerVisible - 1))
	case vk == vkReturn:
		if ps.hover >= 0 {
			s.choosePicker(ps.hover)
		} else {
			s.closePicker()
		}
	case vk == vkEscape || vk == vkF4 || (alt && (vk == vkUp || vk == vkDown)):
		s.closePicker()
	case vk == vkTab:
		s.closePicker()
		return false // Tab still moves to the next control
	default:
		return false // typing goes to the text box (and filters the list)
	}
	return true
}

// pickerMetrics returns the popup's client size, the height of all rows and
// the furthest it can scroll, in pixels.
func (s *settingsWin) pickerMetrics() (w, h int32, content, maxOff float64) {
	var cr rect
	pGetClientRect.Call(s.pick.hwnd, uintptr(unsafe.Pointer(&cr)))
	w, h = cr.Right, cr.Bottom
	content = float64(len(s.pick.items) * s.px(pickerRowH))
	maxOff = math.Max(0, content-float64(h-2*int32(s.px(pickerPad))))
	return
}

// scrollToRow scrolls just enough for row i to be in view.
func (s *settingsWin) scrollToRow(i int, ease bool) {
	ps := &s.pick
	_, h, _, maxOff := s.pickerMetrics()
	inner := float64(h - 2*int32(s.px(pickerPad)))
	top := float64(i * s.px(pickerRowH))
	if top < ps.aim {
		ps.aim = top
	} else if top+float64(s.px(pickerRowH)) > ps.aim+inner {
		ps.aim = top + float64(s.px(pickerRowH)) - inner
	}
	ps.aim = math.Max(0, math.Min(maxOff, ps.aim))
	if !ease {
		ps.off = ps.aim
		return
	}
	pSetTimer.Call(ps.hwnd, pickerTimerID, pickerTimerMs, 0)
}

// pickerWheel scrolls the list by wheel notches, eased over a few frames.
func (s *settingsWin) pickerWheel(wParam uintptr) {
	ps := &s.pick
	_, _, _, maxOff := s.pickerMetrics()
	delta := float64(int16(wParam >> 16))
	ps.aim = math.Max(0, math.Min(maxOff, ps.aim-delta/120*pickerWheelRow*float64(s.px(pickerRowH))))
	pSetTimer.Call(ps.hwnd, pickerTimerID, pickerTimerMs, 0)
}

// pickerRowAt returns the row at client y, or -1.
func (s *settingsWin) pickerRowAt(y int32) int {
	ps := &s.pick
	v := float64(y-int32(s.px(pickerPad))) + ps.off
	if v < 0 {
		return -1
	}
	i := int(v) / s.px(pickerRowH)
	if i >= len(ps.items) {
		return -1
	}
	return i
}

// pickerThumb returns the scroll bar thumb's top and height, or 0, 0 when
// everything fits.
func (s *settingsWin) pickerThumb() (top, height float64) {
	_, h, content, maxOff := s.pickerMetrics()
	if maxOff <= 0 {
		return 0, 0
	}
	pad := float64(s.px(pickerPad))
	inner := float64(h) - 2*pad
	height = math.Max(float64(s.px(24)), inner*inner/content)
	return pad + (inner-height)*s.pick.off/maxOff, height
}

// paintPicker draws the list off-screen and copies it in one step.
func (s *settingsWin) paintPicker(hdc uintptr) {
	ps := &s.pick
	w, h, _, _ := s.pickerMetrics()
	if w <= 0 || h <= 0 {
		return
	}
	mem, _, _ := pCreateCompatibleDC.Call(hdc)
	bmp, _, _ := pCreateCompatibleBitmap.Call(hdc, uintptr(w), uintptr(h))
	old, _, _ := pSelectObject.Call(mem, bmp)

	fillRect(mem, rect{Right: w, Bottom: h}, colCard)
	pad, rowH := int32(s.px(pickerPad)), int32(s.px(pickerRowH))
	textRight := w - int32(s.px(pickerScrollW))
	f := func(v int) float64 { return float64(s.px(v)) }

	thumbTop, thumbH := s.pickerThumb()
	cv := newCanvas(mem)
	if thumbH > 0 {
		cv.fillRound(float64(w)-f(8), thumbTop, f(3), thumbH, f(2), colText2)
	}
	cv.close()

	pIntersectClipRect.Call(mem, 0, uintptr(pad), uintptr(w), uintptr(h-pad))
	if len(ps.items) == 0 {
		r := rect{Left: int32(s.px(12)), Top: pad, Right: textRight, Bottom: pad + rowH}
		drawText(mem, "No apps with a window open", settingsRes.font, colText2, r, dtVCenter|dtSingleLine|dtEndEllipsis)
	}
	first := max(0, int(ps.off)/int(rowH))
	for i := first; i < len(ps.items); i++ {
		top := pad + int32(i)*rowH - int32(ps.off)
		if top >= h {
			break
		}
		if i == ps.hover {
			cv := newCanvas(mem)
			cv.fillRound(f(4), float64(top)+f(2), float64(textRight)-f(4), float64(rowH)-f(4), f(4), colNavSel)
			cv.close()
		}
		r := rect{Left: int32(s.px(12)), Top: top, Right: textRight - int32(s.px(4)), Bottom: top + rowH}
		drawText(mem, ps.items[i], settingsRes.font, colText, r, dtVCenter|dtSingleLine|dtEndEllipsis)
	}

	pBitBlt.Call(hdc, 0, 0, uintptr(w), uintptr(h), mem, 0, 0, srcCopy)
	pSelectObject.Call(mem, old)
	pDeleteObject.Call(bmp)
	pDeleteDC.Call(mem)
}

// pickerWndProc must be created exactly once (syscall.NewCallback slots are never freed).
var pickerWndProc = syscall.NewCallback(func(hwnd, msg, wParam, lParam uintptr) uintptr {
	s := sw
	if s == nil || s.pick.hwnd != hwnd {
		r, _, _ := pDefWindowProcW.Call(hwnd, msg, wParam, lParam)
		return r
	}
	ps := &s.pick
	x, y := int32(int16(lParam)), int32(int16(lParam>>16))
	switch msg {
	case wmPaint:
		var pst paintStruct
		dc, _, _ := pBeginPaint.Call(hwnd, uintptr(unsafe.Pointer(&pst)))
		s.paintPicker(dc)
		pEndPaint.Call(hwnd, uintptr(unsafe.Pointer(&pst)))
		return 0
	case wmEraseBkgnd:
		return 1
	case wmMouseActivate:
		return maNoActivate // the text box keeps the focus
	case wmTimer:
		d := ps.aim - ps.off
		if math.Abs(d) < 0.5 {
			ps.off = ps.aim
			pKillTimer.Call(hwnd, pickerTimerID)
		} else {
			ps.off += d * 0.35
		}
		if ps.mouseY >= 0 && !ps.drag { // the row under a still mouse changes as it scrolls
			if i := s.pickerRowAt(ps.mouseY); i >= 0 {
				ps.hover = i
			}
		}
		pInvalidateRect.Call(hwnd, 0, 0)
		return 0
	case wmMouseWheel:
		s.pickerWheel(wParam)
		return 0
	case wmMouseMove:
		w, h, _, maxOff := s.pickerMetrics()
		if ps.drag {
			_, thumbH := s.pickerThumb()
			track := float64(h-2*int32(s.px(pickerPad))) - thumbH
			if track > 0 {
				ps.off = math.Max(0, math.Min(maxOff, ps.dragOff+float64(y-ps.dragY)*maxOff/track))
				ps.aim = ps.off
				pInvalidateRect.Call(hwnd, 0, 0)
			}
			return 0
		}
		if x < 0 || y < 0 || x >= w || y >= h {
			ps.mouseY = -1
			return 0
		}
		ps.mouseY = y
		if i := s.pickerRowAt(y); i >= 0 && i != ps.hover {
			ps.hover = i
			pInvalidateRect.Call(hwnd, 0, 0)
		}
		return 0
	case wmLButtonDown, wmLButtonDblClk:
		w, h, _, maxOff := s.pickerMetrics()
		if x < 0 || y < 0 || x >= w || y >= h {
			s.closePicker() // a click outside the list
			return 0
		}
		if maxOff > 0 && x >= w-int32(s.px(pickerScrollW)) {
			ps.drag, ps.dragY, ps.dragOff = true, y, ps.off
			pKillTimer.Call(hwnd, pickerTimerID)
			return 0
		}
		ps.down = s.pickerRowAt(y)
		return 0
	case wmLButtonUp:
		if ps.drag {
			ps.drag = false
			return 0
		}
		if i := s.pickerRowAt(y); i >= 0 && i == ps.down {
			s.choosePicker(i)
		}
		ps.down = -1
		return 0
	case wmCaptureChanged:
		if lParam != hwnd {
			s.closePicker() // e.g. another window came to the front
		}
		return 0
	}
	r, _, _ := pDefWindowProcW.Call(hwnd, msg, wParam, lParam)
	return r
})
