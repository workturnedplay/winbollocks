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

package wincoe

import (
	"errors"
	"fmt"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	// MONITORINFOF_PRIMARY is MONITORINFO.DwFlags' bit for the primary monitor.
	MONITORINFOF_PRIMARY = 0x00000001

	// MDT_EFFECTIVE_DPI is GetDpiForMonitor's dpiType for the DPI the shell scales that monitor's UI by.
	MDT_EFFECTIVE_DPI = 0

	// maxEnumeratedMonitors bounds EnumerateMonitors, so a misbehaving driver can't make it collect forever.
	maxEnumeratedMonitors = 64
)

var (
	// ErrNoMonitors is wrapped by EnumerateMonitors' error when not a single monitor could be read.
	ErrNoMonitors = errors.New("no monitor could be enumerated")

	// ErrTooManyMonitors is wrapped by EnumerateMonitors' error when there were more than maxEnumeratedMonitors.
	ErrTooManyMonitors = errors.New("too many monitors")
)

var (
	procEnumDisplayMonitors = NewBoundProc4(User32, "EnumDisplayMonitors", CheckBool)

	// Lazy, like the other shcore.dll procs here: only callers that ask for DPI pay for loading shcore.dll.
	procGetDpiForMonitor = NewLazyBoundProc4(Shcore, "GetDpiForMonitor", CheckHRESULT)
)

// MonitorInfo describes one display monitor, in virtual-screen coordinates.
type MonitorInfo struct {
	Handle  windows.Handle
	Rect    RECT // the whole monitor
	Work    RECT // the part not covered by the taskbar etc.
	Primary bool

	// DPI is the effective DPI (x axis) of the monitor, or 0 if it couldn't be read, in which case DPIErr says why.
	DPI    uint32
	DPIErr error
}

// monitorEnumState collects what monitorEnumProc finds during one EnumerateMonitors call.
type monitorEnumState struct {
	monitors   []MonitorInfo
	errs       []error
	overflowed bool
}

var (
	// monitorEnumMu serializes EnumerateMonitors calls, because monitorEnumProc (a callback that Windows invokes
	// synchronously, on the calling thread, from inside EnumDisplayMonitors) can only reach its collector via
	// this package variable: windows.NewCallback trampolines are never freed, so a callback must be created
	// once, not per call, and a Go pointer must not be smuggled through the dwData integer.
	monitorEnumMu  sync.Mutex
	monitorEnumCur *monitorEnumState // only non-nil while monitorEnumMu is held

	monitorEnumCallback = windows.NewCallback(monitorEnumProc)
)

// monitorEnumProc is the MONITORENUMPROC. It never panics across the OS boundary (a panic is recovered into the
// collector's errors) and always returns TRUE (keep enumerating), so that EnumDisplayMonitors reporting FALSE
// can only mean that it really failed.
func monitorEnumProc(hMonitor, _ /*hdc*/, _ /*lprcMonitor*/, _ /*dwData*/ uintptr) (keepEnumerating uintptr) {
	keepEnumerating = 1
	st := monitorEnumCur
	if st == nil {
		return keepEnumerating // can't happen: EnumerateMonitors sets it before enumerating
	}
	defer func() {
		if r := recover(); r != nil {
			if e, ok := r.(error); ok {
				st.errs = append(st.errs, fmt.Errorf("monitorEnumProc: panic while reading monitor 0x%X: %w", hMonitor, e))
			} else {
				st.errs = append(st.errs, fmt.Errorf("monitorEnumProc: panic while reading monitor 0x%X: %v", hMonitor, r))
			}
		}
	}()

	if len(st.monitors) >= maxEnumeratedMonitors {
		st.overflowed = true
		return keepEnumerating
	}

	h := windows.Handle(hMonitor)
	var mi MONITORINFO // GetMonitorInfo sets CbSize itself
	if res := GetMonitorInfo(h, &mi); res.Failed() {
		st.errs = append(st.errs, fmt.Errorf("monitorEnumProc: GetMonitorInfo(0x%X) failed, skipping that monitor: %w", hMonitor, res.Err))
		return keepEnumerating
	}
	m := MonitorInfo{
		Handle:  h,
		Rect:    mi.RcMonitor,
		Work:    mi.RcWork,
		Primary: mi.DwFlags&MONITORINFOF_PRIMARY != 0,
	}
	var dpiX, dpiY uint32
	if res := GetDpiForMonitor(h, MDT_EFFECTIVE_DPI, &dpiX, &dpiY); res.Failed() {
		m.DPIErr = fmt.Errorf("GetDpiForMonitor(0x%X) failed: %w", hMonitor, res.Err)
	} else {
		m.DPI = dpiX
	}
	st.monitors = append(st.monitors, m)
	return keepEnumerating
}

// GetDpiForMonitor retrieves the DPI of a monitor. dpiType is one of the MDT_* constants.
func GetDpiForMonitor(hMonitor windows.Handle, dpiType uint32, dpiX, dpiY *uint32) WinResult {
	return procGetDpiForMonitor.Call(
		uintptr(hMonitor),
		uintptr(dpiType),
		uintptr(unsafe.Pointer(dpiX)),
		uintptr(unsafe.Pointer(dpiY)),
	)
}

// EnumerateMonitors lists the display monitors, in the order the OS reports them (callers that need a stable
// order must sort).
//
// The returned error is non-nil if ANYTHING went wrong (a monitor that couldn't be read is skipped, more than
// maxEnumeratedMonitors are cut off, no monitor at all wraps ErrNoMonitors); the monitors that could be read are
// returned anyway, so a caller that can live with a partial list may use them, but must report the error.
// A monitor whose DPI couldn't be read is NOT an error here: it has DPI 0 and DPIErr set.
//
// The DPI values are only meaningful (unvirtualized) for a per-monitor DPI-aware process, see InitDPIAwareness.
func EnumerateMonitors() ([]MonitorInfo, error) {
	st := &monitorEnumState{}
	res := func() WinResult {
		monitorEnumMu.Lock()
		defer monitorEnumMu.Unlock()
		monitorEnumCur = st
		defer func() { monitorEnumCur = nil }() // runs before the unlock above
		// hdc=0: the whole virtual screen; lprcClip=NULL: no clipping rect; dwData is unused, see monitorEnumMu.
		return procEnumDisplayMonitors.Call(0, 0, monitorEnumCallback, 0)
	}()

	var errs []error
	if res.Failed() {
		errs = append(errs, fmt.Errorf("EnumerateMonitors: EnumDisplayMonitors failed: %w", res.Err))
	}
	errs = append(errs, st.errs...)
	if st.overflowed {
		errs = append(errs, fmt.Errorf("EnumerateMonitors: more than %d monitors, ignoring the rest: %w", maxEnumeratedMonitors, ErrTooManyMonitors))
	}
	if len(st.monitors) == 0 {
		errs = append(errs, fmt.Errorf("EnumerateMonitors: %w", ErrNoMonitors))
	}
	if len(errs) == 0 {
		return st.monitors, nil
	}
	return st.monitors, fmt.Errorf("EnumerateMonitors: %w", errors.Join(errs...))
}
