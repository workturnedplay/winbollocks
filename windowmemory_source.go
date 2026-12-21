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
	"sync/atomic"

	"golang.org/x/sys/windows"

	"github.com/workturnedplay/wincoe"
)

var (
	errZOrderWalkTooLong      = errors.New("the top-level window walk exceeded its step limit")
	errBadLimit               = errors.New("invalid limit")
	errProcessTimesUnreadable = errors.New("the start time of the window's process can't be read")
	errWindowThreadUnreadable = errors.New("the GUI state of the window's thread can't be read")
)

// windowSource is how the window memory manager sees the system: everything it reads, plus the few writes the
// restore executor makes (ping, setRect, showAsync), so the manager's logic can be unit tested with fake windows.
// The real one is win32WindowSource. None of the real reads message the target window (see windowmemory_win32.go's
// header), so a hung window can't stall the caller; the writes do reach the target's thread, which is why the
// restore pings the window right before writing to it.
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
	// The one exception is the settings window (see isInternalOwnWindow): an ordinary window that can be registered.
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

	// ping returns an error if the window's thread doesn't answer a harmless message in time (hung). It blocks up to
	// HungWindowTimeout, so callers budget their pings. Every write below is only issued after a successful ping.
	ping(hwnd windows.Handle) error

	// setRect asks for the window to be put at r (a GetWindowRect-style rect, invisible borders included), with
	// no z-order change and no activation. ASYNC: it is posted to the window's thread, so a nil error only means
	// "posted", and posted requests run in order.
	setRect(hwnd windows.Handle, r wincoe.RECT) error

	// showAsync posts a ShowWindow command (wincoe.SW_RESTORE, SW_MAXIMIZE, SW_SHOWMINNOACTIVE) to the window's
	// thread, ordered after the setRect requests posted before it.
	showAsync(hwnd windows.Handle, cmd int32) error

	// monitorRect returns the full rect of the monitor the window is on (the nearest one if it is on none).
	monitorRect(hwnd windows.Handle) (wincoe.RECT, error)

	// ownerOf returns the owner of the window (GW_OWNER, eg. what a dialog belongs to), its rect and its monitor. The
	// zero value and a nil error mean that there is no usable owner: none, or one that is hidden or minimized (its rect
	// would mean nothing); an error means the owner couldn't be read.
	ownerOf(hwnd windows.Handle) (ownerInfo, error)

	// hasActiveGesture reports whether one of our own move/resize gestures is active on the window.
	hasActiveGesture(hwnd windows.Handle) bool

	// gestureStarts returns how many gestures were ever started, so that a gesture that started and ended between
	// two readings is noticed too.
	gestureStarts() uint64

	// inMoveSizeLoop reports whether the window's thread is inside a modal move/size loop, ie. the user is dragging
	// its title bar or border (the window is then changing under the user's hand, and a maximized one has already
	// been restored by the system): such a window is not sampled until the loop is over.
	inMoveSizeLoop(hwnd windows.Handle) (bool, error)
}

// restoreSwpFlags are the SetWindowPos flags of a restore write: position and size only, async so that a busy
// target can't block the main thread.
const restoreSwpFlags = wincoe.SWP_NOZORDER | wincoe.SWP_NOACTIVATE | wincoe.SWP_ASYNCWINDOWPOS

// gestureStartCount is bumped (by the hook thread) every time a move/resize gesture starts, see
// windowSource.gestureStarts.
var gestureStartCount atomic.Uint64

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

// win32WindowSource is the windowSource that reads (and, for the restore executor, writes) the real system.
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

func (win32WindowSource) isOwn(hwnd windows.Handle) bool { return isInternalOwnWindow(hwnd) }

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

func (win32WindowSource) ping(hwnd windows.Handle) error {
	if err := wincoe.PingWindow(hwnd, HungWindowTimeout); err != nil {
		return fmt.Errorf("ping: %w", err)
	}
	return nil
}

func (win32WindowSource) setRect(hwnd windows.Handle, r wincoe.RECT) error {
	if err := validateRect(r); err != nil {
		return fmt.Errorf("setRect: HWND=0x%X: %w", hwnd, err)
	}
	if res := wincoe.SetWindowPos(hwnd, 0, r.Left, r.Top, toInt32Clamped(rectW(r)), toInt32Clamped(rectH(r)), restoreSwpFlags); res.Failed() {
		return fmt.Errorf("setRect: SetWindowPos(HWND=0x%X) failed: %w", hwnd, res.Err)
	}
	return nil
}

func (win32WindowSource) showAsync(hwnd windows.Handle, cmd int32) error {
	if res := wincoe.ShowWindowAsync(hwnd, cmd); res.Failed() {
		return fmt.Errorf("showAsync: ShowWindowAsync(HWND=0x%X, %d) failed: %w", hwnd, cmd, res.Err)
	}
	return nil
}

func (win32WindowSource) monitorRect(hwnd windows.Handle) (wincoe.RECT, error) {
	hMon := wincoe.MonitorFromWindow(hwnd, wincoe.MONITOR_DEFAULTTONEAREST)
	if hMon == 0 {
		return wincoe.RECT{}, fmt.Errorf("monitorRect: HWND=0x%X has no monitor: %w", hwnd, errNoMonitors)
	}
	var mi wincoe.MONITORINFO // GetMonitorInfo sets CbSize itself
	if res := wincoe.GetMonitorInfo(hMon, &mi); res.Failed() {
		return wincoe.RECT{}, fmt.Errorf("monitorRect: GetMonitorInfo(0x%X) for HWND=0x%X failed: %w", hMon, hwnd, res.Err)
	}
	return mi.RcMonitor, nil
}

func (s win32WindowSource) ownerOf(hwnd windows.Handle) (ownerInfo, error) {
	owner, err := wincoe.GetRelatedWindow(hwnd, wincoe.GW_OWNER)
	if err != nil {
		return ownerInfo{}, fmt.Errorf("ownerOf: %w", err)
	}
	if owner == 0 || !wincoe.IsWindowVisible(owner) || wincoe.IsIconic(owner) {
		return ownerInfo{}, nil
	}
	var r wincoe.RECT
	if res := wincoe.GetWindowRect(owner, &r); res.Failed() {
		return ownerInfo{}, fmt.Errorf("ownerOf: GetWindowRect(owner HWND=0x%X of HWND=0x%X) failed: %w", owner, hwnd, res.Err)
	}
	mon, err := s.monitorRect(owner)
	if err != nil {
		return ownerInfo{}, fmt.Errorf("ownerOf: %w", err)
	}
	return ownerInfo{Hwnd: owner, Rect: r, Monitor: mon}, nil
}

func (win32WindowSource) hasActiveGesture(hwnd windows.Handle) bool {
	s := activeSession.Load()
	return s != nil && s.targetWnd == hwnd
}

func (win32WindowSource) gestureStarts() uint64 { return gestureStartCount.Load() }

func (win32WindowSource) inMoveSizeLoop(hwnd windows.Handle) (bool, error) {
	if hwnd == 0 {
		return false, fmt.Errorf("inMoveSizeLoop: HWND is 0: %w", errWindowThreadUnreadable)
	}
	var pid uint32
	tid, tidRes := wincoe.GetWindowThreadProcessId(hwnd, &pid)
	if tidRes.Failed() {
		return false, fmt.Errorf("inMoveSizeLoop: GetWindowThreadProcessId(HWND=0x%X) failed: %w: %w", hwnd, errWindowThreadUnreadable, tidRes.Err)
	}
	var gti wincoe.GUITHREADINFO
	if infoRes := wincoe.GetGUIThreadInfo(tid, &gti); infoRes.Failed() {
		return false, fmt.Errorf("inMoveSizeLoop: GetGUIThreadInfo(thread %d of HWND=0x%X) failed: %w: %w", tid, hwnd, errWindowThreadUnreadable, infoRes.Err)
	}
	return gti.Flags&wincoe.GUI_INMOVESIZE != 0, nil
}
