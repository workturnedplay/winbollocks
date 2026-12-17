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
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/workturnedplay/wincoe"
)

// Window position memory, part 3: the thin Win32 ADAPTERS (no policy, no state): they turn what the OS says about
// a window or the monitors into the plain values the pure code in windowmemory_core.go/windowmemory_store.go
// works with. Everything here is a READ and none of it ever sends a message to the target window (only
// GetWindowPlacement/GetWindowRect/GetClassName/InternalGetWindowText/IsIconic and OpenProcess+
// QueryFullProcessImageName, all answered from kernel state), so a hung window can't stall the caller.

var (
	// errProcessNameUnreadable is wrapped when the exe of a window's process can't be determined (eg. a protected
	// or system process, or the window died): the user gets a dedicated notice for it, since such a window can't
	// be registered at all (a rule needs the exe name).
	errProcessNameUnreadable = errors.New("the name of the window's process can't be read")
	errWindowClassUnreadable = errors.New("the window's class name can't be read")
	errWindowTitleUnreadable = errors.New("the window's title can't be read")
	errWindowStateUnreadable = errors.New("the window's placement can't be read")
	errWindowPIDUnreadable   = errors.New("the window's process id can't be read")
)

// showCmdShowMinimized is SW_SHOWMINIMIZED, the WINDOWPLACEMENT.ShowCmd of a minimized window (wincoe has no such const).
const showCmdShowMinimized = 2

// showStateFromShowCmd maps WINDOWPLACEMENT.ShowCmd to the state that is remembered. GetWindowPlacement only
// documents reporting normal/minimized/maximized, anything else (incl. SW_HIDE of a never shown window) is "normal".
func showStateFromShowCmd(showCmd uint32) windowShowState {
	switch showCmd {
	case wincoe.SW_MAXIMIZE:
		return windowStateMaximized
	case showCmdShowMinimized, wincoe.SW_MINIMIZE, wincoe.SW_SHOWMINNOACTIVE:
		return windowStateMinimized
	default:
		return windowStateNormal
	}
}

/* ---------------- Identity ---------------- */

// readWindowClass returns hwnd's window class name.
func readWindowClass(hwnd windows.Handle) (string, error) {
	class, res := wincoe.GetClassName(hwnd)
	if res.Failed() {
		return "", fmt.Errorf("readWindowClass: GetClassName(HWND=0x%X) failed: %w: %w", hwnd, errWindowClassUnreadable, res.Err)
	}
	return class, nil
}

// readWindowPID returns the id of hwnd's process. Every failure wraps errWindowPIDUnreadable.
func readWindowPID(hwnd windows.Handle) (uint32, error) {
	if hwnd == 0 {
		return 0, fmt.Errorf("readWindowPID: HWND is 0: %w", errWindowPIDUnreadable)
	}
	var pid uint32
	if _, res := wincoe.GetWindowThreadProcessId(hwnd, &pid); res.Failed() {
		return 0, fmt.Errorf("readWindowPID: GetWindowThreadProcessId(HWND=0x%X) failed: %w: %w", hwnd, errWindowPIDUnreadable, res.Err)
	}
	if pid == 0 {
		return 0, fmt.Errorf("readWindowPID: HWND=0x%X reported PID 0: %w", hwnd, errWindowPIDUnreadable)
	}
	return pid, nil
}

// readWindowExeName returns the exe BASE name of hwnd's process. Every failure wraps errProcessNameUnreadable.
func readWindowExeName(hwnd windows.Handle) (string, error) {
	pid, err := readWindowPID(hwnd)
	if err != nil {
		return "", fmt.Errorf("readWindowExeName: %w: %w", errProcessNameUnreadable, err)
	}
	path, err := wincoe.ExePathFromPID(pid)
	if err != nil {
		return "", fmt.Errorf("readWindowExeName: HWND=0x%X, PID %d: %w: %w", hwnd, pid, errProcessNameUnreadable, err)
	}
	base := filepath.Base(path)
	if base == "" || base == "." || base == string(filepath.Separator) {
		return "", fmt.Errorf("readWindowExeName: HWND=0x%X, PID %d: no file name in the image path %q: %w", hwnd, pid, path, errProcessNameUnreadable)
	}
	return base, nil
}

// readWindowIdentity reads everything rules are matched against. The scan reads the class alone first (readWindowClass,
// against the rules' class set) and only then the exe and the title, this is for callers that need all three at once
// (eg. registering a window).
func readWindowIdentity(hwnd windows.Handle) (windowIdentity, error) {
	class, err := readWindowClass(hwnd)
	if err != nil {
		return windowIdentity{}, fmt.Errorf("readWindowIdentity: %w", err)
	}
	exe, err := readWindowExeName(hwnd)
	if err != nil {
		return windowIdentity{}, fmt.Errorf("readWindowIdentity: %w", err)
	}
	title, err := readWindowTitle(hwnd)
	if err != nil {
		return windowIdentity{}, fmt.Errorf("readWindowIdentity: HWND=0x%X: %w: %w", hwnd, errWindowTitleUnreadable, err)
	}
	return windowIdentity{Exe: exe, Class: class, Title: title}, nil
}

/* ---------------- Placement ---------------- */

// windowSnapshot is one reading of a window's remembered-worthy state.
type windowSnapshot struct {
	State windowShowState

	// Rect is the window's rect in screen coordinates (GetWindowRect, invisible borders included, exactly what
	// SetWindowPos wants back) while the window is normal. For a minimized or maximized window it is its
	// NORMAL-state rect from GetWindowPlacement instead, which is in "workspace" coordinates (relative to the work
	// area, so it only equals screen coordinates unless the taskbar is on the top or left); good enough for what it
	// is used for there (pairing windows with slots by proximity) but never to be applied.
	Rect wincoe.RECT

	// Fullscreen: the window (exclusive or borderless) covers its monitor. Such windows are ignored altogether,
	// State and Rect are then not to be trusted.
	Fullscreen bool
}

// placement is the snapshot as a windowPlacement.
func (s windowSnapshot) placement() windowPlacement {
	return windowPlacement{Rect: s.Rect, State: s.State}
}

// readWindowSnapshot reads hwnd's show state and rect, and whether it is fullscreen.
func readWindowSnapshot(hwnd windows.Handle) (windowSnapshot, error) {
	if hwnd == 0 {
		return windowSnapshot{}, fmt.Errorf("readWindowSnapshot: HWND is 0: %w", errWindowStateUnreadable)
	}
	var wp wincoe.WINDOWPLACEMENT
	wp.Length = uint32(unsafe.Sizeof(wp))
	if res := wincoe.GetWindowPlacement(hwnd, &wp); res.Failed() {
		return windowSnapshot{}, fmt.Errorf("readWindowSnapshot: GetWindowPlacement(HWND=0x%X) failed: %w: %w", hwnd, errWindowStateUnreadable, res.Err)
	}

	snap := windowSnapshot{State: showStateFromShowCmd(wp.ShowCmd)}
	if snap.State == windowStateNormal && wincoe.IsIconic(hwnd) {
		snap.State = windowStateMinimized // belt and braces: the WS_MINIMIZE style says so even if ShowCmd didn't
	}
	if snap.State == windowStateNormal {
		if res := wincoe.GetWindowRect(hwnd, &snap.Rect); res.Failed() {
			return windowSnapshot{}, fmt.Errorf("readWindowSnapshot: GetWindowRect(HWND=0x%X) failed: %w: %w", hwnd, errWindowStateUnreadable, res.Err)
		}
	} else {
		snap.Rect = wp.RcNormalPosition
	}
	if snap.State != windowStateMinimized { // a minimized window can't be fullscreen, don't pay for the check
		snap.Fullscreen = isWindowFullscreenOnMonitor(hwnd)
	}
	return snap, nil
}

/* ---------------- Monitors ---------------- */

// monitorGeometriesFrom converts the enumerated monitors. It is strict on purpose: a layout key computed from a
// partial or DPI-less list would name a different arrangement than the real one, and placements would then be
// remembered under (and restored from) the wrong key, so any monitor that couldn't be fully read is an error and
// the caller skips whatever it was going to do with the layout.
func monitorGeometriesFrom(infos []wincoe.MonitorInfo) ([]monitorGeometry, error) {
	if len(infos) == 0 {
		return nil, fmt.Errorf("monitorGeometriesFrom: %w", errNoMonitors)
	}
	out := make([]monitorGeometry, 0, len(infos))
	var errs []error
	for i, m := range infos {
		if m.DPIErr != nil {
			errs = append(errs, fmt.Errorf("monitor #%d (0x%X): %w", i, m.Handle, m.DPIErr))
			continue
		}
		out = append(out, monitorGeometry{Rect: m.Rect, Work: m.Work, DPI: m.DPI})
	}
	if len(errs) > 0 {
		return nil, fmt.Errorf("monitorGeometriesFrom: %w", errors.Join(errs...))
	}
	return out, nil
}

// currentMonitorGeometries reads the monitors as they are right now. During a display change the OS can briefly
// report nonsense or nothing at all, which comes out as an error: the caller retries once things settled.
func currentMonitorGeometries() ([]monitorGeometry, error) {
	infos, err := wincoe.EnumerateMonitors()
	if err != nil {
		if errors.Is(err, wincoe.ErrNoMonitors) {
			return nil, fmt.Errorf("currentMonitorGeometries: %w: %w", errNoMonitors, err)
		}
		return nil, fmt.Errorf("currentMonitorGeometries: %w", err)
	}
	mons, err := monitorGeometriesFrom(infos)
	if err != nil {
		return nil, fmt.Errorf("currentMonitorGeometries: %w", err)
	}
	return mons, nil
}

// currentLayout reads the monitors and the key of their arrangement.
func currentLayout() (layoutKey, []monitorGeometry, error) {
	mons, err := currentMonitorGeometries()
	if err != nil {
		return "", nil, fmt.Errorf("currentLayout: %w", err)
	}
	key, err := computeLayoutKey(mons)
	if err != nil {
		return "", nil, fmt.Errorf("currentLayout: %w", err)
	}
	return key, mons, nil
}
