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
	"unicode"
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
	cbsDropDown       = 0x0002 // a text box with a list: pick or type
	cbsAutoHScroll    = 0x0040
	cbsSort           = 0x0100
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
	cbAddString        = 0x0143
	cbResetContent     = 0x014B
	cbnDropDown        = 7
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
	idPerAll
	idPerOne
	idReassert
	idPoll
	idOpenConfig
	idOpenLog
	idQuit
	idAlwaysList
	idAlwaysCombo
	idAlwaysAdd
	idAlwaysRemove
)

// The pages, in the order of the list on the left.
var settingsPages = [...]string{"General", "Apps", "Hide for Apps", "Shortcuts", "Monitors", "Advanced", "About"}

const (
	pageGeneral = iota
	pageApps
	pageAlways
	pageShortcuts
	pageMonitors
	pageAdvanced
	pageAbout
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
		actCtx           uintptr // 0 if visual styles are unavailable
		dpi              int
		font, bold, head uintptr
		iconBig, iconSm  uintptr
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
	errs    map[uintptr]bool              // labels drawn in red

	status, title, nav                      uintptr
	pause, force, enter, leave              uintptr
	autostart, tray                         uintptr
	ignoreList, ignoreEdit                  uintptr
	whiteList, whiteEdit                    uintptr
	alwaysList, alwaysCombo                 uintptr
	hotkeyEdit, hideHotkeyEdit              uintptr
	hotkeyNote, hideHotkeyNote              uintptr
	hotkeyErr                               [2]string // parse error of the text typed in each shortcut box
	perAll, perOne, monList, reassert, poll uintptr
	quit                                    uintptr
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
	font := func(pt, weight int) uintptr {
		f, _, _ := pCreateFontW.Call(uintptr(-int32(pt*r.dpi/72)), 0, 0, 0, uintptr(weight),
			0, 0, 0, 1 /* DEFAULT_CHARSET */, 0, 0, 5 /* CLEARTYPE_QUALITY */, 0,
			uintptr(unsafe.Pointer(utf16("Segoe UI"))))
		return f
	}
	r.font, r.bold, r.head = font(9, 400), font(9, 600), font(15, 600)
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
		HbrBackground: colorWindow + 1,
		LpszClassName: utf16(settingsClassName),
	}
	wc.CbSize = uint32(unsafe.Sizeof(wc))
	pRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))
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
	s := &settingsWin{path: path, cfg: cfg, texts: map[uintptr]string{}, errs: map[uintptr]bool{}}
	sw = s

	const clientW, clientH = 720, 470
	style := uintptr(wsOverlapped | wsCaption | wsSysMenu | wsMinimizeBox)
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
		// Tab, arrow keys, Enter and Esc between the controls.
		if ok, _, _ := pIsDialogMessageW.Call(hwnd, uintptr(unsafe.Pointer(&m))); ok != 0 {
			continue
		}
		pTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		pDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
	}
	settingsHwnd.Store(0)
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
	case wmDisplayChange:
		s.fillMonitors()
		return 0
	case wmPaint:
		// The page list side is grey, like the mockup's sidebar.
		var ps paintStruct
		dc, _, _ := pBeginPaint.Call(hwnd, uintptr(unsafe.Pointer(&ps)))
		side := rect{Right: int32(s.px(sideW)), Bottom: int32(s.px(2000))}
		brush, _, _ := pGetSysColorBrush.Call(colorBtnFace)
		pFillRect.Call(dc, uintptr(unsafe.Pointer(&side)), brush)
		pEndPaint.Call(hwnd, uintptr(unsafe.Pointer(&ps)))
		return 0
	case wmCtlColorStatic, wmCtlColorListBox, wmCtlColorEdit:
		bg := uintptr(colorWindow)
		if lParam == s.status || lParam == s.nav {
			bg = colorBtnFace
		}
		c, _, _ := pGetSysColor.Call(bg)
		pSetBkColor.Call(wParam, c)
		if s.errs[lParam] {
			pSetTextColor.Call(wParam, errTextColor)
		}
		brush, _, _ := pGetSysColorBrush.Call(bg)
		return brush
	case wmClose:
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

// Layout in 96-DPI pixels; px scales to the screen.
const (
	sideW  = 200 // grey page list side
	pageX  = 224 // left edge of the page
	pageW  = 472 // width of the page
	pageY  = 64  // top of a page's first control
	rowH   = 26
	editW  = 64
	labelW = 150
)

func (s *settingsWin) px(v int) int { return v * settingsRes.dpi / 96 }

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

func (s *settingsWin) label(page int, text string, x, y, w, h int) uintptr {
	return s.add(page, "STATIC", text, ssNoPrefix, 0, x, y, w, h, 0)
}

func (s *settingsWin) check(page int, text string, x, y, w, id int, on bool, auto bool) uintptr {
	style := uint32(bsCheckBox)
	if auto {
		style = bsAutoCheckBox
	}
	c := s.add(page, "BUTTON", text, style|wsTabStop|wsGroup, 0, x, y, w, 22, id)
	setCheck(c, on)
	return c
}

func (s *settingsWin) button(page int, text string, x, y, w, id int) uintptr {
	return s.add(page, "BUTTON", text, wsTabStop|wsGroup, 0, x, y, w, 28, id)
}

func (s *settingsWin) edit(page int, text string, style uint32, x, y, w, id int) uintptr {
	c := s.add(page, "EDIT", text, style|esAutoHScroll|wsTabStop|wsGroup, wsExClientEdge, x, y, w, 24, id)
	pSendMessageW.Call(c, emSetLimitText, 64, 0)
	return c
}

func (s *settingsWin) group(page int, text string, x, y, w, h int) {
	s.add(page, "BUTTON", text, bsGroupBox, 0, x, y, w, h, 0)
}

func (s *settingsWin) build() {
	c := &s.cfg

	// Always visible: state, page list, page title.
	s.status = s.label(-1, "", 16, 16, sideW-32, 40)
	pSendMessageW.Call(s.status, wmSetFont, settingsRes.bold, 0)
	s.nav = s.add(-1, "LISTBOX", "", lbsNotify|lbsNoIntegralH|wsTabStop|wsGroup, 0, 8, 68, sideW-16, 220, idNav)
	for _, p := range settingsPages {
		pSendMessageW.Call(s.nav, lbAddString, 0, uintptr(unsafe.Pointer(utf16(p))))
	}
	s.title = s.label(-1, "", pageX, 14, pageW, 36)
	pSendMessageW.Call(s.title, wmSetFont, settingsRes.head, 0)

	// General
	p, y := pageGeneral, pageY
	s.pause = s.check(p, "Pause Duck", pageX, y, pageW, idPause, false, false)
	s.force = s.check(p, "Keep taskbar hidden, whatever is in front", pageX, y+rowH, pageW, idForce, false, false)
	y += 2*rowH + 14
	s.group(p, "Delays", pageX, y, pageW, 92)
	s.label(p, "Wait before hiding:", pageX+16, y+28, labelW, 20)
	s.enter = s.edit(p, strconv.Itoa(c.EnterDelayMs), esNumber, pageX+16+labelW, y+24, editW, idEnter)
	s.label(p, "ms", pageX+24+labelW+editW, y+28, 40, 20)
	s.label(p, "Wait before showing:", pageX+16, y+60, labelW, 20)
	s.leave = s.edit(p, strconv.Itoa(c.LeaveDelayMs), esNumber, pageX+16+labelW, y+56, editW, idLeave)
	s.label(p, "ms", pageX+24+labelW+editW, y+60, 40, 20)
	y += 92 + 14
	s.group(p, "Startup", pageX, y, pageW, 112)
	s.autostart = s.check(p, "Start with Windows", pageX+16, y+24, pageW-32, idAutostart, autostartEnabled(), true)
	s.tray = s.check(p, "Show the icon in the notification area", pageX+16, y+24+rowH, pageW-32, idTray, c.TrayIcon, true)
	s.label(p, "Without the icon, run duck.exe again to open this window.", pageX+34, y+24+2*rowH, pageW-50, 20)

	// Apps: two lists side by side.
	p, y = pageApps, pageY
	colW := (pageW - 16) / 2
	type col struct {
		x                     int
		text                  string
		list                  []string
		listID, editID, addID int
		removeID              int
		lb, ed                *uintptr
	}
	for _, k := range []col{
		{pageX, "Never hide the taskbar for:", c.Ignore, idIgnoreList, idIgnoreEdit, idIgnoreAdd, idIgnoreRemove, &s.ignoreList, &s.ignoreEdit},
		{pageX + colW + 16, "Only hide it for (empty: any fullscreen app):", c.Whitelist, idWhiteList, idWhiteEdit, idWhiteAdd, idWhiteRemove, &s.whiteList, &s.whiteEdit},
	} {
		s.label(p, k.text, k.x, y, colW, 36)
		*k.lb = s.add(p, "LISTBOX", "", lbsNotify|lbsNoIntegralH|wsVScroll|wsTabStop|wsGroup, wsExClientEdge, k.x, y+40, colW, 170, k.listID)
		for _, a := range k.list {
			pSendMessageW.Call(*k.lb, lbAddString, 0, uintptr(unsafe.Pointer(utf16(a))))
		}
		*k.ed = s.edit(p, "", esLowercase, k.x, y+218, colW-80, k.editID)
		s.button(p, "Add", k.x+colW-72, y+216, 72, k.addID)
		s.button(p, "Remove", k.x, y+250, 90, k.removeID)
	}
	s.label(p, "Type a process name such as game.exe (Task Manager shows it under Details) and press Enter or Add.",
		pageX, y+292, pageW, 40)

	// Hide for Apps
	p, y = pageAlways, pageY
	s.label(p, "Hide the taskbar whenever one of these apps is in front, whatever the size of its window:", pageX, y, pageW, 36)
	s.alwaysList = s.add(p, "LISTBOX", "", lbsNotify|lbsNoIntegralH|wsVScroll|wsTabStop|wsGroup, wsExClientEdge, pageX, y+40, pageW, 150, idAlwaysList)
	for _, a := range c.AlwaysHide {
		pSendMessageW.Call(s.alwaysList, lbAddString, 0, uintptr(unsafe.Pointer(utf16(a))))
	}
	s.button(p, "Remove", pageX, y+198, 90, idAlwaysRemove)
	s.label(p, "Pick a running app, or type a process name such as game.exe:", pageX, y+244, pageW, 20)
	s.alwaysCombo = s.add(p, "COMBOBOX", "", cbsDropDown|cbsAutoHScroll|cbsSort|wsVScroll|wsTabStop|wsGroup, 0, pageX, y+268, pageW-80, 240, idAlwaysCombo)
	s.button(p, "Add", pageX+pageW-72, y+267, 72, idAlwaysAdd)
	s.label(p, "An app on the Apps page's \"Never hide\" list never hides the taskbar, even if it is here.", pageX, y+306, pageW, 40)

	// Shortcuts
	p, y = pageShortcuts, pageY
	s.label(p, "Pause / Resume:", pageX, y+4, labelW, 20)
	s.hotkeyEdit = s.edit(p, c.Hotkey, esLowercase, pageX+labelW, y, 160, idHotkey)
	s.hotkeyNote = s.label(p, "", pageX+labelW, y+28, pageW-labelW, 20)
	y += 64
	s.label(p, "Keep taskbar hidden:", pageX, y+4, labelW, 20)
	s.hideHotkeyEdit = s.edit(p, c.HideHotkey, esLowercase, pageX+labelW, y, 160, idHideHotkey)
	s.hideHotkeyNote = s.label(p, "", pageX+labelW, y+28, pageW-labelW, 20)
	y += 72
	s.label(p, "Type Ctrl, Alt, Shift or Win with a letter, a digit or F1-F24, joined by +, for example ctrl+alt+h. "+
		"An F key also works on its own. Leave the box empty to turn the shortcut off.", pageX, y, pageW, 60)

	// Monitors
	p, y = pageMonitors, pageY
	s.label(p, "When an app goes fullscreen:", pageX, y, pageW, 20)
	s.perAll = s.add(p, "BUTTON", "Hide the taskbar on every monitor", bsAutoRadioButton|wsTabStop|wsGroup, 0, pageX+8, y+24, pageW-8, 22, idPerAll)
	s.perOne = s.add(p, "BUTTON", "Hide only the taskbar on the app's monitor", bsAutoRadioButton, 0, pageX+8, y+24+rowH, pageW-8, 22, idPerOne)
	setCheck(s.perAll, !c.PerMonitor)
	setCheck(s.perOne, c.PerMonitor)
	y += 24 + 2*rowH + 18
	s.label(p, "Connected monitors:", pageX, y, pageW, 20)
	s.monList = s.add(p, "LISTBOX", "", lbsNoSel|lbsNoIntegralH|wsVScroll|wsGroup, wsExClientEdge, pageX, y+24, pageW, 120, 0)
	s.fillMonitors()

	// Advanced
	p, y = pageAdvanced, pageY
	s.reassert = s.check(p, "Hide the taskbar again if Explorer brings it back", pageX, y, pageW, idReassert, c.Reassert, true)
	y += rowH + 10
	s.label(p, "Check the front window every", pageX, y+4, 190, 20)
	s.poll = s.edit(p, strconv.Itoa(c.PollMs), esNumber, pageX+190, y, editW, idPoll)
	s.label(p, "ms (at least 50)", pageX+198+editW, y+4, 140, 20)
	y += 48
	s.group(p, "Files", pageX, y, pageW, 64)
	s.button(p, "Open config.json", pageX+16, y+24, 140, idOpenConfig)
	s.button(p, "Open duck.log", pageX+164, y+24, 140, idOpenLog)
	y += 64 + 14
	s.group(p, "Quit", pageX, y, pageW, 64)
	s.quit = s.button(p, quitText(), pageX+16, y+24, 180, idQuit)

	// About
	p, y = pageAbout, pageY
	s.label(p, "Duck "+versionString(), pageX, y, pageW, 20)
	s.label(p, "Hides the taskbar while a fullscreen or borderless app is in front, and brings it back when you leave.",
		pageX, y+28, pageW, 40)
	s.label(p, "Settings, log and state are kept next to the exe:\n"+exeDir, pageX, y+80, pageW, 40)
}

// showPage shows page i and hides the others.
func (s *settingsWin) showPage(i int) {
	s.page = i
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
	setText(s.title, settingsPages[i])
}

func (s *settingsWin) fillMonitors() {
	pSendMessageW.Call(s.monList, lbResetContent, 0, 0)
	for _, m := range listMonitors(true) {
		pSendMessageW.Call(s.monList, lbAddString, 0, uintptr(unsafe.Pointer(utf16(m.String()))))
	}
}

// refresh shows state that changes outside the window: the status, Pause and
// Keep taskbar hidden (tray menu, hotkeys) and whether the shortcuts registered.
func (s *settingsWin) refresh() {
	s.setTextOnce(s.status, statusText())
	setCheck(s.pause, paused.Load())
	setCheck(s.force, forceHide.Load())
	s.setTextOnce(s.quit, quitText())
	for i, sl := range hotkeySlots {
		note, saved := []uintptr{s.hotkeyNote, s.hideHotkeyNote}[i], []string{s.cfg.Hotkey, s.cfg.HideHotkey}[i]
		text, isErr := "", false
		switch {
		case s.hotkeyErr[i] != "":
			text, isErr = s.hotkeyErr[i], true
		case strings.TrimSpace(saved) == "":
			text = "Off"
		case parseErr(saved) != nil:
			text, isErr = "Not valid: "+parseErr(saved).Error(), true
		case sl.active.Load() != nil:
			text = "Active: " + *sl.active.Load()
		default:
			text, isErr = "Not active: another app (or the other shortcut) uses it", true
		}
		if s.errs[note] != isErr {
			s.errs[note] = isErr
			s.texts[note] = "" // repaint in the new colour
		}
		s.setTextOnce(note, text)
	}
}

func parseErr(hotkey string) error {
	_, err := parseHotkey(hotkey)
	return err
}

// statusText describes the state for the top of the page list, from the
// tray tooltip the main loop keeps up to date.
func statusText() string {
	tip := "idle"
	if p := trayTip.Load(); p != nil {
		tip = strings.TrimPrefix(*p, "Duck - ")
	}
	if tip == "idle" || tip == "Duck" {
		return "Watching for fullscreen apps"
	}
	r := []rune(tip)
	r[0] = unicode.ToUpper(r[0])
	return string(r)
}

// ---------------------------------------------------------------- commands

func (s *settingsWin) command(id, code int, ctl uintptr) {
	if s.closing {
		return
	}
	switch {
	case id == idOK: // Enter
		f, _, _ := pGetFocus.Call()
		parent, _, _ := pGetParent.Call(f) // the edit inside the combo box has the focus
		switch {
		case f == s.ignoreEdit:
			s.addApp(appsIgnore)
		case f == s.whiteEdit:
			s.addApp(appsWhite)
		case parent == s.alwaysCombo:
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
	case id == idAlwaysCombo && code == cbnDropDown:
		s.fillRunningApps()
	case code == enKillFocus:
		s.commitEdit(ctl)
	case code != bnClicked:
	case id == idPause:
		togglePause("settings")
		s.refresh()
	case id == idForce:
		toggleForceHide("settings")
		s.refresh()
	case id == idAutostart:
		setAutostart(getCheck(ctl))
		setCheck(ctl, autostartEnabled()) // show what the registry really says
	case id == idTray:
		s.cfg.TrayIcon = getCheck(ctl)
		s.save("tray_icon", s.cfg.TrayIcon)
	case id == idReassert:
		s.cfg.Reassert = getCheck(ctl)
		s.save("reassert", s.cfg.Reassert)
	case id == idPerAll || id == idPerOne:
		if v := id == idPerOne; v != s.cfg.PerMonitor {
			s.cfg.PerMonitor = v
			s.save("per_monitor", v)
		}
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
	for _, c := range []uintptr{s.enter, s.leave, s.poll, s.hotkeyEdit, s.hideHotkeyEdit} {
		s.commitEdit(c)
	}
}

// commitEdit saves the text box c if its text is valid and changed. A bad
// number is put back to the saved value; a bad shortcut stays so it can be
// fixed, with the problem shown under it.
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
	hk := func(i int, key string, cur *string) {
		text := strings.TrimSpace(getText(c))
		if _, err := parseHotkey(text); err != nil {
			s.hotkeyErr[i] = "Not valid: " + err.Error()
			s.refresh()
			return
		}
		s.hotkeyErr[i] = ""
		if text != *cur {
			*cur = text
			s.save(key, text)
		}
		s.refresh()
	}
	switch c {
	case s.enter:
		num("enter_delay_ms", &s.cfg.EnterDelayMs, 0)
	case s.leave:
		num("leave_delay_ms", &s.cfg.LeaveDelayMs, 0)
	case s.poll:
		num("poll_ms", &s.cfg.PollMs, 50)
	case s.hotkeyEdit:
		hk(0, "hotkey", &s.cfg.Hotkey)
	case s.hideHotkeyEdit:
		hk(1, "hide_hotkey", &s.cfg.HideHotkey)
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

// appList returns the list box, the text box (or combo box) to add from, the
// saved list and the config key of one app list.
func (s *settingsWin) appList(k appKind) (lb, ed uintptr, list *[]string, key string) {
	switch k {
	case appsWhite:
		return s.whiteList, s.whiteEdit, &s.cfg.Whitelist, "whitelist"
	case appsAlways:
		return s.alwaysList, s.alwaysCombo, &s.cfg.AlwaysHide, "always_hide"
	}
	return s.ignoreList, s.ignoreEdit, &s.cfg.Ignore, "ignore"
}

// fillRunningApps puts the apps that have a window open into the Hide for Apps
// combo box. It runs each time the list drops down, so it is never stale.
func (s *settingsWin) fillRunningApps() {
	pSendMessageW.Call(s.alwaysCombo, cbResetContent, 0, 0)
	for _, a := range runningApps() {
		pSendMessageW.Call(s.alwaysCombo, cbAddString, 0, uintptr(unsafe.Pointer(utf16(a))))
	}
}

func (s *settingsWin) addApp(k appKind) {
	lb, ed, list, key := s.appList(k)
	name := appName(getText(ed))
	if name == "" {
		return
	}
	setText(ed, "")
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

func setCheck(c uintptr, on bool) {
	v := uintptr(0)
	if on {
		v = 1
	}
	if cur, _, _ := pSendMessageW.Call(c, bmGetCheck, 0, 0); cur != v {
		pSendMessageW.Call(c, bmSetCheck, v, 0)
	}
}

func getCheck(c uintptr) bool {
	v, _, _ := pSendMessageW.Call(c, bmGetCheck, 0, 0)
	return v == 1
}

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
