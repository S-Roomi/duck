//go:build windows

package main

import (
	"fmt"
	"log"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"unsafe"
)

// The shortcuts use RegisterHotKey: Windows posts WM_HOTKEY to our thread when
// a combination is pressed. It is not a keyboard hook and sees no other keys,
// so it is safe alongside kernel anti-cheat.

var (
	pRegisterHotKey   = user32.NewProc("RegisterHotKey")
	pUnregisterHotKey = user32.NewProc("UnregisterHotKey")
)

const (
	wmHotkey    = 0x0312
	wmHotkeySet = wmApp + 2 // thread message: switch to pendingHotkeys, or apply hotkeysHeld

	modAlt      = 0x0001
	modControl  = 0x0002
	modShift    = 0x0004
	modWin      = 0x0008
	modNoRepeat = 0x4000 // holding the keys down does not toggle over and over

	hotkeyPauseID = 1
	hotkeyHideID  = 2
)

// hotkeys are the shortcut strings from the config, in hotkeySlots order:
// the "hotkey" key (Pause) and the "hide_hotkey" key (Keep taskbar hidden).
type hotkeys [2]string

var (
	pendingHotkeys    atomic.Pointer[hotkeys] // shortcuts the thread should switch to on wmHotkeySet
	activePauseHotkey atomic.Pointer[string]  // display name of the registered Pause shortcut, nil if none; shown in the tray menu
	activeHideHotkey  atomic.Pointer[string]  // same for Keep taskbar hidden
	hotkeysHeld       atomic.Bool             // the settings window is recording a shortcut: none registered
	hotkeyTid         atomic.Uint32           // the hotkey thread, 0 while it is not running
)

// holdHotkeys unregisters the shortcuts (on) or registers them again (off).
// The settings window holds them while a shortcut box has focus, so pressing
// a combination Duck already uses is recorded instead of toggling Pause.
func holdHotkeys(on bool) {
	if hotkeysHeld.Swap(on) == on {
		return
	}
	if tid := hotkeyTid.Load(); tid != 0 {
		pPostThreadMessageW.Call(uintptr(tid), wmHotkeySet, 0, 0)
	}
}

// hotkeySlot is one shortcut Duck can register.
type hotkeySlot struct {
	id     uintptr
	key    string // config key, for the log
	does   string // for the log
	active *atomic.Pointer[string]
	action func()
}

var hotkeySlots = [len(hotkeys{})]hotkeySlot{
	{hotkeyPauseID, "hotkey", "toggles Pause", &activePauseHotkey, func() { togglePause("hotkey") }},
	{hotkeyHideID, "hide_hotkey", "toggles Keep taskbar hidden", &activeHideHotkey, func() { toggleForceHide("hide_hotkey") }},
}

type hotkeySpec struct {
	mods, vk uint32
	name     string // e.g. "Ctrl+Alt+H"
}

// namedKeys are the keys other than letters, digits and F1-F24, with their
// config spelling and how they are shown. Any other key is written as vk
// plus its two-digit hex virtual-key code, e.g. "vke2".
var namedKeys = []struct {
	name, show string
	vk         uint32
}{
	{"backspace", "Backspace", 0x08}, {"tab", "Tab", 0x09}, {"enter", "Enter", 0x0D},
	{"pause", "Pause", 0x13}, {"capslock", "Caps Lock", 0x14}, {"esc", "Esc", 0x1B},
	{"space", "Space", 0x20}, {"pageup", "Page Up", 0x21}, {"pagedown", "Page Down", 0x22},
	{"end", "End", 0x23}, {"home", "Home", 0x24}, {"left", "Left", 0x25}, {"up", "Up", 0x26},
	{"right", "Right", 0x27}, {"down", "Down", 0x28}, {"printscreen", "Print Screen", 0x2C},
	{"insert", "Insert", 0x2D}, {"delete", "Delete", 0x2E},
	{"num0", "Num 0", 0x60}, {"num1", "Num 1", 0x61}, {"num2", "Num 2", 0x62}, {"num3", "Num 3", 0x63},
	{"num4", "Num 4", 0x64}, {"num5", "Num 5", 0x65}, {"num6", "Num 6", 0x66}, {"num7", "Num 7", 0x67},
	{"num8", "Num 8", 0x68}, {"num9", "Num 9", 0x69}, {"multiply", "Num *", 0x6A}, {"add", "Num +", 0x6B},
	{"subtract", "Num -", 0x6D}, {"decimal", "Num .", 0x6E}, {"divide", "Num /", 0x6F},
	{"numlock", "Num Lock", 0x90}, {"scrolllock", "Scroll Lock", 0x91},
	{"volumemute", "Mute", 0xAD}, {"volumedown", "Volume Down", 0xAE}, {"volumeup", "Volume Up", 0xAF},
	{"nexttrack", "Next Track", 0xB0}, {"prevtrack", "Previous Track", 0xB1},
	{"stopmedia", "Stop", 0xB2}, {"playpause", "Play/Pause", 0xB3},
	{"semicolon", ";", 0xBA}, {"equals", "=", 0xBB}, {"comma", ",", 0xBC}, {"minus", "-", 0xBD},
	{"period", ".", 0xBE}, {"slash", "/", 0xBF}, {"backquote", "`", 0xC0}, {"lbracket", "[", 0xDB},
	{"backslash", "\\", 0xDC}, {"rbracket", "]", 0xDD}, {"quote", "'", 0xDE},
}

// hotkeyKeyName is the config spelling of virtual key vk, and how it is shown.
func hotkeyKeyName(vk uint32) (name, show string) {
	switch {
	case vk >= 'A' && vk <= 'Z', vk >= '0' && vk <= '9':
		return strings.ToLower(string(rune(vk))), string(rune(vk))
	case vk >= 0x70 && vk <= 0x87:
		n := strconv.Itoa(int(vk-0x70) + 1)
		return "f" + n, "F" + n
	}
	for _, k := range namedKeys {
		if k.vk == vk {
			return k.name, k.show
		}
	}
	name = fmt.Sprintf("vk%02x", vk)
	return name, "VK " + strings.ToUpper(name[2:])
}

// parseHotkey reads a shortcut such as "ctrl+alt+h", "Win+Shift+P",
// "ctrl+f12" or "space". Modifiers: ctrl (or control), alt, shift, win, in any
// number, none included. Key: a letter, a digit, F1-F24, a name from
// namedKeys or vk plus a hex code. Any combination is accepted; whether
// Windows lets Duck register it (another app may own it) is up to the user.
// An empty string means no hotkey and returns a zero spec.
func parseHotkey(s string) (hotkeySpec, error) {
	var h hotkeySpec
	s = strings.TrimSpace(s)
	if s == "" {
		return h, nil
	}
	var names []string
	key := ""
	for _, part := range strings.Split(strings.ToLower(s), "+") {
		part = strings.TrimSpace(part)
		mod, name := uint32(0), ""
		switch part {
		case "ctrl", "control":
			mod, name = modControl, "Ctrl"
		case "alt":
			mod, name = modAlt, "Alt"
		case "shift":
			mod, name = modShift, "Shift"
		case "win":
			mod, name = modWin, "Win"
		case "":
			return hotkeySpec{}, fmt.Errorf("empty part (extra \"+\") in %q", s)
		default:
			if key != "" {
				return hotkeySpec{}, fmt.Errorf("more than one key in %q", s)
			}
			key = part
			continue
		}
		if h.mods&mod != 0 {
			return hotkeySpec{}, fmt.Errorf("%s twice in %q", name, s)
		}
		h.mods |= mod
		names = append(names, name)
	}

	if key == "" {
		return hotkeySpec{}, fmt.Errorf("no key in %q", s)
	}
	for vk := uint32(1); vk < 0xFF && h.vk == 0; vk++ { // every key has one config spelling
		if name, _ := hotkeyKeyName(vk); name == key {
			h.vk = vk
		}
	}
	if h.vk == 0 {
		return hotkeySpec{}, fmt.Errorf("unknown key %q in %q", key, s)
	}
	_, show := hotkeyKeyName(h.vk)
	h.name = strings.Join(append(names, show), "+")
	return h, nil
}

// startHotkeys registers the shortcuts on their own OS-locked thread, whose
// message queue receives WM_HOTKEY. set switches to other shortcuts ("" turns
// one off); stop unregisters them and ends the thread.
func startHotkeys(initial hotkeys) (set func(hotkeys), stop func()) {
	tidCh := make(chan uint32, 1)
	done := make(chan struct{})
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		defer close(done)

		// Create this thread's message queue before anyone posts to it.
		var m msg
		pPeekMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0, pmNoRemove)
		tid, _, _ := pGetCurrentThreadId.Call()

		var registered [len(hotkeySlots)]bool
		unregisterAll := func() {
			for i, sl := range hotkeySlots {
				if registered[i] {
					pUnregisterHotKey.Call(0, sl.id)
					registered[i] = false
				}
				sl.active.Store(nil)
			}
		}
		registerAll := func(keys hotkeys) {
			unregisterAll()
			var specs [len(hotkeySlots)]hotkeySpec
			for i, sl := range hotkeySlots {
				h, err := parseHotkey(keys[i])
				switch {
				case err != nil:
					log.Printf("%s: %v; no shortcut", sl.key, err)
					continue
				case h.vk == 0:
					log.Printf("%s: off", sl.key)
					continue
				}
				dup := false
				for j := 0; j < i; j++ {
					if specs[j].vk == h.vk && specs[j].mods == h.mods {
						log.Printf("%s: %s is already used by %s; not registered", sl.key, h.name, hotkeySlots[j].key)
						dup = true
					}
				}
				if dup {
					continue
				}
				// hwnd 0: WM_HOTKEY is posted to this thread's queue.
				if r, _, err := pRegisterHotKey.Call(0, sl.id, uintptr(h.mods|modNoRepeat), uintptr(h.vk)); r == 0 {
					log.Printf("%s: could not register %s, probably in use by another app: %v", sl.key, h.name, err)
					continue
				}
				specs[i], registered[i] = h, true
				name := h.name
				sl.active.Store(&name)
				log.Printf("%s: %s %s", sl.key, h.name, sl.does)
			}
		}
		want := initial // shortcuts from the config, registered unless held
		if hotkeysHeld.Load() {
			log.Println("shortcuts held while the settings window records one")
		} else {
			registerAll(want)
		}
		hotkeyTid.Store(uint32(tid))
		defer hotkeyTid.Store(0)
		tidCh <- uint32(tid)

		for {
			r, _, _ := pGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
			if int32(r) <= 0 { // 0 = WM_QUIT, -1 = error
				break
			}
			switch m.Message {
			case wmHotkey:
				for _, sl := range hotkeySlots {
					if m.WParam == sl.id {
						sl.action()
					}
				}
			case wmHotkeySet:
				// Swap so several quick changes apply once, with the latest value.
				if p := pendingHotkeys.Swap(nil); p != nil {
					want = *p
				}
				if hotkeysHeld.Load() {
					unregisterAll()
					log.Println("shortcuts held while the settings window records one")
				} else {
					registerAll(want)
				}
			}
		}
		unregisterAll()
	}()
	tid := <-tidCh
	set = func(keys hotkeys) {
		pendingHotkeys.Store(&keys)
		pPostThreadMessageW.Call(uintptr(tid), wmHotkeySet, 0, 0)
	}
	stop = func() {
		pPostThreadMessageW.Call(uintptr(tid), wmQuit, 0, 0)
		<-done
	}
	return set, stop
}
