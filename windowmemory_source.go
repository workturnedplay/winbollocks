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
	"errors"
	"fmt"

	"golang.org/x/sys/windows"

	"github.com/workturnedplay/wincoe"
)

var (
	errZOrderWalkTooLong      = errors.New("the top-level window walk exceeded its step limit")
	errBadLimit               = errors.New("invalid limit")
	errProcessTimesUnreadable = errors.New("the start time of the window's process can't be read")
)

// windowSource is how the window memory manager sees the system: everything it reads, nothing it changes, so
// the manager's logic can be unit tested with fake windows. The real one is win32WindowSource. None of the real
// reads message the target window (see windowmemory_win32.go's header), so a hung window can't stall the caller.
type windowSource interface {
	// topLevelWindows returns the VISIBLE top-level windows, top of the z-order first. If exactly limit windows
	// are returned the list may have been cut off. On a walk error the windows found so far are returned together
	// with the error.
	topLevelWindows(limit int) ([]windows.Handle, error)

	class(hwnd windows.Handle) (string, error)
	exeName(hwnd windows.Handle) (string, error)
	title(hwnd windows.Handle) (string, error)
	snapshot(hwnd windows.Handle) (windowSnapshot, error)

	isAlive(hwnd windows.Handle) bool

	// isOwn reports whether the window belongs to winbollocks itself (tray, overlays...): never remembered.
	isOwn(hwnd windows.Handle) bool

	// processID returns the id of the window's process, to notice a reused HWND.
	processID(hwnd windows.Handle) (uint32, error)

	// root returns the top-level window hwnd belongs to (itself if it is one).
	root(hwnd windows.Handle) (windows.Handle, error)

	isVisible(hwnd windows.Handle) bool

	// startOrder orders windows of equal merit, lower first: the start time of the window's process, so the
	// older process wins a tie when windows are paired with slots, see assignSlots.
	startOrder(hwnd windows.Handle) (uint64, error)

	layout() (layoutKey, []monitorGeometry, error)
}

// forEachTopLevelWindow calls fn for every top-level window (hidden ones included), top of the z-order first,
// until fn returns true. The walk is bounded by maxZOrderWalkSteps.
func forEachTopLevelWindow(fn func(hwnd windows.Handle) (stop bool)) error {
	hwnd, res := wincoe.GetTopWindow(0)
	if res.Failed() {
		return fmt.Errorf("forEachTopLevelWindow: GetTopWindow(0) failed: %w", res.Err)
	}
	for steps := 0; hwnd != 0; steps++ {
		if steps >= maxZOrderWalkSteps {
			return fmt.Errorf("forEachTopLevelWindow: more than %d windows: %w", maxZOrderWalkSteps, errZOrderWalkTooLong)
		}
		if fn(hwnd) {
			return nil
		}
		next, err := wincoe.GetRelatedWindow(hwnd, wincoe.GW_HWNDNEXT)
		if err != nil {
			return fmt.Errorf("forEachTopLevelWindow: %w", err)
		}
		hwnd = next
	}
	return nil
}

// filetimeToUint64 packs a FILETIME into the 64-bit count of 100ns ticks it is.
func filetimeToUint64(ft windows.Filetime) uint64 {
	return uint64(ft.HighDateTime)<<32 | uint64(ft.LowDateTime)
}

// processCreationOrder is the creation time of process pid as a sortable number.
func processCreationOrder(pid uint32) (uint64, error) {
	hProc, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return 0, fmt.Errorf("processCreationOrder: OpenProcess(PID %d) failed: %w: %w", pid, errProcessTimesUnreadable, err)
	}
	defer closeHandleLogged(&hProc, "processCreationOrder:OpenProcess hProc")

	var creation, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(hProc, &creation, &exit, &kernel, &user); err != nil {
		return 0, fmt.Errorf("processCreationOrder: GetProcessTimes(PID %d) failed: %w: %w", pid, errProcessTimesUnreadable, err)
	}
	return filetimeToUint64(creation), nil
}

// win32WindowSource is the windowSource that reads the real system.
type win32WindowSource struct{}

func (win32WindowSource) topLevelWindows(limit int) ([]windows.Handle, error) {
	if limit < 1 {
		return nil, fmt.Errorf("topLevelWindows: limit %d: %w", limit, errBadLimit)
	}
	var out []windows.Handle
	err := forEachTopLevelWindow(func(hwnd windows.Handle) bool {
		if !wincoe.IsWindowVisible(hwnd) { // cheapest check first: most windows in the list are hidden
			return false
		}
		out = append(out, hwnd)
		return len(out) >= limit
	})
	if err != nil {
		return out, fmt.Errorf("topLevelWindows: %w", err)
	}
	return out, nil
}

func (win32WindowSource) class(hwnd windows.Handle) (string, error) {
	return readWindowClass(hwnd)
}

func (win32WindowSource) exeName(hwnd windows.Handle) (string, error) {
	return readWindowExeName(hwnd)
}

func (win32WindowSource) title(hwnd windows.Handle) (string, error) {
	title, err := readWindowTitle(hwnd)
	if err != nil {
		return "", fmt.Errorf("title: %w: %w", errWindowTitleUnreadable, err)
	}
	return title, nil
}

func (win32WindowSource) snapshot(hwnd windows.Handle) (windowSnapshot, error) {
	return readWindowSnapshot(hwnd)
}

func (win32WindowSource) isAlive(hwnd windows.Handle) bool { return wincoe.IsWindow(hwnd) }

func (win32WindowSource) isOwn(hwnd windows.Handle) bool { return isOwnWindow(hwnd) }

func (win32WindowSource) processID(hwnd windows.Handle) (uint32, error) {
	pid, err := readWindowPID(hwnd)
	if err != nil {
		return 0, fmt.Errorf("processID: %w", err)
	}
	return pid, nil
}

func (win32WindowSource) root(hwnd windows.Handle) (windows.Handle, error) {
	top, err := wincoe.GetAncestorChecked(hwnd, wincoe.GA_ROOT)
	if err != nil {
		return 0, fmt.Errorf("root: %w", err)
	}
	return top, nil
}

func (win32WindowSource) isVisible(hwnd windows.Handle) bool { return wincoe.IsWindowVisible(hwnd) }

func (win32WindowSource) startOrder(hwnd windows.Handle) (uint64, error) {
	pid, err := readWindowPID(hwnd)
	if err != nil {
		return 0, fmt.Errorf("startOrder: %w: %w", errProcessTimesUnreadable, err)
	}
	order, err := processCreationOrder(pid)
	if err != nil {
		return 0, fmt.Errorf("startOrder: %w", err)
	}
	return order, nil
}

func (win32WindowSource) layout() (layoutKey, []monitorGeometry, error) {
	return currentLayout()
}
