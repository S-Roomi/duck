//go:build windows

package main

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"
)

// The settings window: a page list on the left, the page on the right, built
// from standard Windows controls. Every change is saved to config.json at once
// (text boxes when they lose focus or on Enter) and the main loop reloads it.
// The window runs on its own OS-locked thread with a message loop; it exists
// only while open, and closing it ends the thread.

var (
	comctl32 = syscall.NewLazyDLL("comctl32.dll")

	pInitCommonControlsEx     = comctl32.NewProc("InitCommonControlsEx")
	pCreateActCtxW            = kernel32.NewProc("CreateActCtxW")
	pActivateActCtx           = kernel32.NewProc("ActivateActCtx")
	pDeactivateActCtx         = kernel32.NewProc("DeactivateActCtx")
	pSendMessageW             = user32.NewProc("SendMessageW")
	pIsDialogMessageW         = user32.NewProc("IsDialogMessageW")
	pTranslateMessage         = user32.NewProc("TranslateMessage")
	pSetWindowTextW           = user32.NewProc("SetWindowTextW")
	pGetWindowTextW           = user32.NewProc("GetWindowTextW")
	pGetWindowTextLengthW     = user32.NewProc("GetWindowTextLengthW")
	pSetTimer                 = user32.NewProc("SetTimer")
	pGetFocus                 = user32.NewProc("GetFocus")
	pGetParent                = user32.NewProc("GetParent")
	pLoadCursorW              = user32.NewProc("LoadCursorW")
	pAdjustWindowRectEx       = user32.NewProc("AdjustWindowRectEx")
	pBeginPaint               = user32.NewProc("BeginPaint")
	pEndPaint                 = user32.NewProc("EndPaint")
	pFillRect                 = user32.NewProc("FillRect")
	pGetSysColor              = user32.NewProc("GetSysColor")
	pGetSysColorBrush         = user32.NewProc("GetSysColorBrush")
	pGetDC                    = user32.NewProc("GetDC")
	pReleaseDC                = user32.NewProc("ReleaseDC")
	pMessageBeep              = user32.NewProc("MessageBeep")
	pSystemParametersInfoW    = user32.NewProc("SystemParametersInfoW")
	pAllowSetForegroundWindow = user32.NewProc("AllowSetForegroundWindow")
	pCreateFontW              = gdi32.NewProc("CreateFontW")
	pGetDeviceCaps            = gdi32.NewProc("GetDeviceCaps")
	pSetBkColor               = gdi32.NewProc("SetBkColor")
	pSetTextColor             = gdi32.NewProc("SetTextColor")
)

const (
	settingsClassName = "Duck.SettingsWindow"
	// Set by a second launch so the running instance opens this window.
	settingsEventName = `Local\Duck.Settings`

	wsOverlapped      = 0x00000000
	wsCaption         = 0x00C00000
	wsSysMenu         = 0x00080000
	wsMinimizeBox     = 0x00020000
	wsChild           = 0x40000000
	wsVisible         = 0x10000000
	wsTabStop         = 0x00010000
	wsGroup           = 0x00020000
	wsVScroll         = 0x00200000
	wsExControlParent = 0x00010000
	wsExClientEdge    = 0x00000200

	bsCheckBox        = 0x2 // checked state set by the code (Pause, Keep hidden)
	bsAutoCheckBox    = 0x3
	bsGroupBox        = 0x7
	bsAutoRadioButton = 0x9
	esAutoHScroll     = 0x0080
	esNumber          = 0x2000
	esLowercase       = 0x0010
	lbsNotify         = 0x0001
	lbsNoIntegralH    = 0x0100
	lbsNoSel          = 0x4000
	ssNoPrefix        = 0x0080 // show "&" in app names literally

	wmPaint            = 0x000F
	wmSetFont          = 0x0030
	wmDisplayChange    = 0x007E
	wmSetIcon          = 0x0080
	wmCommand          = 0x0111
	wmTimer            = 0x0113
	wmCtlColorEdit     = 0x0133
	wmCtlColorListBox  = 0x0134
	wmCtlColorStatic   = 0x0138
	bmGetCheck         = 0x00F0
	bmSetCheck         = 0x00F1
	bnClicked          = 0
	enKillFocus        = 0x0200
	lbnSelChange       = 1
	lbAddString        = 0x0180
	lbDeleteString     = 0x0182
	lbResetContent     = 0x0184
	lbSetCurSel        = 0x0186
	lbGetCurSel        = 0x0188
	emSetLimitText     = 0x00C5
	idOK               = 1 // Enter in the window (IsDialogMessage)
	idCancel           = 2 // Esc
	colorWindow        = 5
	colorBtnFace       = 15
	logPixelsY         = 90
	spiGetWorkArea     = 0x0030
	swShow             = 5
	swRestore          = 9
	idcArrow           = 32512
	smCxIcon           = 11
	smCyIcon           = 12
	iconSmall          = 0
	iconBig            = 1
	asfwAny            = 0xFFFFFFFF // (DWORD)-1: any process may take the foreground
	actctxAssemblyDir  = 0x4        // ACTCTX_FLAG_ASSEMBLY_DIRECTORY_VALID
	actctxResourceName = 0x8        // ACTCTX_FLAG_RESOURCE_NAME_VALID
	iccStandardClasses = 0x4000
	settingsTimerID    = 1
	errTextColor       = 0x001C2BC4 // BGR of a dark red that reads on white
)

// Control IDs. They start above IDOK/IDCANCEL.
const (
	idNav = 100 + iota
	idPause
	idForce
	idEnter
	idLeave
	idAutostart
	idTray
	idIgnoreList
	idIgnoreEdit
	idIgnoreAdd
	idIgnoreRemove
	idWhiteList
	idWhiteEdit
	idWhiteAdd
	idWhiteRemove
	idHotkey
	idHideHotkey
	idHotkeyClear
	idHideHotkeyClear
	idPerAll
	idPerOne
	idReassert
	idPoll
	idOpenConfig
	idOpenLog
	idQuit
	idAlwaysList
	idAlwaysEdit
	idAlwaysAdd
	idAlwaysRemove
	idSidePause
	idThemeSystem // idThemeSystem+i is themes[i]
	idThemeLight
	idThemeDark
	idIgnoreArrow // the pickers' arrow buttons
	idWhiteArrow
	idAlwaysArrow
)

// The pages, in the order of the list on the left.
var settingsPages = [...]string{"General", "Apps", "Hide for Apps", "Shortcuts", "Monitors", "Advanced"}

const (
	pageGeneral = iota
	pageApps
	pageAlways
	pageShortcuts
	pageMonitors
	pageAdvanced
)

type actCtx struct {
	CbSize                 uint32
	DwFlags                uint32
	LpSource               *uint16
	WProcessorArchitecture uint16
	WLangID                uint16
	LpAssemblyDirectory    *uint16
	LpResourceName         uintptr
	LpApplicationName      *uint16
	HModule                uintptr
}

type paintStruct struct {
	Hdc         uintptr
	FErase      int32
	RcPaint     rect
	FRestore    int32
	FIncUpdate  int32
	RgbReserved [32]byte
}

var (
	settingsOpen atomic.Bool    // a settings thread is running
	settingsHwnd atomic.Uintptr // its window, 0 while it is being created or closed
	stopEvent    uintptr        // the stop event, set by run(); Quit in the window sets it

	settingsOnce sync.Once
	settingsRes  struct {
		actCtx          uintptr // 0 if visual styles are unavailable
		dpi             int
		font, small     uintptr // body text, descriptions
		strong, head    uintptr // status title, page title
		icon            uintptr // page list icons
		iconSmall       uintptr // chevron of the app pickers
		iconBig, iconSm uintptr
	}
)

// sw is the open window's state. Only the settings thread touches it.
var sw *settingsWin

type settingsWin struct {
	hwnd    uintptr
	path    string // config.json
	cfg     Config // values as last saved
	page    int
	pages   [len(settingsPages)][]uintptr // controls shown only on each page
	closing bool                          // WM_CLOSE seen: ignore focus-loss saves
	texts   map[uintptr]string            // last text set by refresh, to avoid flicker
	od      map[uintptr]*odCtl            // owner-drawn buttons, switches and segments
	cards   []*card
	notes   []note
	frames  []frame

	statusTitle, statusSub string // status card text, from statusParts
	statusDot              rgb

	nav, sidePause                          uintptr
	pause, force, enter, leave              uintptr
	autostart, tray                         uintptr
	ignoreList, whiteList, alwaysList       uintptr
	ignorePick, whitePick, alwaysPick       *picker                   // app pickers (picker.go)
	hkBox                                   [len(hotkeySlots)]uintptr // shortcut boxes (shortcutbox.go)
	hkCard                                  [len(hotkeySlots)]*card   // their cards; the description shows hints
	hkMsg                                   [len(hotkeySlots)]string  // problem with the last keys pressed in each box
	hkFocus                                 int                       // shortcut box with the focus, -1 if none
	hkRecording                             bool                      // that box is taking key presses (Esc and Enter included)
	perAll, perOne, monList, reassert, poll uintptr
	quit                                    uintptr
	themeBtn                                [len(themes)]uintptr // System, Light, Dark

	dark, themed bool        // colours in use; themed once applyTheme has run
	built        bool        // controls exist
	themedCtls   []uintptr   // lists and the combo box: dark scroll bars (theme.go)
	pickers      []*picker   // the app pickers (picker.go)
	pick         pickerState // their popup list
}

// openSettings shows the settings window, or brings it to the front if it is
// already open. It can be called from any thread.
func openSettings() {
	if !settingsOpen.CompareAndSwap(false, true) {
		if h := settingsHwnd.Load(); h != 0 {
			pShowWindow.Call(h, swRestore)
			pSetForegroundWindow.Call(h)
		}
		return
	}
	go runSettingsWindow()
}

// signalShowSettings is called by a second launch: it asks the running
// instance to open its settings window. It returns false if the running
// instance has no such event (an older Duck).
func signalShowSettings() bool {
	h, _, _ := pOpenEventW.Call(eventModifyState, 0, uintptr(unsafe.Pointer(utf16(settingsEventName))))
	if h == 0 {
		return false
	}
	defer pCloseHandle.Call(h)
	// This process was just started by the user, so it may hand the
	// foreground to the running instance; otherwise the window would open
	// behind the active one.
	pAllowSetForegroundWindow.Call(asfwAny)
	r, _, _ := pSetEvent.Call(h)
	return r != 0
}

// initSettingsResources creates what every settings window shares: the
// visual-styles activation context, fonts, icons and the window class. They
// live until the process ends.
func initSettingsResources() {
	r := &settingsRes
	// Without a manifest, controls draw in the Windows 95 style. A stdlib-only
	// build has no manifest resource, so borrow the comctl32 v6 manifest that
	// shell32.dll carries (resource 124) through an activation context.
	sysDir := filepath.Join(os.Getenv("SystemRoot"), "System32")
	if os.Getenv("SystemRoot") == "" {
		sysDir = `C:\Windows\System32`
	}
	ac := actCtx{
		DwFlags:             actctxAssemblyDir | actctxResourceName,
		LpSource:            utf16(filepath.Join(sysDir, "shell32.dll")),
		LpAssemblyDirectory: utf16(sysDir),
		LpResourceName:      124,
	}
	ac.CbSize = uint32(unsafe.Sizeof(ac))
	h, _, err := pCreateActCtxW.Call(uintptr(unsafe.Pointer(&ac)))
	if h == 0 || h == ^uintptr(0) {
		log.Printf("settings: visual styles unavailable, using classic controls: %v", err)
	} else {
		r.actCtx = h
	}

	r.dpi = 96
	if dc, _, _ := pGetDC.Call(0); dc != 0 {
		if d, _, _ := pGetDeviceCaps.Call(dc, logPixelsY); d > 0 {
			r.dpi = int(d)
		}
		pReleaseDC.Call(0, dc)
	}
	text := pickFace("Segoe UI Variable Text", "Segoe UI")
	display := pickFace("Segoe UI Variable Display", "Segoe UI")
	r.font, r.small, r.strong = makeFont(text, 14, 400), makeFont(text, 12, 400), makeFont(text, 14, 600)
	r.head = makeFont(display, 28, 600)
	iconFace := pickFace("Segoe Fluent Icons", "Segoe MDL2 Assets")
	r.icon, r.iconSmall = makeFont(iconFace, 16, 400), makeFont(iconFace, 10, 400)
	startGdiplus()
	r.iconBig = makeIcon(smCxIcon, smCyIcon, 32)
	r.iconSm = makeTrayIcon()

	hInst, _, _ := pGetModuleHandleW.Call(0)
	cursor, _, _ := pLoadCursorW.Call(0, idcArrow)
	wc := wndClassEx{
		LpfnWndProc:   settingsWndProc,
		HInstance:     hInst,
		HIcon:         r.iconBig,
		HIconSm:       r.iconSm,
		HCursor:       cursor,
		HbrBackground: 0, // painted in WM_PAINT
		LpszClassName: utf16(settingsClassName),
	}
	wc.CbSize = uint32(unsafe.Sizeof(wc))
	pRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))
	registerPickerClass(hInst, cursor)
}

func runSettingsWindow() {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer settingsOpen.Store(false)

	settingsOnce.Do(initSettingsResources)
	if settingsRes.actCtx != 0 {
		var cookie uintptr
		if ok, _, _ := pActivateActCtx.Call(settingsRes.actCtx, uintptr(unsafe.Pointer(&cookie))); ok != 0 {
			defer pDeactivateActCtx.Call(0, cookie)
		}
	}
	// Loads comctl32 (v6 while the context is active), which themes the
	// standard controls created below.
	icc := [2]uint32{8, iccStandardClasses}
	pInitCommonControlsEx.Call(uintptr(unsafe.Pointer(&icc)))

	path := filepath.Join(exeDir, "config.json")
	cfg, err := loadConfig(path)
	if err != nil && !os.IsNotExist(err) {
		log.Printf("settings: config problem, showing defaults: %v", err)
	}
	s := &settingsWin{path: path, cfg: cfg, texts: map[uintptr]string{}, od: map[uintptr]*odCtl{}}
	sw = s

	style := uintptr(wsOverlapped | wsCaption | wsSysMenu | wsMinimizeBox | wsClipChildren)
	wr := rect{Right: int32(s.px(clientW)), Bottom: int32(s.px(clientH))}
	pAdjustWindowRectEx.Call(uintptr(unsafe.Pointer(&wr)), style, 0, wsExControlParent)
	w, h := wr.Right-wr.Left, wr.Bottom-wr.Top
	var work rect // center on the primary monitor's work area
	pSystemParametersInfoW.Call(spiGetWorkArea, 0, uintptr(unsafe.Pointer(&work)), 0)
	x := work.Left + (work.Right-work.Left-w)/2
	y := work.Top + (work.Bottom-work.Top-h)/2

	hInst, _, _ := pGetModuleHandleW.Call(0)
	hwnd, _, err := pCreateWindowExW.Call(wsExControlParent,
		uintptr(unsafe.Pointer(utf16(settingsClassName))),
		uintptr(unsafe.Pointer(utf16("Duck Settings"))),
		style, uintptr(x), uintptr(y), uintptr(w), uintptr(h), 0, 0, hInst, 0)
	if hwnd == 0 {
		log.Printf("settings: could not create the window: %v", err)
		sw = nil
		return
	}
	s.hwnd = hwnd
	pSendMessageW.Call(hwnd, wmSetIcon, iconBig, settingsRes.iconBig)
	pSendMessageW.Call(hwnd, wmSetIcon, iconSmall, settingsRes.iconSm)
	s.build()
	s.built = true
	s.applyTheme() // colours, title bar, control themes
	s.showPage(pageGeneral)
	s.refresh()
	pSetTimer.Call(hwnd, settingsTimerID, 500, 0)

	pShowWindow.Call(hwnd, swShow)
	pSetForegroundWindow.Call(hwnd)
	settingsHwnd.Store(hwnd)
	log.Println("settings: opened")

	var m msg
	for {
		r, _, _ := pGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(r) <= 0 {
			break
		}
		// Keys for an open app picker list, before the dialog keys below.
		if s.pickerKey(&m) {
			continue
		}
		// Tab, arrow keys, Enter and Esc between the controls.
		if ok, _, _ := pIsDialogMessageW.Call(hwnd, uintptr(unsafe.Pointer(&m))); ok != 0 {
			continue
		}
		pTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		pDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
	}
	settingsHwnd.Store(0)
	holdHotkeys(false) // in case a shortcut box still had the focus
	sw = nil
	log.Println("settings: closed")
}

// settingsWndProc must be created exactly once (syscall.NewCallback slots are never freed).
var settingsWndProc = syscall.NewCallback(func(hwnd, msg, wParam, lParam uintptr) uintptr {
	s := sw
	if s == nil || s.hwnd != hwnd {
		r, _, _ := pDefWindowProcW.Call(hwnd, msg, wParam, lParam)
		return r
	}
	switch msg {
	case wmCommand:
		s.command(int(wParam&0xFFFF), int(wParam>>16&0xFFFF), lParam)
		return 0
	case wmTimer:
		s.refresh()
		return 0
	case wmSettingChange:
		s.applyTheme() // the Windows app mode may have changed; no-op if not
		return 0
	case wmDisplayChange:
		s.fillMonitors()
		return 0
	case wmPaint:
		var ps paintStruct
		dc, _, _ := pBeginPaint.Call(hwnd, uintptr(unsafe.Pointer(&ps)))
		s.paintBuffered(dc)
		pEndPaint.Call(hwnd, uintptr(unsafe.Pointer(&ps)))
		return 0
	case wmEraseBkgnd:
		return 1 // all painted in WM_PAINT
	case wmPrintClient:
		// Themed controls (the combo box) ask for what is behind them.
		s.paint(wParam)
		return 0
	case wmMeasureItem:
		mi := *(**measureItemStruct)(unsafe.Pointer(&lParam))
		mi.ItemHeight = uint32(s.px(40)) // page list
		return 1
	case wmDrawItem:
		s.drawItemBuffered(*(**drawItemStruct)(unsafe.Pointer(&lParam)))
		return 1
	case wmCtlColorStatic, wmCtlColorListBox, wmCtlColorEdit:
		// Text boxes and lists are white inside their frames; the page list
		// is the window grey; a shortcut box that records is tinted.
		bg := colField
		switch {
		case lParam == s.nav:
			bg = colBg
		case lParam != 0 && lParam == s.recordingBox():
			bg = colRecording
		}
		pSetBkColor.Call(wParam, bg.ref())
		pSetTextColor.Call(wParam, colText.ref())
		return brushOf(bg)
	case wmMouseWheel:
		// The text box has the focus, so the wheel comes here; it scrolls
		// an open picker list.
		if s.pick.open != nil {
			s.pickerWheel(wParam)
			return 0
		}
	case wmActivate:
		if wParam&0xFFFF == 0 { // another app came to the front
			s.closePicker()
		}
	case wmMove:
		s.closePicker() // it would be left behind
	case wmClose:
		s.closePicker()
		s.commitAll() // a text box that still has focus
		s.closing = true
		pDestroyWindow.Call(hwnd)
		return 0
	case wmDestroy:
		pPostQuitMessage.Call(0)
		return 0
	}
	r, _, _ := pDefWindowProcW.Call(hwnd, msg, wParam, lParam)
	return r
})

// ---------------------------------------------------------------- layout

// Layout in 96-DPI pixels; px scales to the screen. The look follows the
// Windows 11 Settings app: a page list on the left, the page title, and one
// rounded card per setting with its control on the right.
const (
	clientW = 820
	clientH = 560
	sideW   = 240 // page list side
	pageX   = 256 // left edge of the page
	pageW   = 540 // width of the page
	titleY  = 16
	pageY   = 76 // top of a page's first card
	cardH   = 64
	cardGap = 6
	fieldH  = 32 // text box frame
	ctlH    = 38 // owner-drawn control: 32 visible plus the focus ring margin
	toggleW = 110
	pad     = 16 // inside a card
)

func (s *settingsWin) px(v int) int { return v * settingsRes.dpi / 96 }

func (s *settingsWin) pxRect(x, y, w, h int) rect {
	return rect{Left: int32(s.px(x)), Top: int32(s.px(y)), Right: int32(s.px(x + w)), Bottom: int32(s.px(y + h))}
}

// card is one setting's rounded box, painted by the window. Its title and
// description are painted too; the control sits on its right.
type card struct {
	page, x, y, w, h int
	title, desc      string
	descCol          rgb // 0: colText2
	ctlW             int // width taken by the controls on the right; the text gets the rest
}

// note is text painted on a page outside the cards.
type note struct {
	page, x, y, w, h int
	text             string
}

// frame is the painted Windows 11 border around a text box or list.
type frame struct {
	ctl              uintptr
	page, x, y, w, h int
	list             bool // lists have no bottom line
}

// add creates a child control. page -1 means always visible; otherwise it is
// shown only on that page.
func (s *settingsWin) add(page int, class, text string, style, exStyle uint32, x, y, w, h, id int) uintptr {
	if page < 0 {
		style |= wsVisible
	}
	hInst, _, _ := pGetModuleHandleW.Call(0)
	c, _, _ := pCreateWindowExW.Call(uintptr(exStyle),
		uintptr(unsafe.Pointer(utf16(class))),
		uintptr(unsafe.Pointer(utf16(text))),
		uintptr(wsChild|style), uintptr(s.px(x)), uintptr(s.px(y)), uintptr(s.px(w)), uintptr(s.px(h)),
		s.hwnd, uintptr(id), hInst, 0)
	pSendMessageW.Call(c, wmSetFont, settingsRes.font, 0)
	if page >= 0 {
		s.pages[page] = append(s.pages[page], c)
	}
	return c
}

// addCard adds a full-width card at y on page.
func (s *settingsWin) addCard(page, y, h int, title, desc string) *card {
	c := &card{page: page, x: pageX, y: y, w: pageW, h: h, title: title, desc: desc, ctlW: 110}
	s.cards = append(s.cards, c)
	return c
}

// rightX is the x of a control w wide against the card's right edge, and
// midY the y that centres a control h tall in a one-line card.
func (c *card) rightX(w int) int { return c.x + c.w - pad + 3 - w }
func (c *card) midY(h int) int   { return c.y + (c.h-h)/2 }

func (s *settingsWin) addNote(page, x, y, w, h int, text string) {
	s.notes = append(s.notes, note{page, x, y, w, h, text})
}

// odBtn creates an owner-drawn button; x, y, w, h include a 3-pixel margin
// on each side for the focus ring.
func (s *settingsWin) odBtn(page int, kind int, text string, x, y, w, h, id int, bg *rgb) uintptr {
	c := s.add(page, "BUTTON", text, bsOwnerDraw|wsTabStop|wsGroup, 0, x, y, w, h, id)
	s.od[c] = &odCtl{kind: kind, bg: bg}
	return c
}

func (s *settingsWin) toggle(c *card, id int, on bool) uintptr {
	c.ctlW = toggleW
	h := s.odBtn(c.page, odToggle, c.title, c.rightX(toggleW), c.midY(ctlH), toggleW, ctlH, id, &colCard)
	s.od[h].on = on
	return h
}

func (s *settingsWin) button(page int, kind int, text string, x, y, w, id int, bg *rgb) uintptr {
	return s.odBtn(page, kind, text, x, y, w, ctlH, id, bg)
}

// edit creates a borderless text box inside a painted frame at x, y, w.
func (s *settingsWin) edit(page int, text string, style uint32, x, y, w, id int) uintptr {
	c := s.add(page, "EDIT", text, style|esAutoHScroll|wsTabStop|wsGroup, 0, x+10, y+6, w-20, fieldH-11, id)
	pSendMessageW.Call(c, emSetLimitText, 64, 0)
	s.frames = append(s.frames, frame{c, page, x, y, w, fieldH, false})
	return c
}

// list creates a list box inside a painted frame.
func (s *settingsWin) list(page, x, y, w, h, id int, style uint32) uintptr {
	c := s.add(page, "LISTBOX", "", style|lbsNoIntegralH|wsVScroll|wsTabStop|wsGroup, 0, x+6, y+5, w-12, h-10, id)
	s.frames = append(s.frames, frame{c, page, x, y, w, h, true})
	s.themedCtls = append(s.themedCtls, c)
	return c
}

func (s *settingsWin) build() {
	c := &s.cfg

	// Always there: page list and the Pause button under it. The status card
	// above the list is painted.
	s.nav = s.add(-1, "LISTBOX", "", lbsNotify|lbsNoIntegralH|lbsOwnerFixed|lbsHasStrings|wsTabStop|wsGroup, 0,
		8, 92, sideW-16, len(settingsPages)*40+4, idNav)
	for _, p := range settingsPages {
		pSendMessageW.Call(s.nav, lbAddString, 0, uintptr(unsafe.Pointer(utf16(p))))
	}
	s.sidePause = s.button(-1, odButton, "Pause Duck", 9, clientH-56, sideW-18, idSidePause, &colBg)

	// General
	p, y := pageGeneral, pageY
	next := func(h int) int { r := y; y += h + cardGap; return r }
	k := s.addCard(p, next(cardH), cardH, "Pause Duck", "Stop hiding the taskbar until you resume")
	s.pause = s.toggle(k, idPause, false)
	k = s.addCard(p, next(cardH), cardH, "Keep taskbar hidden", "Hide it whatever is in front, fullscreen or not")
	s.force = s.toggle(k, idForce, false)
	msBox := func(k *card, v, id int) uintptr {
		x := k.rightX(80+36) - 3
		k.ctlW = 120
		s.addNote(p, x+88, k.midY(20), 30, 20, "ms")
		return s.edit(p, strconv.Itoa(v), esNumber, x, k.midY(fieldH), 80, id)
	}
	k = s.addCard(p, next(cardH), cardH, "Wait before hiding", "How long an app must stay fullscreen first")
	s.enter = msBox(k, c.EnterDelayMs, idEnter)
	k = s.addCard(p, next(cardH), cardH, "Wait before showing", "How long after you leave it the taskbar comes back")
	s.leave = msBox(k, c.LeaveDelayMs, idLeave)
	k = s.addCard(p, next(cardH), cardH, "Start with Windows", "Run Duck when you sign in")
	s.autostart = s.toggle(k, idAutostart, autostartEnabled())
	k = s.addCard(p, next(cardH), cardH, "Show the icon in the notification area", "Without it, run duck.exe again to open this window")
	s.tray = s.toggle(k, idTray, c.TrayIcon)

	// Apps and Hide for Apps: cards holding a list, with Remove at the top
	// right and a picker (type a name, or pick a running app from its list)
	// plus Add along the bottom.
	appPicker := func(p int, k *card, rowY, editID, arrowID int) *picker {
		return s.newPicker(p, k.x+pad, rowY, k.w-2*pad-92, editID, arrowID)
	}
	listCard := func(p, y, listH int, title, desc string, items []string, listID, removeID, addID int) (lb uintptr, k *card, rowY int) {
		h := 58 + listH + 10 + fieldH + pad
		k = s.addCard(p, y, h, title, desc)
		s.button(p, odButton, "Remove", k.rightX(96), y+10, 96, removeID, &colCard)
		lb = s.list(p, k.x+pad, y+58, k.w-2*pad, listH, listID, lbsNotify)
		for _, a := range items {
			pSendMessageW.Call(lb, lbAddString, 0, uintptr(unsafe.Pointer(utf16(a))))
		}
		rowY = y + 58 + listH + 10
		s.button(p, odAccent, "Add", k.rightX(86), rowY-3, 86, addID, &colCard)
		return lb, k, rowY
	}
	p = pageApps
	lb, k, rowY := listCard(p, pageY, 92, "Never hide the taskbar for", "These apps never hide it, even when fullscreen",
		c.Ignore, idIgnoreList, idIgnoreRemove, idIgnoreAdd)
	s.ignoreList = lb
	s.ignorePick = appPicker(p, k, rowY, idIgnoreEdit, idIgnoreArrow)
	lb, k, rowY = listCard(p, pageY+k.h+cardGap+6, 92, "Only hide the taskbar for", "If this list has apps, only they hide it",
		c.Whitelist, idWhiteList, idWhiteRemove, idWhiteAdd)
	s.whiteList = lb
	s.whitePick = appPicker(p, k, rowY, idWhiteEdit, idWhiteArrow)

	p = pageAlways
	lb, k, rowY = listCard(p, pageY, 176, "Hide the taskbar for these apps", "Whenever one is in front, whatever the size of its window",
		c.AlwaysHide, idAlwaysList, idAlwaysRemove, idAlwaysAdd)
	s.alwaysList = lb
	s.alwaysPick = appPicker(p, k, rowY, idAlwaysEdit, idAlwaysArrow)
	s.addNote(p, pageX+4, pageY+k.h+12, pageW-8, 40, "Pick a running app from the list, or type a process name such as game.exe. "+
		"Apps on the Apps page's \"Never hide\" list never hide the taskbar, even if they are here.")

	// Shortcuts: boxes that record the keys pressed (shortcutbox.go). The
	// card's description shows hints and problems.
	p, y = pageShortcuts, pageY
	s.hkFocus = -1
	for i := range hotkeySlots {
		k := s.addCard(p, next(cardH), cardH, shortcutLabels[i], "")
		s.hkCard[i] = k
		k.ctlW = 180 + 8 + 86
		s.button(p, odButton, "Clear", k.rightX(86), k.midY(ctlH), 86, idHotkeyClear+i, &colCard)
		s.hkBox[i] = s.shortcutBox(p, i, k.rightX(86)-8-180, k.midY(fieldH), 180, idHotkey+i)
	}
	s.addNote(p, pageX+4, y+6, pageW-8, 40, "Click a box and press the new shortcut. Any key works, with or without "+
		"Ctrl, Alt, Shift or Win. Esc cancels; Backspace or Clear turns the shortcut off.")

	// Monitors
	p, y = pageMonitors, pageY
	k = s.addCard(p, next(cardH), cardH, "Which taskbars to hide", "When an app goes fullscreen")
	segX := k.rightX(150 + 130 + 4)
	k.ctlW = 150 + 130 + 4
	s.perAll = s.button(p, odSegment, "Every monitor", segX, k.midY(ctlH), 130, idPerAll, &colCard)
	s.perOne = s.button(p, odSegment, "The app's monitor only", segX+134, k.midY(ctlH), 150, idPerOne, &colCard)
	s.od[s.perAll].on, s.od[s.perOne].on = !c.PerMonitor, c.PerMonitor
	k = s.addCard(p, next(58+120+pad), 58+120+pad, "Connected monitors", "As Windows names them")
	s.monList = s.list(p, k.x+pad, k.y+58, k.w-2*pad, 120, 0, lbsNoSel)
	s.fillMonitors()

	// Advanced
	p, y = pageAdvanced, pageY
	k = s.addCard(p, next(cardH), cardH, "Hide the taskbar again if Explorer brings it back", "For example after Explorer restarts")
	s.reassert = s.toggle(k, idReassert, c.Reassert)
	k = s.addCard(p, next(cardH), cardH, "Theme", "Colours of this window")
	k.ctlW = 3*86 + 2*4
	for i, label := range [...]string{"System", "Light", "Dark"} {
		s.themeBtn[i] = s.button(p, odSegment, label, k.rightX(k.ctlW)+i*90, k.midY(ctlH), 86, idThemeSystem+i, &colCard)
		s.od[s.themeBtn[i]].on = themes[i] == normTheme(c.Theme)
	}
	k = s.addCard(p, next(cardH), cardH, "Check the front window every", "Lower reacts sooner; at least 50")
	s.poll = msBox(k, c.PollMs, idPoll)
	k = s.addCard(p, next(cardH), cardH, "Settings and log", "config.json and duck.log, next to duck.exe")
	k.ctlW = 110 + 6 + 120
	s.button(p, odButton, "Open log", k.rightX(110), k.midY(ctlH), 110, idOpenLog, &colCard)
	s.button(p, odButton, "Open config", k.rightX(110)-6-120, k.midY(ctlH), 120, idOpenConfig, &colCard)
	k = s.addCard(p, next(cardH), cardH, "Quit Duck", "Any taskbar Duck hid comes back")
	k.ctlW = 200
	s.quit = s.button(p, odButton, quitText(), k.rightX(200), k.midY(ctlH), 200, idQuit, &colCard)
}

// showPage shows page i and hides the others. Drawing is paused while the
// controls are swapped, then the page side is repainted in one pass: without
// that, each control hidden or shown repaints the window on its own and the
// page flickers. The page list is left alone; it repaints its own selection.
// Only while the window is on screen: turning drawing back on also marks a
// hidden window visible, and the first page is set up before it is shown.
func (s *settingsWin) showPage(i int) {
	s.closePicker()
	s.page = i
	visible, _, _ := pIsWindowVisible.Call(s.hwnd)
	if visible != 0 {
		pSendMessageW.Call(s.hwnd, wmSetRedraw, 0, 0)
	}
	for pi, cs := range s.pages {
		cmd := uintptr(swHide)
		if pi == i {
			cmd = swShowNA
		}
		for _, c := range cs {
			pShowWindow.Call(c, cmd)
		}
	}
	pSendMessageW.Call(s.nav, lbSetCurSel, uintptr(i), 0)
	if visible == 0 {
		return // painted in full when it is shown
	}
	pSendMessageW.Call(s.hwnd, wmSetRedraw, 1, 0)
	r := s.pxRect(sideW, 0, clientW-sideW, clientH)
	pRedrawWindow.Call(s.hwnd, uintptr(unsafe.Pointer(&r)), 0, rdwInvalidate|rdwErase|rdwAllChildren|rdwUpdateNow)
}

func (s *settingsWin) fillMonitors() {
	pSendMessageW.Call(s.monList, lbResetContent, 0, 0)
	for _, m := range listMonitors(true) {
		pSendMessageW.Call(s.monList, lbAddString, 0, uintptr(unsafe.Pointer(utf16(m.String()))))
	}
}

// ---------------------------------------------------------------- painting

// statusRect is the status card at the top of the page list.
func (s *settingsWin) statusRect() rect { return s.pxRect(12, 12, sideW-24, 66) }

// paint draws everything that is not a control: background, status card,
// page title, cards with their text, notes and the frames of text boxes and
// lists. Controls draw themselves on top (the window clips its children).
func (s *settingsWin) paint(hdc uintptr) {
	var cr rect
	pGetClientRect.Call(s.hwnd, uintptr(unsafe.Pointer(&cr)))
	fillRect(hdc, cr, colBg)
	f := func(v int) float64 { return float64(s.px(v)) }
	fr := func(x, y, w, h int) (float64, float64, float64, float64) {
		return f(x), f(y), f(x+w) - f(x), f(y+h) - f(y)
	}

	cv := newCanvas(hdc)
	x, y, w, h := fr(12, 12, sideW-24, 66)
	cv.card(x, y, w, h, f(6), colCard, colCardBorder)
	cv.fillEllipse(f(26), f(12+66/2-5), f(10), f(10), s.statusDot)
	for _, k := range s.cards {
		if k.page == s.page {
			x, y, w, h := fr(k.x, k.y, k.w, k.h)
			cv.card(x, y, w, h, f(6), colCard, colCardBorder)
		}
	}
	for _, fm := range s.frames {
		if fm.page != s.page {
			continue
		}
		fill := colField
		if fm.ctl == s.recordingBox() {
			fill = colRecording
		}
		x, y, w, h := fr(fm.x, fm.y, fm.w, fm.h)
		cv.card(x, y, w, h, f(4), fill, colCardBorder)
	}
	cv.close()

	// Bottom line of each text box: accent and thicker while it has focus.
	focus, _, _ := pGetFocus.Call()
	for _, fm := range s.frames {
		if fm.page != s.page || fm.list {
			continue
		}
		line, col := 1, colFieldLine
		if fm.ctl == focus {
			line, col = 2, colAccent
		}
		r := s.pxRect(fm.x+4, fm.y+fm.h-1, fm.w-8, 1)
		r.Top = r.Bottom - int32(s.px(line))
		fillRect(hdc, r, col)
	}

	sr := s.pxRect(44, 21, sideW-68, 22)
	drawText(hdc, s.statusTitle, settingsRes.strong, colText, sr, dtSingleLine|dtEndEllipsis)
	sr = s.pxRect(44, 43, sideW-68, 20)
	drawText(hdc, s.statusSub, settingsRes.small, colText2, sr, dtSingleLine|dtEndEllipsis)

	drawText(hdc, settingsPages[s.page], settingsRes.head, colText, s.pxRect(pageX, titleY, pageW, 44), dtSingleLine|dtVCenter)
	for _, k := range s.cards {
		if k.page != s.page {
			continue
		}
		textW := k.w - 2*pad - k.ctlW - 16 // the right side is the controls'
		if k.h > cardH {
			textW = k.w - 2*pad - 110 // tall cards: only Remove is beside the text
		}
		top := k.y + 12
		if k.h == cardH && k.desc == "" {
			top = k.y + (k.h-20)/2
		} else if k.h == cardH {
			top = k.y + 13
		}
		drawText(hdc, k.title, settingsRes.font, colText, s.pxRect(k.x+pad, top, textW, 20), dtSingleLine|dtEndEllipsis)
		if k.desc != "" {
			col := k.descCol
			if col == 0 {
				col = colText2
			}
			drawText(hdc, k.desc, settingsRes.small, col, s.pxRect(k.x+pad, top+21, textW, 18), dtSingleLine|dtEndEllipsis)
		}
	}
	for _, n := range s.notes {
		if n.page == s.page {
			drawText(hdc, n.text, settingsRes.small, colText2, s.pxRect(n.x, n.y, n.w, n.h), dtWordBreak)
		}
	}
}

// paintBuffered paints into an off-screen bitmap first, so nothing flickers.
func (s *settingsWin) paintBuffered(hdc uintptr) {
	var cr rect
	pGetClientRect.Call(s.hwnd, uintptr(unsafe.Pointer(&cr)))
	mem, _, _ := pCreateCompatibleDC.Call(hdc)
	bmp, _, _ := pCreateCompatibleBitmap.Call(hdc, uintptr(cr.Right), uintptr(cr.Bottom))
	old, _, _ := pSelectObject.Call(mem, bmp)
	s.paint(mem)
	pBitBlt.Call(hdc, 0, 0, uintptr(cr.Right), uintptr(cr.Bottom), mem, 0, 0, srcCopy)
	pSelectObject.Call(mem, old)
	pDeleteObject.Call(bmp)
	pDeleteDC.Call(mem)
}

// invalidateFrame repaints the frame around ctl (its focus line or tint).
func (s *settingsWin) invalidateFrame(ctl uintptr) {
	for _, fm := range s.frames {
		if fm.ctl == ctl {
			r := s.pxRect(fm.x-2, fm.y-2, fm.w+4, fm.h+4)
			pInvalidateRect.Call(s.hwnd, uintptr(unsafe.Pointer(&r)), 0)
		}
	}
}

func (s *settingsWin) invalidateCard(k *card) {
	r := s.pxRect(k.x, k.y, k.w, k.h)
	pInvalidateRect.Call(s.hwnd, uintptr(unsafe.Pointer(&r)), 0)
}

// setOn sets a switch or segment and repaints it if it changed.
func (s *settingsWin) setOn(c uintptr, on bool) {
	if od := s.od[c]; od != nil && od.on != on {
		od.on = on
		pInvalidateRect.Call(c, 0, 0)
	}
}

// refresh shows state that changes outside the window: the status, Pause and
// Keep taskbar hidden (tray menu, hotkeys) and the shortcut hints.
func (s *settingsWin) refresh() {
	if t, sub, dot := statusParts(); t != s.statusTitle || sub != s.statusSub || dot != s.statusDot {
		s.statusTitle, s.statusSub, s.statusDot = t, sub, dot
		r := s.statusRect()
		pInvalidateRect.Call(s.hwnd, uintptr(unsafe.Pointer(&r)), 0)
	}
	s.setOn(s.pause, paused.Load())
	s.setOn(s.force, forceHide.Load())
	side := "Pause Duck"
	if paused.Load() {
		side = "Resume Duck"
	}
	s.setTextOnce(s.sidePause, side)
	s.setTextOnce(s.quit, quitText())
	for i := range hotkeySlots {
		saved := *s.shortcut(i)
		text, col := shortcutHints[i], colText2
		switch {
		case s.hkMsg[i] != "":
			text, col = s.hkMsg[i], colError
		case s.hkFocus == i && s.hkRecording:
			text, col = "Press the new shortcut...", colAccent
		case parseErr(saved) != nil: // a hand-edited config.json
			text, col = "Not valid: "+parseErr(saved).Error(), colError
		}
		if k := s.hkCard[i]; k != nil && (k.desc != text || k.descCol != col) {
			k.desc, k.descCol = text, col
			s.invalidateCard(k)
		}
	}
}

// shortcutHints describe each shortcut on its card, in hotkeySlots order.
var shortcutHints = [len(hotkeySlots)]string{"Pauses or resumes Duck", "Turns Keep taskbar hidden on or off"}

func parseErr(hotkey string) error {
	_, err := parseHotkey(hotkey)
	return err
}

// statusParts describes the state for the status card: a title, a detail
// line and the colour of the dot, from the tray tooltip the main loop keeps
// up to date.
func statusParts() (title, sub string, dot rgb) {
	tip := "idle"
	if p := trayTip.Load(); p != nil {
		tip = strings.TrimPrefix(*p, "Duck - ")
	}
	switch {
	case tip == "paused":
		return "Paused", "Hiding is off until you resume", colWarn
	case tip == "keeping taskbar hidden":
		return "Keeping taskbar hidden", "Whatever is in front", colGood
	case strings.HasPrefix(tip, "taskbar hidden for "):
		return "Taskbar hidden", "for " + strings.TrimPrefix(tip, "taskbar hidden for "), colGood
	case tip == "taskbar hidden":
		return "Taskbar hidden", "", colGood
	}
	return "Watching", "Nothing fullscreen right now", colIdle
}

// ---------------------------------------------------------------- commands

func (s *settingsWin) command(id, code int, ctl uintptr) {
	if s.closing {
		return
	}
	switch {
	case id == idOK: // Enter
		f, _, _ := pGetFocus.Call()
		switch f {
		case s.ignorePick.edit:
			s.addApp(appsIgnore)
		case s.whitePick.edit:
			s.addApp(appsWhite)
		case s.alwaysPick.edit:
			s.addApp(appsAlways)
		default:
			s.commitAll()
		}
	case id == idCancel: // Esc
		pPostMessageW.Call(s.hwnd, wmClose, 0, 0)
	case id == idNav && code == lbnSelChange:
		if i, _, _ := pSendMessageW.Call(s.nav, lbGetCurSel, 0, 0); int(i) >= 0 && int(i) < len(settingsPages) {
			s.showPage(int(i))
		}
	case code == enChange:
		// Typing in a picker shows the running apps that match.
		if p := s.pickerOf(ctl); p != nil && !s.pick.quiet {
			if s.pick.open == p {
				s.filterPicker(true)
				s.placePicker()
			} else if f, _, _ := pGetFocus.Call(); f == ctl && strings.TrimSpace(getText(ctl)) != "" {
				s.openPicker(p, true)
			}
		}
	case code == enSetFocus && id != idNav:
		s.invalidateFrame(ctl)
	case code == enKillFocus:
		s.commitEdit(ctl)
		s.invalidateFrame(ctl)
	case code != bnClicked:
	case id == idIgnoreArrow || id == idWhiteArrow || id == idAlwaysArrow:
		p := s.pickerOf(ctl)
		pSetFocus.Call(p.edit) // the text box keeps the keyboard, not the arrow
		if s.pick.open == p {
			s.closePicker()
		} else {
			s.openPicker(p, false)
		}
	case id == idPause || id == idSidePause:
		togglePause("settings")
		s.refresh()
	case id == idForce:
		toggleForceHide("settings")
		s.refresh()
	case id == idAutostart:
		setAutostart(!s.od[ctl].on)
		s.setOn(ctl, autostartEnabled()) // show what the registry really says
	case id == idTray:
		s.cfg.TrayIcon = !s.cfg.TrayIcon
		s.setOn(ctl, s.cfg.TrayIcon)
		s.save("tray_icon", s.cfg.TrayIcon)
	case id == idReassert:
		s.cfg.Reassert = !s.cfg.Reassert
		s.setOn(ctl, s.cfg.Reassert)
		s.save("reassert", s.cfg.Reassert)
	case id == idPerAll || id == idPerOne:
		v := id == idPerOne
		s.setOn(s.perAll, !v)
		s.setOn(s.perOne, v)
		if v != s.cfg.PerMonitor {
			s.cfg.PerMonitor = v
			s.save("per_monitor", v)
		}
	case id >= idThemeSystem && id <= idThemeDark:
		t := themes[id-idThemeSystem]
		for i, b := range s.themeBtn {
			s.setOn(b, i == id-idThemeSystem)
		}
		if t != normTheme(s.cfg.Theme) {
			s.cfg.Theme = t
			s.save("theme", t)
			s.applyTheme()
		}
	case id == idHotkeyClear || id == idHideHotkeyClear:
		s.setShortcut(id-idHotkeyClear, "")
	case id == idIgnoreAdd:
		s.addApp(appsIgnore)
	case id == idWhiteAdd:
		s.addApp(appsWhite)
	case id == idAlwaysAdd:
		s.addApp(appsAlways)
	case id == idIgnoreRemove:
		s.removeApp(appsIgnore)
	case id == idWhiteRemove:
		s.removeApp(appsWhite)
	case id == idAlwaysRemove:
		s.removeApp(appsAlways)
	case id == idOpenConfig:
		openFile(s.path)
	case id == idOpenLog:
		openFile(filepath.Join(exeDir, logFileName))
	case id == idQuit:
		log.Println("settings: quit")
		pSetEvent.Call(stopEvent)
	}
}

// commitAll saves every text box whose text changed.
func (s *settingsWin) commitAll() {
	for _, c := range []uintptr{s.enter, s.leave, s.poll} {
		s.commitEdit(c)
	}
}

// commitEdit saves the number box c if its text is valid and changed. A bad
// number is put back to the saved value.
func (s *settingsWin) commitEdit(c uintptr) {
	num := func(key string, cur *int, min int) {
		v, err := strconv.Atoi(strings.TrimSpace(getText(c)))
		if err != nil || v < min {
			pMessageBeep.Call(0xFFFFFFFF)
			setText(c, strconv.Itoa(*cur))
			return
		}
		if v != *cur {
			*cur = v
			s.save(key, v)
		}
	}
	switch c {
	case s.enter:
		num("enter_delay_ms", &s.cfg.EnterDelayMs, 0)
	case s.leave:
		num("leave_delay_ms", &s.cfg.LeaveDelayMs, 0)
	case s.poll:
		num("poll_ms", &s.cfg.PollMs, 50)
	}
}

// appName turns typed text into a process name: lower case, with .exe added
// when it is missing.
func appName(text string) string {
	name := strings.ToLower(strings.TrimSpace(text))
	if name != "" && !strings.HasSuffix(name, ".exe") {
		name += ".exe"
	}
	return name
}

// appKind picks one of the app lists in the window.
type appKind int

const (
	appsIgnore appKind = iota
	appsWhite
	appsAlways
)

// appList returns the list box, the text box to add from, the
// saved list and the config key of one app list.
func (s *settingsWin) appList(k appKind) (lb, ed uintptr, list *[]string, key string) {
	switch k {
	case appsWhite:
		return s.whiteList, s.whitePick.edit, &s.cfg.Whitelist, "whitelist"
	case appsAlways:
		return s.alwaysList, s.alwaysPick.edit, &s.cfg.AlwaysHide, "always_hide"
	}
	return s.ignoreList, s.ignorePick.edit, &s.cfg.Ignore, "ignore"
}

func (s *settingsWin) addApp(k appKind) {
	lb, ed, list, key := s.appList(k)
	name := appName(getText(ed))
	if name == "" {
		return
	}
	s.pick.quiet = true
	setText(ed, "")
	s.pick.quiet = false
	if i := slices.Index(*list, name); i >= 0 {
		pSendMessageW.Call(lb, lbSetCurSel, uintptr(i), 0)
		return
	}
	*list = append(*list, name)
	pSendMessageW.Call(lb, lbAddString, 0, uintptr(unsafe.Pointer(utf16(name))))
	s.save(key, *list)
}

func (s *settingsWin) removeApp(k appKind) {
	lb, _, list, key := s.appList(k)
	i, _, _ := pSendMessageW.Call(lb, lbGetCurSel, 0, 0)
	if int(i) < 0 || int(i) >= len(*list) {
		return
	}
	*list = slices.Delete(*list, int(i), int(i)+1)
	pSendMessageW.Call(lb, lbDeleteString, i, 0)
	s.save(key, append([]string{}, *list...)) // never null in the file
}

// save writes one key to config.json and has the main loop reload it now.
func (s *settingsWin) save(key string, v any) {
	if err := saveConfigKeys(s.path, map[string]any{key: v}); err != nil {
		log.Printf("settings: could not save %s: %v", key, err)
		pMessageBoxW.Call(s.hwnd,
			uintptr(unsafe.Pointer(utf16(fmt.Sprintf("Could not save %s to config.json:\n%v\n\nFix or delete config.json and try again.", key, err)))),
			uintptr(unsafe.Pointer(utf16("Duck"))), 0x10 /* MB_ICONERROR */)
		return
	}
	log.Printf("settings: set %s to %v", key, v)
	reloadConfig.Store(true)
	pSetEvent.Call(wakeEv)
}

// ---------------------------------------------------------------- helpers

func setText(c uintptr, text string) {
	pSetWindowTextW.Call(c, uintptr(unsafe.Pointer(utf16(text))))
}

// setTextOnce sets text only when it changed, so refresh does not flicker.
func (s *settingsWin) setTextOnce(c uintptr, text string) {
	if s.texts[c] == text {
		return
	}
	s.texts[c] = text
	setText(c, text)
}

func getText(c uintptr) string {
	n, _, _ := pGetWindowTextLengthW.Call(c)
	buf := make([]uint16, n+1)
	pGetWindowTextW.Call(c, uintptr(unsafe.Pointer(&buf[0])), n+1)
	return syscall.UTF16ToString(buf)
}

// ---------------------------------------------------------------- running apps

var (
	pEnumWindows           = user32.NewProc("EnumWindows")
	pGetWindow             = user32.NewProc("GetWindow")
	pGetWindowLongPtrW     = user32.NewProc("GetWindowLongPtrW")
	pGetCurrentProcessId   = kernel32.NewProc("GetCurrentProcessId")
	pDwmGetWindowAttribute = syscall.NewLazyDLL("dwmapi.dll").NewProc("DwmGetWindowAttribute")
)

const (
	gwOwner        = 4
	gwlExStyle     = -20
	wsExToolWindow = 0x00000080
	dwmwaCloaked   = 14
)

// gwlExStyleArg is gwlExStyle as a variable: a negative constant cannot be
// converted to uintptr, a variable can (it wraps, as Win32 expects).
var gwlExStyleArg = gwlExStyle

// The EnumWindows callback is created once (callback slots are never freed)
// and appends to appWindows, which runningApps guards with appWindowsMu.
var (
	appWindowsMu sync.Mutex
	appWindows   []uintptr
)

var enumAppWindowsCb = syscall.NewCallback(func(h, lparam uintptr) uintptr {
	appWindows = append(appWindows, h)
	return 1 // keep enumerating
})

// runningApps returns the process names of apps with a window you could
// switch to (visible, not owned, not a tool window, not cloaked), sorted and
// without duplicates. Duck itself, Explorer and shell UI are left out.
func runningApps() []string {
	appWindowsMu.Lock()
	appWindows = nil
	pEnumWindows.Call(enumAppWindowsCb, 0)
	hs := appWindows
	appWindows = nil
	appWindowsMu.Unlock()

	self, _, _ := pGetCurrentProcessId.Call()
	seen := map[string]bool{}
	var names []string
	for _, h := range hs {
		if v, _, _ := pIsWindowVisible.Call(h); v == 0 {
			continue
		}
		if owner, _, _ := pGetWindow.Call(h, gwOwner); owner != 0 {
			continue
		}
		ex, _, _ := pGetWindowLongPtrW.Call(h, uintptr(gwlExStyleArg))
		if ex&wsExToolWindow != 0 {
			continue
		}
		var cloaked uint32
		if r, _, _ := pDwmGetWindowAttribute.Call(h, dwmwaCloaked, uintptr(unsafe.Pointer(&cloaked)), 4); r == 0 && cloaked != 0 {
			continue // e.g. suspended Store apps
		}
		var pid uint32
		pGetWindowThreadProcessID.Call(h, uintptr(unsafe.Pointer(&pid)))
		if uintptr(pid) == self {
			continue
		}
		name := processName(h)
		if name == "" || name == "explorer.exe" || shellUIProcs[name] || seen[name] {
			continue
		}
		seen[name] = true
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}
