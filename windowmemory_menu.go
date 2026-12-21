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

// Window position memory, part 12: the SYSTRAY MENU items (what's left in the menu of it: its settings are in the
// settings window, see settings_window.go). main.go's menu ids are 1, 2 and 19, these are 37-39.
const (
	MENU_WINDOW_MEMORY_STATUS = 37
	MENU_OPEN_CONFIG_FOLDER   = 38
	MENU_OPEN_LOG_FOLDER      = 39

	// windowMemoryStatusProblemMaxRunes bounds the last problem shown in the status line.
	windowMemoryStatusProblemMaxRunes = 120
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
	case MENU_OPEN_CONFIG_FOLDER:
		openFolderAsync("config", configFolderPath)
	case MENU_OPEN_LOG_FOLDER:
		openFolderAsync("log", logFolderPath)
	default:
		logf("handleWindowMemoryMenuCommand: unexpected menu command %d", cmd)
	}
}
