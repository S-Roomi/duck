//go:build windows

package main

import (
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"unsafe"
)

var (
	shell32 = syscall.NewLazyDLL("shell32.dll")
	gdi32   = syscall.NewLazyDLL("gdi32.dll")

	pShellNotifyIconW       = shell32.NewProc("Shell_NotifyIconW")
	pShellExecuteW          = shell32.NewProc("ShellExecuteW")
	pRegisterClassExW       = user32.NewProc("RegisterClassExW")
	pCreateWindowExW        = user32.NewProc("CreateWindowExW")
	pDefWindowProcW         = user32.NewProc("DefWindowProcW")
	pDestroyWindow          = user32.NewProc("DestroyWindow")
	pPostQuitMessage        = user32.NewProc("PostQuitMessage")
	pPostMessageW           = user32.NewProc("PostMessageW")
	pDispatchMessageW       = user32.NewProc("DispatchMessageW")
	pRegisterWindowMessageW = user32.NewProc("RegisterWindowMessageW")
	pCreatePopupMenu        = user32.NewProc("CreatePopupMenu")
	pAppendMenuW            = user32.NewProc("AppendMenuW")
	pTrackPopupMenu         = user32.NewProc("TrackPopupMenu")
	pDestroyMenu            = user32.NewProc("DestroyMenu")
	pSetMenuDefaultItem     = user32.NewProc("SetMenuDefaultItem")
	pSetForegroundWindow    = user32.NewProc("SetForegroundWindow")
	pGetCursorPos           = user32.NewProc("GetCursorPos")
	pGetSystemMetrics       = user32.NewProc("GetSystemMetrics")
	pCreateIconIndirect     = user32.NewProc("CreateIconIndirect")
	pDestroyIcon            = user32.NewProc("DestroyIcon")
	pCreateDIBSection       = gdi32.NewProc("CreateDIBSection")
	pCreateBitmap           = gdi32.NewProc("CreateBitmap")
	pDeleteObject           = gdi32.NewProc("DeleteObject")
	pGetModuleHandleW       = kernel32.NewProc("GetModuleHandleW")
)

const (
	wmNull       = 0x0000
	wmDestroy    = 0x0002
	wmClose      = 0x0010
	wmLButtonUp  = 0x0202
	wmRButtonUp  = 0x0205
	wmApp        = 0x8000
	wmTrayNotify = wmApp + 1
	// Posted to the tray window by a second Duck launch (another process), so
	// it must not carry pointers.
	wmShowRunning = wmApp + 3
	// Posted to the tray window by the main loop when the tooltip text changes.
	wmTrayUpdate = wmApp + 4

	nimAdd     = 0
	nimModify  = 1
	nimDelete  = 2
	nifMessage = 0x1
	nifIcon    = 0x2
	nifTip     = 0x4
	nifInfo    = 0x10
	niifInfo   = 0x1 // "information" icon in the balloon

	mfString    = 0x0000
	mfGrayed    = 0x0001
	mfChecked   = 0x0008
	mfSeparator = 0x0800

	tpmRightButton = 0x0002
	tpmNoNotify    = 0x0080
	tpmReturnCmd   = 0x0100

	smCxSmIcon   = 49
	smCySmIcon   = 50
	swShowNormal = 1

	trayIconID = 1
)

// Menu command IDs.
const (
	cmdAutostart = iota + 1
	cmdOpenConfig
	cmdOpenLog
	cmdQuit
	cmdPause
	cmdIgnoreLast
	cmdForceHide
	cmdSettings
)

type wndClassEx struct {
	CbSize        uint32
	Style         uint32
	LpfnWndProc   uintptr
	CbClsExtra    int32
	CbWndExtra    int32
	HInstance     uintptr
	HIcon         uintptr
	HCursor       uintptr
	HbrBackground uintptr
	LpszMenuName  *uint16
	LpszClassName *uint16
	HIconSm       uintptr
}

type notifyIconData struct {
	CbSize           uint32
	HWnd             uintptr
	UID              uint32
	UFlags           uint32
	UCallbackMessage uint32
	HIcon            uintptr
	SzTip            [128]uint16
	DwState          uint32
	DwStateMask      uint32
	SzInfo           [256]uint16
	UVersion         uint32
	SzInfoTitle      [64]uint16
	DwInfoFlags      uint32
	GuidItem         [16]byte
	HBalloonIcon     uintptr
}

type bitmapInfoHeader struct {
	BiSize          uint32
	BiWidth         int32
	BiHeight        int32
	BiPlanes        uint16
	BiBitCount      uint16
	BiCompression   uint32
	BiSizeImage     uint32
	BiXPelsPerMeter int32
	BiYPelsPerMeter int32
	BiClrUsed       uint32
	BiClrImportant  uint32
}

type iconInfo struct {
	FIcon    int32
	XHotspot uint32
	YHotspot uint32
	HbmMask  uintptr
	HbmColor uintptr
}

// Tray state. Only the tray thread touches trayHwnd and trayIcon, except
// that the main loop reads trayHwnd between startTray and its stop func
// (which also start and stop the tray thread, so the accesses do not overlap).
var (
	trayHwnd          uintptr
	trayIcon          uintptr
	trayStopEv        uintptr
	taskbarCreatedMsg uintptr
	duckHiding        atomic.Bool            // some taskbar is hidden by Duck right now; written by the main loop
	paused            atomic.Bool            // set by the "Pause" menu item; read by the main loop
	forceHide         atomic.Bool            // set by "Keep taskbar hidden" / hide_hotkey: hide whatever is in front
	reloadConfig      atomic.Bool            // set after the tray edits config.json; the main loop reloads at once
	lastFullscreen    atomic.Pointer[string] // process name of the last fullscreen app; written by the main loop
	trayTip           atomic.Pointer[string] // tooltip text showing the current state; written by the main loop
	trayClassName     = "Duck.TrayWindow"
)

// trayWndProc must be created exactly once (syscall.NewCallback slots are never freed).
var trayWndProc = syscall.NewCallback(func(hwnd, msg, wParam, lParam uintptr) uintptr {
	switch msg {
	case wmTrayNotify:
		switch lParam {
		case wmLButtonUp:
			openSettings()
		case wmRButtonUp:
			showTrayMenu(hwnd)
		}
		return 0
	case wmShowRunning:
		showRunningBalloon()
		return 0
	case wmTrayUpdate:
		updateTrayTip()
		return 0
	case wmClose:
		removeTrayIcon()
		pDestroyWindow.Call(hwnd)
		return 0
	case wmDestroy:
		pPostQuitMessage.Call(0)
		return 0
	}
	// Explorer restarted: the old icon is gone, add it again.
	if taskbarCreatedMsg != 0 && msg == taskbarCreatedMsg {
		addTrayIcon()
		return 0
	}
	r, _, _ := pDefWindowProcW.Call(hwnd, msg, wParam, lParam)
	return r
})

// startTray creates the notification-area icon on its own OS-locked thread
// with a message loop. Choosing Quit sets stopEv. It returns a func that
// removes the icon and ends the thread, and ok=false if the icon could not
// be created (the watcher keeps running without it). The main loop calls it
// again when tray_icon is turned back on in config.json.
func startTray(stopEv uintptr) (stop func(), ok bool) {
	trayStopEv = stopEv
	ready := make(chan bool, 1)
	done := make(chan struct{})
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		defer close(done)

		hInst, _, _ := pGetModuleHandleW.Call(0)
		wc := wndClassEx{
			LpfnWndProc:   trayWndProc,
			HInstance:     hInst,
			LpszClassName: utf16(trayClassName),
		}
		wc.CbSize = uint32(unsafe.Sizeof(wc))
		// Fails harmlessly when the tray is started again after tray_icon was
		// turned off and on: the class from the first start is still registered.
		pRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))

		// A plain hidden top-level window (not message-only), because the popup
		// menu needs a window that can become the foreground window.
		hwnd, _, _ := pCreateWindowExW.Call(0,
			uintptr(unsafe.Pointer(utf16(trayClassName))),
			uintptr(unsafe.Pointer(utf16("Duck"))),
			0, 0, 0, 0, 0, 0, 0, hInst, 0)
		if hwnd == 0 {
			ready <- false
			return
		}
		trayHwnd = hwnd
		taskbarCreatedMsg, _, _ = pRegisterWindowMessageW.Call(uintptr(unsafe.Pointer(utf16("TaskbarCreated"))))
		trayIcon = makeTrayIcon()
		if !addTrayIcon() {
			// Explorer may not be up yet; TaskbarCreated will add it later.
			log.Println("tray: could not add icon yet, will retry when the taskbar appears")
		}
		ready <- true

		var m msg
		for {
			r, _, _ := pGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
			if int32(r) <= 0 {
				break
			}
			pDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
		}
		if trayIcon != 0 {
			pDestroyIcon.Call(trayIcon)
		}
		// Reset for a later startTray (tray_icon turned on again).
		trayIcon, trayHwnd = 0, 0
	}()
	if !<-ready {
		<-done
		return func() {}, false
	}
	return func() {
		pPostMessageW.Call(trayHwnd, wmClose, 0, 0)
		<-done
	}, true
}

func trayData() notifyIconData {
	var nid notifyIconData
	nid.CbSize = uint32(unsafe.Sizeof(nid))
	nid.HWnd = trayHwnd
	nid.UID = trayIconID
	return nid
}

func addTrayIcon() bool {
	nid := trayData()
	nid.UFlags = nifMessage | nifIcon | nifTip
	nid.UCallbackMessage = wmTrayNotify
	nid.HIcon = trayIcon
	setTipText(&nid)
	r, _, _ := pShellNotifyIconW.Call(nimAdd, uintptr(unsafe.Pointer(&nid)))
	if r == 0 {
		// Already present (e.g. TaskbarCreated sent without a real restart): update it.
		r, _, _ = pShellNotifyIconW.Call(nimModify, uintptr(unsafe.Pointer(&nid)))
	}
	return r != 0
}

// setTipText copies the current tooltip into nid and sets nifTip.
func setTipText(nid *notifyIconData) {
	text := "Duck"
	if p := trayTip.Load(); p != nil {
		text = *p
	}
	tip, _ := syscall.UTF16FromString(text)
	copy(nid.SzTip[:len(nid.SzTip)-1], tip) // longer text is cut off, keeping the final 0
	nid.UFlags |= nifTip
}

// updateTrayTip shows the current tooltip on the icon. Runs on the tray thread.
func updateTrayTip() {
	nid := trayData()
	setTipText(&nid)
	pShellNotifyIconW.Call(nimModify, uintptr(unsafe.Pointer(&nid)))
}

// setTrayTip is called by the main loop with the tooltip for the current
// state. It asks the tray thread to update the icon only when the text
// changed, so calling it every tick is cheap.
func setTrayTip(text string) {
	if p := trayTip.Load(); p != nil && *p == text {
		return
	}
	trayTip.Store(&text)
	if trayHwnd != 0 {
		pPostMessageW.Call(trayHwnd, wmTrayUpdate, 0, 0)
	}
}

// tipText describes what Duck is doing, for the tray tooltip. "idle" means
// running with the taskbar visible.
func tipText(isPaused, isForced, hidden bool, hiddenFor string) string {
	switch {
	case isPaused:
		return "Duck - paused"
	case isForced:
		return "Duck - keeping taskbar hidden"
	case hidden && hiddenFor != "":
		return "Duck - taskbar hidden for " + hiddenFor
	case hidden:
		return "Duck - taskbar hidden"
	default:
		return "Duck - idle"
	}
}

// showRunningBalloon shows a "Duck is already running" notification from the
// tray icon. It runs when Duck is launched a second time.
func showRunningBalloon() {
	nid := trayData()
	nid.UFlags = nifInfo
	nid.DwInfoFlags = niifInfo
	text := "Click the Duck icon in the notification area for settings."
	if paused.Load() {
		text = "Hiding is paused. " + text
	}
	title, _ := syscall.UTF16FromString("Duck is already running")
	info, _ := syscall.UTF16FromString(text)
	copy(nid.SzInfoTitle[:len(nid.SzInfoTitle)-1], title)
	copy(nid.SzInfo[:len(nid.SzInfo)-1], info)
	if r, _, err := pShellNotifyIconW.Call(nimModify, uintptr(unsafe.Pointer(&nid))); r == 0 {
		log.Printf("tray: could not show the already-running notification: %v", err)
		return
	}
	log.Println("tray: launched again, showed the already-running notification")
}

// notifyRunningInstance is called by a second launch. It finds the running
// instance's tray window by class and asks it to show the notification.
// It returns false when there is no tray window (e.g. tray_icon is off).
func notifyRunningInstance() bool {
	h := findWindowEx(0, trayClassName)
	if h == 0 {
		return false
	}
	r, _, _ := pPostMessageW.Call(h, wmShowRunning, 0, 0)
	return r != 0
}

func removeTrayIcon() {
	nid := trayData()
	pShellNotifyIconW.Call(nimDelete, uintptr(unsafe.Pointer(&nid)))
}

func showTrayMenu(hwnd uintptr) {
	menu, _, _ := pCreatePopupMenu.Call()
	if menu == 0 {
		return
	}
	defer pDestroyMenu.Call(menu)

	appendItem := func(flags, id uintptr, text string) {
		pAppendMenuW.Call(menu, flags, id, uintptr(unsafe.Pointer(utf16(text))))
	}
	appendItem(mfString|mfGrayed, 0, "Duck "+versionString())
	pAppendMenuW.Call(menu, mfSeparator, 0, 0)
	appendItem(mfString, cmdSettings, "Settings...")
	pSetMenuDefaultItem.Call(menu, cmdSettings, 0) // bold, like a left-click does
	pAppendMenuW.Call(menu, mfSeparator, 0, 0)
	pauseText := "Pause"
	if paused.Load() {
		pauseText = "Resume"
	}
	if hk := activePauseHotkey.Load(); hk != nil {
		pauseText += "\t" + *hk // a tab right-aligns the shortcut, like other menus
	}
	appendItem(mfString, cmdPause, pauseText)
	forceText, forceFlags := "Keep taskbar hidden", uintptr(mfString)
	if hk := activeHideHotkey.Load(); hk != nil {
		forceText += "\t" + *hk
	}
	if forceHide.Load() {
		forceFlags |= mfChecked
	}
	appendItem(forceFlags, cmdForceHide, forceText)
	// Read the last fullscreen app now: the main loop recorded it before the
	// menu made Duck the foreground window.
	var lastProc string
	if p := lastFullscreen.Load(); p != nil {
		lastProc = *p
	}
	if lastProc != "" {
		// "&" marks a menu shortcut key, so double it to show it literally.
		appendItem(mfString, cmdIgnoreLast, "Never hide for "+strings.ReplaceAll(lastProc, "&", "&&"))
	} else {
		appendItem(mfString|mfGrayed, 0, "Never hide for this app")
	}
	pAppendMenuW.Call(menu, mfSeparator, 0, 0)
	autoFlags := uintptr(mfString)
	if autostartEnabled() {
		autoFlags |= mfChecked
	}
	appendItem(autoFlags, cmdAutostart, "Start with Windows")
	appendItem(mfString, cmdOpenConfig, "Open config")
	appendItem(mfString, cmdOpenLog, "Open log")
	pAppendMenuW.Call(menu, mfSeparator, 0, 0)
	appendItem(mfString, cmdQuit, quitText())

	var pt struct{ X, Y int32 }
	pGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	// Without this the menu does not close when the user clicks elsewhere.
	pSetForegroundWindow.Call(hwnd)
	cmd, _, _ := pTrackPopupMenu.Call(menu, tpmRightButton|tpmReturnCmd|tpmNoNotify,
		uintptr(pt.X), uintptr(pt.Y), 0, hwnd, 0)
	pPostMessageW.Call(hwnd, wmNull, 0, 0)
	if cmd != 0 {
		handleTrayCommand(cmd, lastProc)
	}
}

// handleTrayCommand runs a menu command. lastProc is the app the "Never hide
// for ..." item was shown for.
func handleTrayCommand(cmd uintptr, lastProc string) {
	switch cmd {
	case cmdIgnoreLast:
		added, err := addToIgnore(filepath.Join(exeDir, "config.json"), lastProc)
		switch {
		case err != nil:
			log.Printf("tray: could not add %s to ignore: %v", lastProc, err)
			return
		case added:
			log.Printf("tray: added %s to ignore", lastProc)
		default:
			log.Printf("tray: %s is already in ignore", lastProc)
		}
		// The app is ignored now, so stop offering it in the menu. Then have
		// the main loop reload the config at once, which shows the taskbar
		// if this app is still in front.
		lastFullscreen.Store(nil)
		reloadConfig.Store(true)
		pSetEvent.Call(wakeEv)
	case cmdSettings:
		openSettings()
	case cmdPause:
		togglePause("tray")
	case cmdForceHide:
		toggleForceHide("tray")
	case cmdAutostart:
		setAutostart(!autostartEnabled())
	case cmdOpenConfig:
		openFile(filepath.Join(exeDir, "config.json"))
	case cmdOpenLog:
		openFile(filepath.Join(exeDir, logFileName))
	case cmdQuit:
		log.Println("tray: quit")
		pSetEvent.Call(trayStopEv)
	}
}

// quitText names the Quit command. Quitting always shows the taskbars Duck
// hid, so while it is hiding one the text says so.
func quitText() string {
	if duckHiding.Load() {
		return "Quit and restore taskbar"
	}
	return "Quit"
}

// togglePause flips Pause/Resume. It is called from the tray menu and from
// the hotkey thread; source is only for the log.
func togglePause(source string) {
	toggle(&paused, source, "paused", "resumed")
}

// toggleForceHide flips "Keep taskbar hidden": while on, the taskbar is hidden
// whatever window is in front, fullscreen or not. Called from the tray menu
// and the hotkey thread; source is only for the log.
func toggleForceHide(source string) {
	toggle(&forceHide, source, "keep taskbar hidden on", "keep taskbar hidden off")
}

// toggle flips b, logs the new state and wakes the main loop so the change
// applies now, not at the next poll.
func toggle(b *atomic.Bool, source, onText, offText string) {
	// Swap via CompareAndSwap so two sources at once cannot both flip to the same value.
	for {
		old := b.Load()
		if b.CompareAndSwap(old, !old) {
			if old {
				log.Printf("%s: %s", source, offText)
			} else {
				log.Printf("%s: %s", source, onText)
			}
			break
		}
	}
	pSetEvent.Call(wakeEv)
}

// openFile opens path with its associated app, falling back to Notepad when
// nothing is associated (common for .json and .log).
func openFile(path string) {
	r, _, _ := pShellExecuteW.Call(0, uintptr(unsafe.Pointer(utf16("open"))),
		uintptr(unsafe.Pointer(utf16(path))), 0, 0, swShowNormal)
	if r > 32 {
		return
	}
	r, _, _ = pShellExecuteW.Call(0, uintptr(unsafe.Pointer(utf16("open"))),
		uintptr(unsafe.Pointer(utf16("notepad.exe"))),
		uintptr(unsafe.Pointer(utf16(`"`+path+`"`))), 0, swShowNormal)
	if r <= 32 {
		log.Printf("tray: could not open %s (code %d)", path, r)
	}
}

// autostartEnabled reports whether the Run key starts THIS exe. An entry that
// points somewhere else (e.g. the exe was moved) counts as off, so ticking the
// item rewrites it to the current path.
func autostartEnabled() bool {
	var k syscall.Handle
	if syscall.RegOpenKeyEx(syscall.HKEY_CURRENT_USER, utf16(runSubKey), 0, syscall.KEY_QUERY_VALUE, &k) != nil {
		return false
	}
	defer syscall.RegCloseKey(k)
	var buf [1024]uint16
	n := uint32(len(buf) * 2)
	var typ uint32
	if syscall.RegQueryValueEx(k, utf16(runValueName), nil, &typ, (*byte)(unsafe.Pointer(&buf[0])), &n) != nil {
		return false
	}
	val := strings.Trim(syscall.UTF16ToString(buf[:]), `"`)
	exe, _ := os.Executable()
	return strings.EqualFold(val, exe)
}

// makeTrayIcon draws a small grey duck, since the exe has no icon resource. Returns 0 on failure (Windows then shows a blank icon).
func makeTrayIcon() uintptr { return makeIcon(smCxSmIcon, smCySmIcon, 16) }

// makeIcon draws the duck at the size of the system metrics mw x mh (small or
// large icon), or fallback pixels square if they are unknown. Returns 0 on failure.
func makeIcon(mw, mh uintptr, fallback uintptr) uintptr {
	w, _, _ := pGetSystemMetrics.Call(mw)
	h, _, _ := pGetSystemMetrics.Call(mh)
	if w == 0 || h == 0 {
		w, h = fallback, fallback
	}
	bi := bitmapInfoHeader{BiWidth: int32(w), BiHeight: -int32(h), BiPlanes: 1, BiBitCount: 32}
	bi.BiSize = uint32(unsafe.Sizeof(bi))
	var bits unsafe.Pointer
	color, _, _ := pCreateDIBSection.Call(0, uintptr(unsafe.Pointer(&bi)), 0, uintptr(unsafe.Pointer(&bits)), 0, 0)
	if color == 0 || bits == nil {
		return 0
	}
	defer pDeleteObject.Call(color)
	px := unsafe.Slice((*uint32)(bits), int(w*h))
	drawIcon(px, int(w), int(h))

	mask := make([]byte, ((int(w)+15)/16)*2*int(h)) // all zero: alpha decides
	hMask, _, _ := pCreateBitmap.Call(w, h, 1, 1, uintptr(unsafe.Pointer(&mask[0])))
	if hMask == 0 {
		return 0
	}
	defer pDeleteObject.Call(hMask)

	ii := iconInfo{FIcon: 1, HbmMask: hMask, HbmColor: color}
	icon, _, _ := pCreateIconIndirect.Call(uintptr(unsafe.Pointer(&ii)))
	return icon
}

// drawIcon renders the icon into px (BGRA, top-down) with 4x4 supersampling.
func drawIcon(px []uint32, w, h int) {
	type shape struct {
		x0, y0, x1, y1, r float64
		ellipse           bool         // r is ignored for ellipses
		poly              [][2]float64 // when set, the other fields are ignored
	}
	// One flat colour, like a rubber-duck silhouette facing right.
	grey := [3]float64{135, 135, 142}
	shapes := []shape{ // coordinates are 0..1
		{poly: [][2]float64{{0.02, 0.30}, {0.38, 0.46}, {0.34, 0.72}, {0.10, 0.66}}}, // tail
		{x0: 0.08, y0: 0.42, x1: 0.97, y1: 0.97, r: 0.275},                           // body
		{x0: 0.50, y0: 0.22, x1: 0.88, y1: 0.66, ellipse: true},                      // neck
		{x0: 0.44, y0: 0.02, x1: 0.88, y1: 0.52, ellipse: true},                      // head
		{x0: 0.76, y0: 0.25, x1: 1.00, y1: 0.40, ellipse: true},                      // beak
	}
	inside := func(s shape, x, y float64) bool {
		if s.poly != nil {
			in := false
			for i, j := 0, len(s.poly)-1; i < len(s.poly); j, i = i, i+1 {
				a, b := s.poly[i], s.poly[j]
				if (a[1] > y) != (b[1] > y) && x < (b[0]-a[0])*(y-a[1])/(b[1]-a[1])+a[0] {
					in = !in
				}
			}
			return in
		}
		if x < s.x0 || x > s.x1 || y < s.y0 || y > s.y1 {
			return false
		}
		if s.ellipse {
			rx, ry := (s.x1-s.x0)/2, (s.y1-s.y0)/2
			dx, dy := (x-s.x0-rx)/rx, (y-s.y0-ry)/ry
			return dx*dx+dy*dy <= 1
		}
		cx := min(max(x, s.x0+s.r), s.x1-s.r)
		cy := min(max(y, s.y0+s.r), s.y1-s.r)
		dx, dy := x-cx, y-cy
		return dx*dx+dy*dy <= s.r*s.r
	}
	const ss = 4
	for py := 0; py < h; py++ {
		for pxi := 0; pxi < w; pxi++ {
			var r, g, b, a float64
			for sy := 0; sy < ss; sy++ {
				for sx := 0; sx < ss; sx++ {
					x := (float64(pxi) + (float64(sx)+0.5)/ss) / float64(w)
					y := (float64(py) + (float64(sy)+0.5)/ss) / float64(h)
					for i := len(shapes) - 1; i >= 0; i-- {
						if inside(shapes[i], x, y) {
							c := grey
							r, g, b, a = r+c[0], g+c[1], b+c[2], a+1
							break
						}
					}
				}
			}
			if a == 0 {
				px[py*w+pxi] = 0
				continue
			}
			// Straight (non-premultiplied) alpha, which is what icons use.
			alpha := uint32(a / (ss * ss) * 255)
			px[py*w+pxi] = alpha<<24 | uint32(r/a)<<16 | uint32(g/a)<<8 | uint32(b/a)
		}
	}
}
