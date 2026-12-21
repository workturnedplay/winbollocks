//go:build windows && amd64

// Copyright 2026 workturnedplay
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"fmt"
	"path/filepath"
	"runtime/debug"
	"strings"

	"golang.org/x/sys/windows"

	"github.com/workturnedplay/wincoe"
)

// Window position memory, part 12: the SYSTRAY MENU items. main.go's menu ids end at 32, these start at 33.
const (
	MENU_TOGGLE_WINDOW_MEMORY            = 33
	MENU_TOGGLE_WINDOW_MEMORY_MAXIMIZED  = 34
	MENU_TOGGLE_WINDOW_MEMORY_MINIMIZED  = 35
	MENU_TOGGLE_WINDOW_MEMORY_DUPLICATES = 36
	MENU_WINDOW_MEMORY_STATUS            = 37
	MENU_OPEN_CONFIG_FOLDER              = 38
	MENU_OPEN_LOG_FOLDER                 = 39

	// windowMemoryStatusProblemMaxRunes bounds the last problem shown in the status line.
	windowMemoryStatusProblemMaxRunes = 120
)

const (
	MENU_TOGGLE_WINDOW_MEMORY_REMEMBER_MOVES     = 40
	MENU_TOGGLE_WINDOW_MEMORY_RESTORE_AT_STARTUP = 41
	MENU_TOGGLE_WINDOW_MEMORY_RESTORE_REMATCHED  = 42
)

// menuEscape makes s safe as a menu item's text: '&' would otherwise turn the next character into a mnemonic.
func menuEscape(s string) string { return strings.ReplaceAll(s, "&", "&&") }

// windowMemoryStatusText is the greyed status line: what the feature is doing right now.
func windowMemoryStatusText() string {
	m := windowMemory
	switch {
	case !windowMemoryEnabled.Load():
		return "Window position memory: off"
	case m == nil || !m.ready:
		return "Window position memory: not running (its files couldn't be read at startup, see the log)"
	}
	st := m.status()
	text := fmt.Sprintf("Window position memory: %d rule(s), %d remembered spot(s), %d window(s) tracked now", st.Rules, st.Slots, st.Claimed)
	if st.Problems > 0 {
		text += fmt.Sprintf("; %d problem(s) so far, last: %s", st.Problems, truncateRunes(st.LastProblem, windowMemoryStatusProblemMaxRunes))
	}
	return text
}

// appendWindowMemoryMenuItems adds the feature's items to the systray menu being built.
func appendWindowMemoryMenuItems(hMenu windows.Handle) {
	off := !windowMemoryEnabled.Load()
	appendToggleMenuItem(hMenu, MENU_TOGGLE_WINDOW_MEMORY,
		"Remember the position, size and maximized/minimized state of the windows you registered (winkey+LMB drag, then RMB) and put them back when they appear (off = stops it right away)",
		windowMemoryEnabled.Load(), false)
	appendToggleMenuItem(hMenu, MENU_TOGGLE_WINDOW_MEMORY_MAXIMIZED,
		"Window memory: restore a remembered maximized state (off = such a window is restored as a normal one)",
		windowMemoryTrackMaximized.Load(), off)
	appendToggleMenuItem(hMenu, MENU_TOGGLE_WINDOW_MEMORY_MINIMIZED,
		"Window memory: restore a remembered minimized state (off by default: re-minimizing windows at startup would hide them)",
		windowMemoryTrackMinimized.Load(), off)
	appendToggleMenuItem(hMenu, MENU_TOGGLE_WINDOW_MEMORY_DUPLICATES,
		"Window memory: remember identical windows (eg. two Notepads) separately, one spot each (off = a rule remembers one window only)",
		windowMemoryTrackDuplicates.Load(), off)
	appendToggleMenuItem(hMenu, MENU_TOGGLE_WINDOW_MEMORY_REMEMBER_MOVES,
		"Window memory: remember where you move/resize registered windows (off = only the place they had when registered is remembered and restored whenever they appear; to remember a new place, un-register and register the window again)",
		windowMemoryRememberMoves.Load(), off)
	appendToggleMenuItem(hMenu, MENU_TOGGLE_WINDOW_MEMORY_RESTORE_AT_STARTUP,
		"Window memory: also put the windows that are already open when winbollocks starts (or this feature is switched on) back at their remembered place (off = they are left where they are)",
		windowMemoryRestoreAtStartup.Load(), off)
	appendToggleMenuItem(hMenu, MENU_TOGGLE_WINDOW_MEMORY_RESTORE_REMATCHED,
		"Window memory: also put a window back at its remembered place when it matches its rule again after its title changed away and back (off = it is left where it is; a window that appears new is always restored)",
		windowMemoryRestoreRematched.Load(), off)
	appendMenuChecked(hMenu, wincoe.MF_STRING|wincoe.MF_GRAYED|wincoe.MF_DISABLED, MENU_WINDOW_MEMORY_STATUS, menuEscape(windowMemoryStatusText()))
	appendMenuChecked(hMenu, wincoe.MF_STRING, MENU_OPEN_CONFIG_FOLDER, "Open the config folder (settings, window rules and remembered positions)")
	appendMenuChecked(hMenu, wincoe.MF_STRING, MENU_OPEN_LOG_FOLDER, "Open the log folder")
}

// configFolderPath is the absolute directory of the settings, rules and state files (the config directory, see configdir.go).
func configFolderPath() (string, error) {
	abs, err := filepath.Abs(windowRulesFilePath)
	if err != nil {
		return "", fmt.Errorf("configFolderPath: making %q absolute: %w", windowRulesFilePath, err)
	}
	return filepath.Dir(abs), nil
}

// logFolderPath is the absolute directory of the log file: of the open one, else of where it would be created.
func logFolderPath() (string, error) {
	name, _ := currentLogFilePath() // the warning, if any, was already reported when the log file was opened
	if lf := logFile.Load(); lf != nil {
		name = lf.Name()
	}
	abs, err := filepath.Abs(name)
	if err != nil {
		return "", fmt.Errorf("logFolderPath: making %q absolute: %w", name, err)
	}
	return filepath.Dir(abs), nil
}

// openFolderAsync opens the folder folder() names in Explorer from a goroutine (OpenFolderInExplorer stats the path,
// which can block on a dead network path, and this runs on the main thread). what is only used in messages.
func openFolderAsync(what string, folder func() (string, error)) {
	dir, err := folder()
	if err != nil {
		logf("openFolderAsync: the %s folder: %v", what, err)
		showTrayInfo(selfName, truncateRunes(fmt.Sprintf("Can't open the %s folder: %v", what, err), noticeMaxRunes))
		return
	}
	go func() {
		defer func() {
			if r := recover(); r != nil {
				logf("openFolderAsync: panic while opening the %s folder %q, recovered: %v\n%s", what, dir, r, debug.Stack())
			}
		}()
		if openErr := wincoe.OpenFolderInExplorer(dir); openErr != nil {
			logf("openFolderAsync: couldn't open the %s folder %q: %v", what, dir, openErr)
			showTrayInfo(selfName, truncateRunes(fmt.Sprintf("Couldn't open the %s folder: %v", what, openErr), noticeMaxRunes))
		}
	}()
}

// applyWindowMemoryEnabled makes the running state follow windowMemoryEnabled: starts or stops the feature right away.
// Main thread only.
func applyWindowMemoryEnabled() {
	if windowMemoryEnabled.Load() {
		startWindowMemory()
		return
	}
	stopWindowMemory()
}

// handleWindowMemoryMenuCommand runs the systray command cmd (one of the ids above). Main thread only.
func handleWindowMemoryMenuCommand(cmd uint32) {
	switch cmd {
	case MENU_TOGGLE_WINDOW_MEMORY:
		toggleAndPersist(&windowMemoryEnabled)
		applyWindowMemoryEnabled()
	case MENU_TOGGLE_WINDOW_MEMORY_MAXIMIZED:
		toggleAndPersist(&windowMemoryTrackMaximized)
	case MENU_TOGGLE_WINDOW_MEMORY_MINIMIZED:
		toggleAndPersist(&windowMemoryTrackMinimized)
	case MENU_TOGGLE_WINDOW_MEMORY_DUPLICATES:
		toggleAndPersist(&windowMemoryTrackDuplicates)
	case MENU_TOGGLE_WINDOW_MEMORY_REMEMBER_MOVES:
		toggleAndPersist(&windowMemoryRememberMoves)
	case MENU_TOGGLE_WINDOW_MEMORY_RESTORE_AT_STARTUP:
		toggleAndPersist(&windowMemoryRestoreAtStartup)
	case MENU_TOGGLE_WINDOW_MEMORY_RESTORE_REMATCHED:
		toggleAndPersist(&windowMemoryRestoreRematched)
	case MENU_OPEN_CONFIG_FOLDER:
		openFolderAsync("config", configFolderPath)
	case MENU_OPEN_LOG_FOLDER:
		openFolderAsync("log", logFolderPath)
	default:
		logf("handleWindowMemoryMenuCommand: unexpected menu command %d", cmd)
	}
}
