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
	"slices"

	"golang.org/x/sys/windows"

	"github.com/workturnedplay/wincoe"
)

// Window position memory, part 13: OWNED WINDOWS (dialogs). A window that has an owner (GW_OWNER, eg. a Save As dialog)
// remembers, next to its absolute rect, where it sits relative to the top-left of its owner's rect (ownerOffset), so that
// when its owner is somewhere else the next time, the dialog comes up at the same place relative to it. The absolute rect
// stays as the fallback for when the owner isn't there (or isn't usable: hidden or minimized). Owners are put back before
// the windows they own, see restorePass.ownerAdjustedTarget.

// errInvalidOwnerOffset is wrapped by everything that refuses an owner offset (see validateOwnerOffset).
var errInvalidOwnerOffset = errors.New("invalid owner offset")

// maxOwnerRestoreWaits bounds how often (every restoreBusyRetryDelay) a restore waits for its owner's own restore: that
// one ends after a bounded number of attempts too, this only guards against it never ending.
const maxOwnerRestoreWaits = 40

// ownerOffset is where a window sat relative to its owner when its placement was remembered. The zero value (Valid false)
// means the window had no usable owner: only the absolute rect counts then.
type ownerOffset struct {
	Valid bool

	// DX/DY are the window's Left/Top minus its owner's Left/Top.
	DX, DY int32

	// SameMonitor: the window and its owner were on the same monitor, so a restored window is kept on its owner's monitor.
	SameMonitor bool
}

// ownerInfo is what windowSource.ownerOf says about a window's owner. The zero value means "no usable owner".
type ownerInfo struct {
	Hwnd    windows.Handle
	Rect    wincoe.RECT // GetWindowRect of the owner
	Monitor wincoe.RECT // the full rect of the monitor the owner is on
}

// ownerStateJSON is the optional "owner" object of a state file's layout entry. Absent means no owner offset, so files
// written before this existed still read, and the state file version stays 1.
type ownerStateJSON struct {
	DX          int32 `json:"dx"`
	DY          int32 `json:"dy"`
	SameMonitor bool  `json:"same_monitor"`
}

func ownerToJSON(o ownerOffset) *ownerStateJSON {
	if !o.Valid {
		return nil
	}
	return &ownerStateJSON{DX: o.DX, DY: o.DY, SameMonitor: o.SameMonitor}
}

func ownerFromJSON(j *ownerStateJSON) ownerOffset {
	if j == nil {
		return ownerOffset{}
	}
	return ownerOffset{Valid: true, DX: j.DX, DY: j.DY, SameMonitor: j.SameMonitor}
}

// validateOwnerOffset rejects an offset that carries data without being valid, and absurd offsets (same bound as
// rect coordinates, see validateRect).
func validateOwnerOffset(o ownerOffset) error {
	if !o.Valid {
		if o != (ownerOffset{}) {
			return fmt.Errorf("validateOwnerOffset: %+v is not valid but carries data: %w", o, errInvalidOwnerOffset)
		}
		return nil
	}
	if absInt64(int64(o.DX)) > maxSaneRectCoord || absInt64(int64(o.DY)) > maxSaneRectCoord {
		return fmt.Errorf("validateOwnerOffset: offset (%d,%d) is out of range: %w", o.DX, o.DY, errInvalidOwnerOffset)
	}
	return nil
}

// ownerOffsetBetween is the offset of a window at rect from its owner at ownerRect; the zero value if it is out of range.
func ownerOffsetBetween(rect, ownerRect wincoe.RECT, sameMonitor bool) ownerOffset {
	dx := int64(rect.Left) - int64(ownerRect.Left)
	dy := int64(rect.Top) - int64(ownerRect.Top)
	if absInt64(dx) > maxSaneRectCoord || absInt64(dy) > maxSaneRectCoord {
		return ownerOffset{}
	}
	return ownerOffset{Valid: true, DX: toInt32Clamped(dx), DY: toInt32Clamped(dy), SameMonitor: sameMonitor}
}

// ownerRelativeTarget is where a window of the size of stored belongs when it remembers o and its owner is as owner
// says: at the owner's top-left plus the offset, then fitted onto the monitors (only the owner's own if o.SameMonitor
// and that monitor is among mons), see fitRectToMonitors. adjusted says whether the fit had to change anything.
func ownerRelativeTarget(stored wincoe.RECT, o ownerOffset, owner ownerInfo, mons []monitorGeometry) (fitted wincoe.RECT, adjusted bool, err error) {
	if err = validateOwnerOffset(o); err != nil {
		return wincoe.RECT{}, false, fmt.Errorf("ownerRelativeTarget: %w", err)
	}
	if !o.Valid {
		return wincoe.RECT{}, false, fmt.Errorf("ownerRelativeTarget: no owner offset: %w", errInvalidOwnerOffset)
	}
	w, h := rectW(stored), rectH(stored)
	left := int64(owner.Rect.Left) + int64(o.DX)
	top := int64(owner.Rect.Top) + int64(o.DY)
	want := wincoe.RECT{
		Left:   toInt32Clamped(left),
		Top:    toInt32Clamped(top),
		Right:  toInt32Clamped(left + w),
		Bottom: toInt32Clamped(top + h),
	}
	candidates := mons
	if o.SameMonitor {
		if i := slices.IndexFunc(mons, func(mg monitorGeometry) bool { return mg.Rect == owner.Monitor }); i >= 0 {
			candidates = mons[i : i+1]
		}
	}
	fitted, adjusted, err = fitRectToMonitors(want, candidates)
	if err != nil {
		return wincoe.RECT{}, false, fmt.Errorf("ownerRelativeTarget: %w", err)
	}
	return fitted, adjusted, nil
}

/* ---------------- The manager's side ---------------- */

// ownerOffsetOf is the owner offset of the window hwnd, which is at rect: the zero value (and no error) if it has no
// usable owner.
func (m *windowMemoryManager) ownerOffsetOf(hwnd windows.Handle, rect wincoe.RECT) (ownerOffset, error) {
	oi, err := m.src.ownerOf(hwnd)
	if err != nil {
		return ownerOffset{}, fmt.Errorf("ownerOffsetOf: %w", err)
	}
	if oi.Hwnd == 0 {
		return ownerOffset{}, nil
	}
	mon, err := m.src.monitorRect(hwnd)
	if err != nil {
		return ownerOffset{}, fmt.Errorf("ownerOffsetOf: %w", err)
	}
	return ownerOffsetBetween(rect, oi.Rect, mon == oi.Monitor), nil
}

// ownerAdjustedTarget refines target for a window whose remembered placement has an owner offset: the rect becomes the
// owner's current rect plus the offset (see ownerRelativeTarget), and target.Adjusted is then about that fit. A window
// whose owner isn't there (usable) now keeps its absolute target. deferred is true when the owner is itself waiting for
// its own restore: this one is then retried a moment later (at most maxOwnerRestoreWaits times), so that owners are put
// back before the windows they own.
func (p *restorePass) ownerAdjustedTarget(hwnd windows.Handle, cl *claimState, target restoreTarget, mons []monitorGeometry) (adjusted restoreTarget, deferred bool, err error) {
	o := target.Placement.Owner
	if !o.Valid {
		return target, false, nil
	}
	m, pr := p.m, cl.restore
	oi, err := m.src.ownerOf(hwnd)
	if err != nil {
		return target, false, fmt.Errorf("ownerAdjustedTarget: %w", err)
	}
	if oi.Hwnd == 0 {
		return target, false, nil // no usable owner now: the absolute rect
	}
	if oc, claimed := m.claims[oi.Hwnd]; claimed && oc.restore != nil && pr.ownerWaits < maxOwnerRestoreWaits {
		pr.ownerWaits++
		pr.due = p.now.Add(restoreBusyRetryDelay)
		return target, true, nil
	}
	rect, fitAdjusted, err := ownerRelativeTarget(target.Placement.Rect, o, oi, mons)
	if err != nil {
		return target, false, fmt.Errorf("ownerAdjustedTarget: %w", err)
	}
	target.Placement.Rect = rect
	target.Adjusted = fitAdjusted
	return target, false, nil
}