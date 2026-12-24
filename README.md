## winbollocks

Originally located here: [https://github.com/workturnedplay/winbollocks](https://github.com/workturnedplay/winbollocks)
(unless you got it from a fork, try `git remote -v` to check)

`winbollocks` is a small Windows utility that I used to use on win11 (before I switched to Linux); it adds a couple of **Win-key mouse gestures for window movement, resizing, and z-order control**, independent of where the mouse cursor is inside the window.

It is designed to replicate common X11 / Wayland window-manager behaviors on Windows such as: winkey+LMB drag to move a window, winkey+RMB drag to resize, and winkey+MMB to send a window to back behind all others.

It was built with the help of AI (chatgpt 5.2 and 5.1Mini, Grok 4 and 4.1, Gemini 3 and 3.1 Pro), non-agentic via website/chat only.
It works right now as stated below, but the code is a mess (for now) on purpose.
It's hardly developed anymore (I'm switching to Linux which already has these), the main thing added lately is the window position memory described below.

---

### What it does

`winbollocks` installs **low-level mouse and keyboard hooks** and reacts only to a small, fixed set of input combinations. It also places an icon in the System Tray for quick configuration.

The following behaviors are implemented:

**1. Win + Left Mouse Button (drag anywhere to move)**

* Pressing and holding **LMB** over any point inside a window starts a manual move of that window.
* The window follows the mouse until LMB is released.
* Pressing **ESC** mid-drag cancels the gesture and snaps the window back to its original position.
* The click does **not** need to be on the title bar and is **not** passed through to the target window.

**2. Win + Right Mouse Button (drag anywhere to resize)**

* Pressing and holding **RMB** over a window initiates a resize operation.
* The screen is divided into a 9-zone grid. Dragging from the edges or corners resizes the window in that specific direction.
* Dragging from the **center zone** resizes the window uniformly while respecting its initial aspect ratio.
* **Shift-Mirroring:** Holding **Shift** while resizing warps the cursor to the opposite side, allowing you to push/pull both opposite edges/corners in a single continuous gesture.
* Pressing **ESC** mid-resize cancels the gesture and restores the original size.
* A helpful green-on-black overlay appears on screen, displaying the live dimensions and pixel delta.

**3. Win + Middle Mouse Button (send to back)**

* Pressing **MMB** over a window sends that window to the bottom of the z-order.
* The window is not activated, but you can configure it to automatically shift keyboard focus to whichever window is now on top.

**4. Win + Shift + Middle Mouse Button (restore sent-to-back window)**

* Pressing **Win + Shift + MMB** restores a window that was previously sent to the back.
* This operates on a LIFO (Last-In, First-Out) stack, meaning repeated uses will bring back multiple previously backgrounded windows in the reverse order you sent them away.

**5. Start menu suppression for these gestures**

* Releasing the Windows key after a handled gesture does **not** open the Start menu.
* This is achieved by injecting a quick Right-Ctrl (`VK_RCONTROL`) tap to disarm the shell.

**5b. Razer keyboard media-key glitch fixer (optional, off by default)**

* Some Razer keyboards (VID_1532&PID_0109) start spamming a media key until the keyboard is re-enumerated (eg. after resuming from Sleep). When enabled in Settings, `winbollocks` passively watches the media keys for the glitch's signature, ie. presses too short for a finger, a key released and pressed again within milliseconds, or non-stop alternating press/release for 10+ seconds; it never swallows them and restarts the keyboard device, like `devcon restart` does. Restarting is a separate setting (on by default, greyed out while watching is off), so you can also just watch and log the glitch without ever resetting the keyboard. Restarting a device needs Administrator rights (use `runasadmin.bat`); without them the glitch is only detected and logged.

**6. Missed Gesture Recovery**

* Automatically detects if a Win-key gesture was "missed" because a higher-integrity (elevated) window temporarily blinded the hooks.
* It recovers the drag or resize action on the next mouse move once focus returns to a normal window.

**7. Window position memory (register a window, it is put back where it was)**

* Hold **Win + LMB** on a window and start dragging it, then press **RMB** while still dragging: that window is *registered*. Its position, size and maximized/minimized state are then remembered (per monitor layout) and put back whenever a matching window appears, also after a restart. The same chord on a registered window un-registers it. A notice (green registered, light blue un-registered, amber failure) says what happened.
* A window is recognized by a **rule**: the program's exe name, the window class and a title pattern. Registering creates a rule matching exactly that title (`auto = true`); edit `winbollocks_windowrules.ini` to widen it, eg. `title = * - Notepad`. The file is re-read whenever it changes, a broken section is ignored (and reported) while the others keep working.
* Title patterns match the **whole** title, case-insensitively: `*` is any characters, `?` exactly one, `\` makes the next of `\ * ? ^ $` literal (`\n \r \t \uXXXX` are also understood), a `^` at the start and a `$` at the end are allowed and change nothing. So `Notepad` matches only a window titled exactly that, `*Notepad*` any title containing it.
* Identical windows (two Notepads) get a slot each (up to 16 per rule), so each comes back where it was.
* Dialogs (windows with an owner) also remember where they sat relative to their owner, so they come up at the same place relative to it wherever the owner is; the absolute position is the fallback.
* A remembered place that is no longer reachable (monitor unplugged...) is fitted onto the current monitors, and a notice says so. Fullscreen windows and winbollocks' own windows are never touched.
* Monitor/DPI changes, resuming from sleep, locking and remote sessions pause the feature for a moment (the system shoves windows around then, which must not be remembered) and then put the windows back in line.
* Problems (eg. an elevated window that can't be moved without Administrator rights) are logged and announced in one batched systray notice.
* The remembered positions are in `winbollocks_windowstate.json`, written crash-safely.

---

### System Tray Configuration

Right-clicking the `winbollocks` icon in the system tray opens a short menu: **Settings...**, the window position memory status line, **Open the config / log folder**, the currently held keys, and **Exit**.

**Settings...** opens a resizable settings window with all the toggles below, grouped in titled frames, their long descriptions word-wrapped to the window's width, and a scrollbar that is always shown (greyed out when everything fits; the mouse wheel and PageUp/PageDown/Home/End scroll too, and a text between the buttons says when there is more to see). The window follows the light/dark app mode of Windows. Nothing takes effect until **Apply**. **Cancel** puts back what was set when the window was opened (even what was applied since) and closes it, **Defaults** only ticks the built-in defaults (**Apply** still has to be pressed), and closing the window with unapplied changes (title bar X, Alt+F4, Esc) asks first. The window opens centered on the monitor the cursor is on and can be moved/resized like any other (also with winkey+LMB/RMB). Its position and size are not saved by it: register it with the window position memory (winkey+LMB drag, then RMB) if you want that.

The toggles:

| Feature | Description |
| --- | --- |
| **Activate on Move/Resize** | Brings the target window into focus when a drag or resize gesture starts. |
| **Bring to Front** | Promotes the window to the top of the Z-order automatically on drag or resize. |
| **Fallback LMB Focus** | Injects a physical Left Mouse Click to force focus if standard activation fails. |
| **Unfocus Sent to Back** | Automatically shifts focus to the new top window when you send one to the back. |
| **Coalesce Events** | Ignores historical queue data to keep drags highly responsive, overriding the standard 60fps rate limit. |
| **Refuse gestures on fullscreen windows** | A gesture aimed at an exclusive/borderless-fullscreen window is refused: the click is swallowed (it never reaches the game) and a red notice says why. |
| **Still allow send-to-back/bring-back on fullscreen windows** | (Needs the option above on, greyed out otherwise.) Winkey+MMB (send to back) and Winkey+Shift+MMB (bring back) still work on a fullscreen window; move and resize stay refused. On by default. |
| **Require WinKey Held** | Instantly stops any active move or resize gesture if the Windows key is released mid-action. |
| **Immediate Overlay Repaint** | Forces the resize overlay to repaint synchronously, preventing freezes during rapid resizing. |
| **Missed Gesture Recovery** | Arms the recovery system to catch gestures lost to Admin windows. |
| **Razer glitch detection** | Watches the media keys for the Razer keyboard glitch's signature and logs it when detected. |
| **Razer glitch reset** | (Needs the detection option on.) Also resets the keyboard when the glitch is detected (also again if it comes back); the reset needs Administrator rights. Off = only log it. |
| **Window position memory** | Master switch of the feature above; off stops it right away (the sub-options below are greyed out). |
| **Restore a remembered maximized state** | On by default; off = such a window is restored as a normal one. |
| **Restore a remembered minimized state** | Off by default (re-minimizing windows at startup would hide them). |
| **Remember identical windows separately** | On by default; off = a rule remembers one window only. |
| **Remember where you move/resize registered windows** | On by default; off = only the place a window had when registered is remembered (un-register and register again to change it). |
| **Also restore windows already open at startup** | Off by default; off = windows open when winbollocks starts (or the feature is switched on) are left where they are. |
| **Also restore a window that matches its rule again** | On by default; off = a window whose title changed away from its rule and back is left where it is (a window that appears new is always restored). |

---

### Where the files live

The settings (`winbollocks_settings.ini`), the window rules (`winbollocks_windowrules.ini`) and the remembered window positions (`winbollocks_windowstate.json`) live in the **config directory**, which is, in this order of precedence:

* the `-cfgdir DIR` (or `-cfgdir=DIR`) command-line flag,
* the `winbollocks_cfg_dir` environment variable (not a `readcfg.env` key: `readcfg.bat` refuses variables that are already set),
* the directory of the executable.

`cwd` stands for the current working directory, any other relative value is relative to it. An unusable value is reported and ignored.

The log file is, in this order: `winbollocks_log_file` (a `readcfg.env` key; a full path, or relative to the working directory), the `logDir` line of the settings file (relative to the config directory, only read at startup), else `winbollocks_debug.log` in the config directory.

Older versions kept all of these in the working directory. If such files are found there and not in the config directory, winbollocks says so and does not use them: copy them over, or start with `-cfgdir cwd`.

---

### Known Limitations

**Interaction with elevated (Administrator) windows**

When `winbollocks` is run without administrative privileges, it cannot reliably interact with windows that are running elevated (as Administrator). This is a Windows security boundary (UIPI).

* If a Win-key gesture is initiated over an elevated window, Windows blocks the hook.
* `winbollocks` detects this Integrity Level mismatch and arms the **Missed Gesture Recovery** feature to catch your input once your cursor leaves the elevated window.
* **Workaround:** Running `winbollocks` with administrative privileges (via `runasadmin.bat`) avoids this limitation entirely.

**Virtual / injected Win key (On-Screen Keyboard)**

* A Win key held only via injected input (e.g. the Windows On-Screen Keyboard's Win button) does **not** start gestures when your mouse is a real one, so you can click the OSK's keys (Win+R etc.). Remote-control tools, which inject both keys and mouse, still work for gestures.

---

### What it explicitly does *not* do

* It does **not** modify system keyboard mappings.
* It does **not** require administrator privileges (unless you want to manipulate admin windows like Task Manager).

The keyboard hook exists to track modifier key state (Win / Shift / Ctrl / Alt), to suppress Start menu activation after handled gestures (by swallowing the `winkey_UP` event and injecting a quick Right-Ctrl tap), to cancel an active gesture on ESC, and to react to Shift press/release during an active resize (mirror / radial shrink). If you enable the Razer glitch fix, it also passively watches the media keys (never swallowing them). No other key combinations are acted upon.

---

### Implementation notes (technical)

* Uses `WH_MOUSE_LL` and `WH_KEYBOARD_LL`.
* Includes an `EVENT_SYSTEM_FOREGROUND` hook via `SetWinEventHook` to track window integrity levels in real-time.
* Locks its own working set memory into RAM to prevent being paged out, ensuring zero-lag hook responses.
* Pins its hook processor to a Time Critical thread (`THREAD_PRIORITY_TIME_CRITICAL`) and High Priority process class.
* Window movement is performed via explicit position updates (`SetWindowPos`).
* No shell extensions or DLL injection are used.

---

### Build

#### Requirements

You need `go.exe` of Go language to compile this code into a standalone exe.
No internet required to compile, if you have Go already installed.

#### First: the icon and the manifest (`regen_syso.bat`)

Go can't embed an icon or an application manifest by itself, but it links any `.syso` object file lying in the source folder into the `.exe`. `regen_syso.bat` runs `gen_ico_resource.go`, which makes `rsrc_windows_amd64.syso` (and `winbollocks.ico`) from `winbollocks.png`. It holds:

* the icon (Explorer, systray, settings window),
* the manifest: Common Controls v6 (modern checkboxes and buttons, which the dark settings window needs), per-monitor DPI awareness, Windows 10+ compatibility, and no elevation request.

Run it before the build `.bat`:

* once on a fresh copy of the source, if `rsrc_windows_amd64.syso` isn't there,
* again whenever `winbollocks.png` or `gen_ico_resource.go` changes, or `github.com/tc-hib/winres` gets updated.

A build without it works, but has no icon and old style controls. The build scripts warn if the file is missing, they can't tell whether it is outdated.

#### Compile into .exe

There are several batch scripts provided for convenience:

* **`build.bat`**: GUI-subsystem build (no console window, silent in background). Recommended for daily use.
* **`devbuild.bat`**: Standard build with a console window attached. Great for debugging and seeing real-time logs.
* **`run.bat`**: Wrapper to run the compiled executable safely.
* **`runasadmin.bat`**: Wrapper to request UAC elevation and run the executable as an Administrator (required to drag/resize Admin windows).

---

### License

Licensed under the **Apache License, Version 2.0**.
See `LICENSE` for details.

---

## Third-party code

This repository includes vendored third-party Go modules under the `vendor/` directory so it can be built without internet access. Those components are licensed under their respective licenses.