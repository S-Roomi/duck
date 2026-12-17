# CLAUDE.md

Notes for Claude Code (and other AI coding agents) working on this repo. User-facing docs are in `README.md`.

## What this is

Duck is a Windows-only Go background process (no visible window, no console; just a notification-area icon). It hides the taskbar while a fullscreen or borderless app is in front and shows it again when the user leaves. It has no dependencies outside the standard library and talks to Win32 directly through `syscall.NewLazyDLL`.

## Layout

| File | Contents |
| --- | --- |
| `main.go` | `run()` main loop (debounce, crash marker), command-line options, logging, single instance |
| `detect.go` | `detectForeground()`: fullscreen test, shell-UI classification (`shellUIProcs`, `shellUIClasses`), ignore/whitelist, `always_hide` (skips the size test; ignore still wins) |
| `taskbar.go` | Finds `Shell_TrayWnd` / `Shell_SecondaryTrayWnd`, hides with `SW_HIDE`, shows with `SW_SHOWNA` |
| `winevent.go` | Out-of-context `SetWinEventHook` (foreground, minimize-end) on a locked OS thread with its own message loop; `waitAny` |
| `tray.go` | Notification-area icon (left-click opens settings) and right-click menu on its own locked OS thread with a hidden window; icon drawn at runtime (`drawIcon`, `makeIcon`); autostart state read from the registry |
| `settings.go` | Settings window (`openSettings`): page list on the left, Windows 11-style pages (rounded cards, toggle switches, blue accent) built from Win32 controls plus owner-draw buttons and painting (`ui.go`), on its own locked OS thread that exists only while the window is open; saves each change at once via `saveConfigKeys`; `runningApps()` (EnumWindows: visible, unowned, not tool or cloaked) fills the app pickers' list (`picker.go`) each time it opens |
| `hotkey.go` | Shortcuts (`hotkeySlots`: `hotkey` for Pause, `hide_hotkey` for Keep taskbar hidden): `parseHotkey()` (any key, modifiers optional; names in `namedKeys`, else `vk` + hex) and `RegisterHotKey` on its own locked OS thread with a message loop (hwnd 0, so `WM_HOTKEY` goes to that thread); re-registers on config reload; `holdHotkeys()` unregisters them while the settings window records one |
| `theme.go` | Light and dark palettes, `theme` config (`system` reads `AppsUseLightTheme`), `applyTheme()`: sets the `col*` colours, the DWM dark title bar and caption colour, `SetWindowTheme` (`DarkMode_Explorer`) on the lists, and repaints; reapplied on `WM_SETTINGCHANGE` |
| `ui.go` | Settings window drawing: palette variables (`colAccent` etc., set by `theme.go`), fonts (Segoe UI Variable / Fluent Icons with fallbacks), GDI+ flat API for anti-aliased rounded shapes (`canvas`), and `drawItem` for owner-draw nav items, toggle switches, segments and buttons |
| `picker.go` | App pickers (Apps and Hide for Apps): a text box plus owner-draw arrow in a painted frame, and Duck's own popup list of `runningApps()` (`Duck.PickerList`: `WS_POPUP`, no-activate, `CS_DROPSHADOW`, Windows 11 rounded corners and border colour via DWM). Not a combo box: its drop-down slides open row by row and scrolls in steps. The list is painted whole off-screen, scrolls smoothly (wheel eased on a 15 ms timer, draggable thumb), filters as you type, holds the mouse capture while open (a click outside closes it) and never takes the focus; the settings message loop passes it Up/Down/Page Up/Page Down/Enter/Esc (`pickerKey`). Closes on page switch, window move or deactivate, and theme change |
| `textbox.go` | Ctrl+Backspace deletes the word before the caret in the settings window's text boxes (delays, poll, app pickers): EDIT controls subclassed (one package-level callback) to turn `WM_CHAR` 0x7F into a word delete via `EM_REPLACESEL` (undoable). `wordStart()` is tested in `textbox_test.go` |
| `shortcutbox.go` | Shortcuts page boxes that record key presses: read-only EDIT controls subclassed (`SetWindowLongPtrW`, one package-level callback) so keys sent to Duck's own window become the shortcut. Not a keyboard hook. Holding all shortcuts while a box has focus lets Duck's current combinations be recorded instead of firing. Focus and clicks are not passed to the EDIT (no caret, no selection); the box and its frame are tinted while recording. Any combination is accepted: whether another app owns it is the user's call |
| `monitors.go` | `listMonitors()` (EnumDisplayMonitors: handle, `\\.\DISPLAYn` device name, primary flag, rect, optional hardware ID) and `matchMonitor()` for config names (`"primary"`, `"secondary"`, `DISPLAY2`, `MONITOR\GSM5B09`); tests in `monitors_test.go` (`go test ./...` runs natively on Windows) |
| `win32.go` | DLL/proc declarations, structs, constants, `utf16()`, `monitorOf()` |
| `config.go` | `Config`, defaults, loading, file-change time; `saveConfigKeys` / `addToIgnore` edit single keys and keep unknown ones |
| `version.go` | `version` (set with `-ldflags "-X main.version=vX.Y.Z"`, else `dev` + git commit from build info), `--version` output via the parent console or a message box |

Every `.go` file starts with `//go:build windows`.

## Build and check

You cannot run the exe from WSL or Linux. Cross-compile and vet:

```sh
gofmt -l .                                    # must print nothing
GOOS=windows GOARCH=amd64 go vet ./...
go test ./...                                 # monitor name matching; runs natively on Windows
GOOS=windows GOARCH=amd64 go build -ldflags "-H=windowsgui -s -w" -o bin/duck.exe
```

Build into `bin/` (gitignored), never the repo root: the exe writes `config.json`, `duck.log` and `hidden.marker` next to itself, so a root build litters the source folder. Release builds add `-X main.version=vX.Y.Z` to `-ldflags`. The code stays a flat `package main` at the root on purpose; split into packages only for a real reason (e.g. testable detection logic).

Go 1.22 (`go.mod`). The user compiles and tests on Windows themselves, so hand changes back with a clear manual test list.

## How the main loop works

- The loop waits on the stop event, the WinEvent wake event and the settings event (`Local\Duck.Settings`), with `poll_ms` as a fallback timeout. While a state change is pending, the timeout shrinks so `enter_delay_ms` / `leave_delay_ms` apply exactly.
- Each tick lists the monitors (`listMonitors`), and `desiredHidden()` returns, per monitor (keyed by device name such as `\\.\DISPLAY1`, not by `HMONITOR`), whether its taskbar should be hidden. With `per_monitor` off, or while Keep taskbar hidden applies, that is every monitor; with it on, only the fullscreen app's monitor. Each monitor has its own `monState` (applied, pending, `weHid`, `forcedHid`, `hiddenFor`, pending timer), advanced by `monState.step()`. A new state must hold for its delay before it is applied. Shell UI (Start, Search, flyouts, Alt-Tab) uses a delay of 0. State of a monitor that disappeared is dropped.
- `per_monitor` has no control in the settings window: the Monitors page was removed until it is reworked (README "Planned"). The setting still works from `config.json`.
- `weHid` (per monitor) tracks whether this process hid that taskbar. Never show a taskbar this process didn't hide, and never hide one that something else already hid. A monitor with no taskbar of its own (while others have one) is skipped without taking ownership.
- No reassert: if Explorer shows a taskbar Duck hid (e.g. after Explorer restarts), Duck leaves it visible until the next state change. The old `reassert` setting was removed; an old config file's key is ignored. Don't add re-hiding back; the user decided against it.
- `hidden.marker` next to the exe records "some taskbar hidden by us": `run()` writes it when the first monitor is hidden and removes it when none is. `hideTaskbars`/`showTaskbars` don't touch it; `showAllTaskbars()` shows everything and removes it. On startup, a leftover marker means a previous run died while hidden, so all taskbars are shown.
- `--quit` (old name `--stop`, still accepted) sets a named event. `--restore` stops the running instance, then shows all taskbars.
- A second launch (mutex already taken) calls `AllowSetForegroundWindow` and sets the settings event; the running instance's loop calls `openSettings()`. It also works when Explorer (and so the tray icon) is not there. If the event doesn't exist (an older Duck is running), it falls back to finding the tray window by class (`Duck.TrayWindow`) and posting it `wmShowRunning`, which shows a balloon (`NIF_INFO`). That message crosses processes, so it carries no pointers.
- The settings window (`settings.go`, drawing in `ui.go`) looks like Windows 11 Settings: the window paints the background, status card, setting cards and text-box frames itself (double-buffered `WM_PAINT`, `WS_CLIPCHILDREN`), and toggles, segments, buttons and the nav list are owner-draw (`BS_OWNERDRAW`, `LBS_OWNERDRAWFIXED`). They are still real controls, so keyboard (Tab, Enter, Space, Esc via `IsDialogMessage`) keeps working; text boxes and lists are standard; the app pickers' list is Duck's own popup. Rounded shapes use the GDI+ flat API (gdiplus.dll, floats passed as `math.Float32bits`); text uses GDI `DrawTextW`, so close the GDI+ canvas before drawing text. The title bar colour is set with `DwmSetWindowAttribute` (caption colour, Windows 11 only; ignored elsewhere). Visual styles come from an activation context on shell32.dll's comctl32 v6 manifest (resource 124), since a stdlib-only build has no manifest; if that fails, controls fall back to the classic look and the log says so. Comctl32 must first be loaded while that context is active. Changes are saved at once: checkboxes on click, text boxes on focus loss / Enter (and on close). Each save sets `reloadConfig` and the wake event. Pause and Keep taskbar hidden are not saved; the window polls them (and the tooltip state, and whether each hotkey registered) with a 500 ms timer.
- The tray menu's Quit (and the settings window's) sets the same stop event; `run()` shows the taskbars it hid on the way out. There is no separate "Quit and restore" any more: the main loop keeps `duckHiding` up to date and `quitText()` labels Quit "Quit and restore taskbar" while it is true. Forcing every taskbar to show is `--restore` only.
- The tray menu's Pause/Resume and the `hotkey` shortcut both call `togglePause()`, which flips the `paused` atomic and sets the wake event. The hotkey uses `RegisterHotKey` (allowed with anti-cheat; it is not a keyboard hook). While paused, the loop's target is "off" with a delay of 0, so a taskbar Duck hid comes back at once and nothing new is hidden.
- "Keep taskbar hidden" (tray item and `hide_hotkey`) calls `toggleForceHide()`, which flips the `forceHide` atomic. While it is on, the target is "on" for every taskbar (`mon` 0) whatever is in front, with a delay of 0, except while shell UI is in front. Pause wins over it. `forcedHid` remembers that the applied hide came from it, so turning it off shows the taskbar without the leave delay. Like Pause, it is not saved.
- The tray icon is always shown (the old `tray_icon` setting was removed; an old config file's key is ignored). `run()` calls `startTray()` once and its stop func on the way out.
- The tray tooltip shows the state (`tipText()`: idle, taskbar hidden for <app>, keeping taskbar hidden, paused). The loop calls `setTrayTip()` at the top of every tick; it stores the text and posts `wmTrayUpdate` to the tray window only when the text changed, and the tray thread does the `NIM_MODIFY`. `addTrayIcon` uses the stored text, so the state survives an Explorer restart.
- "Never hide for <app>": the main loop stores the last fullscreen process in `lastFullscreen`, because opening the menu makes Duck the foreground window. `addToIgnore` edits only the `ignore` key (unknown keys kept, unparseable file left alone) via temp file + rename, then the tray sets `reloadConfig` and the wake event so the loop reloads at once.

## Rules

- **Win32 strings:** convert with `uintptr(unsafe.Pointer(utf16(s)))` inside the `.Call(...)` argument list itself, so the buffer stays alive for the call. Don't store the converted `uintptr` in a variable first.
- **Callbacks:** `syscall.NewCallback` slots are never freed (limit 2000). Create callbacks once at package level.
- **Anti-cheat:** the user plays games with kernel anti-cheat (Riot Vanguard). Don't add keyboard or mouse hooks (`WH_KEYBOARD_LL`, `WH_MOUSE_LL`), in-context WinEvent hooks, DLL injection, or anything that reads or writes other processes' memory.
- **Detection:** match windows by process name or class, never by title (titles are localized). A maximized window whose frame hangs past the monitor edges is not fullscreen (with taskbar auto-hide on, maximized windows cover the monitor); real fullscreen windows fit the monitor exactly.
- **Expensive events:** don't hook `EVENT_OBJECT_LOCATIONCHANGE` or other high-volume events system-wide. They fire on every mouse move.
- **No thide:** the tool used to call thide. It no longer does; don't reintroduce it or any other external tool.
- **Data files:** `config.json`, `duck.log` and `hidden.marker` always live next to the exe. Don't add a fallback directory such as `%LOCALAPPDATA%`; the user removed one on purpose.
- **Config:** new settings go in `Config` and `defaultConfig()`, with a JSON tag and a row in the README config table. Missing keys keep their defaults and unknown keys are ignored, so old config files must keep working.
- **Tray:** the icon must be re-added on the `TaskbarCreated` message (Explorer restarts are common here) and removed with `NIM_DELETE` on exit, or a dead icon is left behind. There is no `.ico` resource (stdlib-only build), so the icon is drawn in code.
- **Logging:** the tray menu is the only UI, so `duck.log` is the main way to see what it did. Log state changes, not every tick.

## Git

- Use [Conventional Commits](https://www.conventionalcommits.org/) (`feat:`, `fix:`, `docs:`, `refactor:`, `chore:`, `!` plus a `BREAKING CHANGE:` footer when config or behaviour breaks).
- Prefer several focused commits over one large one.
- Don't add attribution lines to commit messages.
- Commit or push only when asked.