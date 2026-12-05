# Duck

A small background process for Windows 10/11 that automatically hides the taskbar when a fullscreen or borderless app is in front.

Used to be named ATH
## Features

- Hides the taskbar while a fullscreen or borderless app is in front, and brings it back when you leave
- Every monitor, or only the fullscreen app's monitor (`per_monitor`)
- Apps you pick can hide the taskbar whenever they are in front, even in a normal window (`always_hide`)
- Maximized windows don't count, even with "Automatically hide the taskbar" on
- Start, Search and flyouts still bring the taskbar back
- Pause, or keep the taskbar hidden, from the tray icon or a shortcut
- A settings window for every option, no need to edit `config.json` by hand
- Never leaves the taskbar hidden: it only restores what it hid, and fixes it after a crash
- No install, no dependencies, safe with anti-cheat (no hooks or injection)

## Download

Download `duck.exe` from the [latest release](https://github.com/S-Roomi/duck/releases/latest) and put it in a folder of its own.

Windows SmartScreen may warn about an unknown publisher the first time, because the exe isn't signed. Feel free to look over the source code. 

## Building From Source

- Requires [Go](https://go.dev/dl/) 1.22 or newer, to build

On Windows:

```
go build -ldflags "-H=windowsgui -s -w" -o bin/duck.exe
```

This puts the exe in `bin/`. `config.json`, `duck.log` and `hidden.marker` are created next to the exe, so they end up in `bin/` too. You can copy `duck.exe` anywhere else; its files follow it.

## Usage

| Command | What it does |
| --- | --- |
| `duck.exe` | Start the background watcher. If it is already running, open its settings window |
| `duck.exe --quit` | Quit the running instance |
| `duck.exe --restore` | Quit the running instance and force the taskbar to show |
| `duck.exe --install-autostart` | Start automatically at login |
| `duck.exe --remove-autostart` | Remove autostart |
| `duck.exe --version` | Show the version |

### Settings window

Click the tray icon, choose Settings... from its menu, or run `duck.exe` again to open the settings window. Every change is saved to `config.json` right away (text boxes when you leave them or press Enter) and takes effect at once.

| Page | What's on it |
| --- | --- |
| General | Current state, Pause, Keep taskbar hidden, the delays, Start with Windows, tray icon |
| Apps | The `ignore` and `whitelist` lists: pick from the apps that are running, or type a name |
| Hide for Apps | The `always_hide` list: pick from the apps that are running, or type a name |
| Shortcuts | Both shortcuts. Click a box and press the new one: any key, with or without Ctrl, Alt, Shift or Win. Esc cancels, Backspace or Clear turns it off |
| Monitors | Every monitor or only the app's monitor (`per_monitor`), and the connected monitors |
| Advanced | `reassert`, the window's theme (`theme`), `poll_ms`, open the config or log, Quit (same as the tray's Quit) |

### Tray icon

While it runs, Duck shows an icon in the notification area. Hover over it to see what Duck is doing: `idle` (running, taskbar visible), `taskbar hidden for <app>`, `keeping taskbar hidden` or `paused`. Left-click it to open the settings window. Right-click it for:

| Item | What it does |
| --- | --- |
| Settings... | Opens the settings window |
| Pause / Resume | Stops hiding the taskbar until you resume (Ctrl+Alt+H) |
| Keep taskbar hidden | Hides the taskbar whatever is in front, fullscreen or not (Ctrl+Alt+T) |
| Never hide for *app* | Adds the last fullscreen app to `ignore` in `config.json` |
| Start with Windows | Turns autostart on or off, like `--install-autostart` / `--remove-autostart` |
| Open config | Opens `config.json` |
| Open log | Opens `duck.log` |
| Quit | Same as `--quit`. Shows any taskbar Duck hid; reads "Quit and restore taskbar" while Duck is hiding one |

## Config

`config.json` is created next to the exe on first run. The settings window edits it for you; changes made by hand are picked up automatically too.

| Setting | Default | Meaning |
| --- | --- | --- |
| `per_monitor` | `false` | Hide only the taskbar on the fullscreen app's monitor, instead of every taskbar |
| `reassert` | `true` | Hide the taskbar again if Explorer shows it while a fullscreen app is in front |
| `ignore` | `explorer.exe`, `vlc.exe` | Apps that never trigger hiding |
| `whitelist` | empty | If set, only these apps trigger hiding |
| `always_hide` | empty | Apps that hide the taskbar whenever they are in front, whatever their window size. Works even if they are not in `whitelist`; `ignore` still wins |
| `poll_ms` | 300 | How often to check the foreground window |
| `enter_delay_ms` | 500 | Wait before hiding |
| `leave_delay_ms` | 400 | Wait before showing |
| `tray_icon` | `true` | Show the icon in tray |
| `hotkey` | `"ctrl+alt+h"` | Shortcut that toggles Pause / Resume. Easiest to set in the settings window; by hand, modifiers `ctrl`, `alt`, `shift`, `win` plus a key such as `h`, `5`, `f9`, `space`, `num5` or `semicolon`, joined by `+`. If another app already uses the combination, it is not registered and the log says so |
| `hide_hotkey` | `"ctrl+alt+t"` | Shortcut that toggles Keep taskbar hidden |
| `theme` | `"system"` | Settings window colours: `"system"` follows the Windows app mode (light or dark), or `"light"` / `"dark"` |
