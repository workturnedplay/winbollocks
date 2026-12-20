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
	"sync/atomic"
	"time"

	"github.com/workturnedplay/wincoe"
)

// Window position memory, part 10: LAYOUT CHANGES. When monitors are plugged/unplugged, the resolution or DPI changes,
// the system resumes from sleep, or a remote session connects, the system shoves windows around. That must not be
// recorded as the user's doing (under the old layout key or the new one), so every trigger starts (or slides) a QUIET
// PERIOD during which nothing is restored, sampled or claimed. Once the monitors have been stable for
// layoutQuietPeriod, the layout is read again (settleLayout) and every claimed window is put back in line with it:
// its sampler baseline is forgotten and a fresh restore is scheduled (restoreTargetFor then picks the placement
// remembered for the new layout, or fits the most recent one onto the new monitors; a window already in place is a
// cheap no-op). Everything here runs on the MAIN thread.
//
// Triggers: WM_DISPLAYCHANGE, WM_SETTINGCHANGE(SPI_SETWORKAREA), WM_POWERBROADCAST resume, WM_DPICHANGED (all
// broadcast to top-level windows, which the hidden main message window is), the session connect/disconnect/unlock
// notifications, and watchLayout: the periodic scan also compares the layout key, since WM_DPICHANGED is unreliable
// for a hidden window and a change can come without any of the others.

const (
	// windowLayoutTimerID is the main message window timer id of the layout settle timer; 1-8 are taken, see windowmemory_scan.go.
	windowLayoutTimerID = 9

	// layoutQuietPeriod is how long the monitors must have been left alone before windows are put back (sliding).
	layoutQuietPeriod = 1500 * time.Millisecond

	// layoutSettleRetryDelay is how long to wait before reading the layout again if that failed at the end of the quiet period.
	layoutSettleRetryDelay = time.Second

	// maxLayoutSettleFailures is how many unreadable layouts in a row end the attempt to settle one change.
	maxLayoutSettleFailures = 5

	// windowLayoutMinTickMs/windowLayoutMaxTickMs clamp what the layout timer is armed with.
	windowLayoutMinTickMs = 50
	windowLayoutMaxTickMs = 60_000
)

var (
	windowLayoutTimerArmed atomic.Bool

	lastSlowLayoutWatchLogTime atomic.Int64
)

// layoutReport is what the layout handling did in one pass.
type layoutReport struct {
	Settled   bool      // the quiet period ended and the claimed windows were put back in line
	Layout    layoutKey // the layout it settled on
	Previous  layoutKey // the layout that was settled on before ("" if unknown)
	Resettled int       // claims whose window got a fresh restore
	Retrying  bool      // the layout couldn't be read, the quiet period was extended
	GaveUp    bool      // the layout couldn't be read maxLayoutSettleFailures times in a row
	Problems  []error   // only the failures not already reported by an earlier pass
}

/* ---------------- Pure helpers ---------------- */

// durationToTimerMs is d as a timer interval in milliseconds, clamped to the range the layout timer is armed with.
func durationToTimerMs(d time.Duration) uint32 {
	ms := min(max(d.Milliseconds(), windowLayoutMinTickMs), windowLayoutMaxTickMs)
	return uint32(ms) // #nosec G115 -- clamped just above
}

// powerResumeEventName names the WM_POWERBROADCAST event wParam if it says the system woke up (windows may have been
// shoved around); ok is false for every other event.
func powerResumeEventName(wParam uintptr) (name string, ok bool) {
	switch wParam {
	case wincoe.PBT_APMRESUMEAUTOMATIC:
		return "PBT_APMRESUMEAUTOMATIC", true
	case wincoe.PBT_APMRESUMESUSPEND:
		return "PBT_APMRESUMESUSPEND", true
	case wincoe.PBT_APMRESUMECRITICAL:
		return "PBT_APMRESUMECRITICAL", true
	}
	return "", false
}

// isWorkAreaSettingChange reports whether the WM_SETTINGCHANGE wParam is the work area one (the only setting that matters here).
func isWorkAreaSettingChange(wParam uintptr) bool { return wParam == wincoe.SPI_SETWORKAREA }

/* ---------------- The manager's side ---------------- */

// inLayoutQuiet reports whether the monitors are still being changed: nothing is restored, sampled or claimed then.
func (m *windowMemoryManager) inLayoutQuiet() bool {
	return !m.layoutQuietUntil.IsZero() && m.now().Before(m.layoutQuietUntil)
}

// noteLayoutTrigger records that the monitors may be changing: starts the quiet period, or slides it if there is
// one already. The windows are put back in line with the layout once it ends (settleLayout).
func (m *windowMemoryManager) noteLayoutTrigger(reason string) {
	if !m.ready {
		return
	}
	starting := !m.layoutResettle
	m.layoutResettle = true
	m.layoutSettleFailures = 0
	m.layoutQuietUntil = m.now().Add(layoutQuietPeriod)
	if starting {
		logf("window position memory: layout change: %s; pausing restoring, sampling and claiming until the monitors have been left alone for %v", reason, layoutQuietPeriod)
	} else {
		logf("window position memory: layout change: %s; extending the quiet period to %v from now", reason, layoutQuietPeriod)
	}
}

// layoutTimerMs is how long until the layout timer has something to do again.
func (m *windowMemoryManager) layoutTimerMs() uint32 {
	return durationToTimerMs(m.layoutQuietUntil.Sub(m.now()))
}

// watchLayout compares the current layout key with the one seen at the previous pass and treats a difference (or a
// layout that can't be read) as a trigger. Only done while windows are claimed: with none there is nothing to put
// back, and the key is then forgotten so that the first pass with a claim only seeds it instead of reporting a
// change that happened long ago.
func (m *windowMemoryManager) watchLayout(rep *layoutReport) {
	if len(m.claims) == 0 {
		m.watchedLayout, m.settledLayout = "", ""
		return
	}
	key := scanProblemKey{op: scanOpLayoutWatch}

	start := time.Now()
	layout, _, err := m.src.layout()
	if elapsed := time.Since(start); elapsed > Duration5ms && rateLimitedLogDue(&lastSlowLayoutWatchLogTime, windowScanLogInterval) {
		logf("window position memory: slow layout watch: reading the monitors took %v (log rate-limited)", elapsed)
	}
	if err != nil {
		m.noteProblem(&rep.Problems, key, fmt.Errorf("watchLayout: %w", err))
		if m.watchedLayout != "" && !m.layoutResettle {
			// A display change in progress: the OS can briefly report nonsense or nothing at all.
			m.noteLayoutTrigger("the monitor layout can't be read")
		}
		return
	}
	m.noteProblem(&rep.Problems, key, nil)

	prev := m.watchedLayout
	m.watchedLayout = layout
	switch {
	case prev == "":
		m.settledLayout = layout // first sight: nothing to compare against
	case prev != layout:
		m.noteLayoutTrigger(fmt.Sprintf("the monitor layout key changed from %q to %q", prev, layout))
	}
}

// resettleClaims makes every claimed window forget what is known about its placement and schedules a fresh restore
// for it, replacing a restore that was pending (its goal may be for the layout that is gone). Returns how many.
func (m *windowMemoryManager) resettleClaims(restore bool) int {
	m.notifier.forgetOp(scanOpClamp) // the monitors changed: a window fitted onto them again is news again
	for _, cl := range m.claims {
		cl.sample.forgetBaseline()
		if restore { // false: only the baselines are forgotten, see settleLayout
			cl.restore = m.newPendingRestore()
		}
	}
	return len(m.claims)
}

// settleLayout ends the quiet period's business: if a change is pending and the quiet period is over, reads the
// layout and puts the claimed windows back in line with it, see resettleClaims. An unreadable layout extends the
// quiet period (maxLayoutSettleFailures times, then it is given up on for this change, and the watch starts from
// scratch so that it doesn't trigger again for as long as the layout stays unreadable).
func (m *windowMemoryManager) settleLayout(rep *layoutReport) {
	if !m.layoutResettle || m.inLayoutQuiet() {
		return
	}
	key := scanProblemKey{op: scanOpLayoutSettle}
	layout, _, err := m.src.layout()
	if err != nil {
		m.layoutSettleFailures++
		if m.layoutSettleFailures >= maxLayoutSettleFailures {
			m.layoutResettle, m.layoutSettleFailures = false, 0
			m.watchedLayout, m.settledLayout = "", ""
			rep.GaveUp = true
			m.noteProblem(&rep.Problems, key, fmt.Errorf("settleLayout: the monitor layout still can't be read after %d attempts, giving up on putting the windows back in line for this change: %w", maxLayoutSettleFailures, err))
			return
		}
		m.layoutQuietUntil = m.now().Add(layoutSettleRetryDelay)
		rep.Retrying = true
		m.noteProblem(&rep.Problems, key, fmt.Errorf("settleLayout: the monitor layout can't be read yet, retrying: %w", err))
		return
	}
	m.noteProblem(&rep.Problems, key, nil)

	rep.Settled, rep.Layout, rep.Previous = true, layout, m.settledLayout
	m.watchedLayout, m.settledLayout = layout, layout
	m.layoutResettle, m.layoutSettleFailures = false, 0
	// With remembering moves off nothing tracks where the user put a window since it was registered, so putting every
	// claimed window back would also undo placements made on purpose, after eg. every resume from sleep; only a really
	// different layout (which is what the system shoves windows around for) is worth that.
	rep.Resettled = m.resettleClaims(m.rememberMoves.Load() || rep.Previous != layout)
}

// settleLayoutDue is settleLayout as a pass of its own (the layout timer's), guarded like every other pass.
func (m *windowMemoryManager) settleLayoutDue() (layoutReport, error) {
	end, err := m.beginScan()
	if err != nil {
		return layoutReport{}, fmt.Errorf("settleLayoutDue: %w", err)
	}
	defer end()
	var rep layoutReport
	m.settleLayout(&rep)
	return rep, nil
}

/* ---------------- Timer & events (the live instance) ---------------- */

// armWindowLayoutTimerIfNeeded starts the layout timer if m has a layout change to settle (no-op if already counting).
func armWindowLayoutTimerIfNeeded(m *windowMemoryManager) {
	if m == nil || !m.layoutResettle {
		return
	}
	armMainThreadTimer(windowLayoutTimerID, m.layoutTimerMs(), &windowLayoutTimerArmed, "window memory layout")
}

// noteWindowLayoutTrigger is wndProc's entry point for everything that says the monitors may have changed.
func noteWindowLayoutTrigger(reason string) {
	m := windowMemory
	if m == nil || !windowMemoryEnabled.Load() {
		return
	}
	m.noteLayoutTrigger(reason)
	armWindowLayoutTimerIfNeeded(m)
}

func logLayoutReport(what string, rep layoutReport) {
	switch {
	case rep.Settled && rep.Previous != "" && rep.Previous != rep.Layout:
		logf("window position memory: %s: the monitor layout changed (%q -> %q) and has settled; putting %d claimed window(s) back in line with it", what, rep.Previous, rep.Layout, rep.Resettled)
	case rep.Settled:
		logf("window position memory: %s: the monitors were disturbed, the layout (%q) has settled and is the same; checking %d claimed window(s) against their remembered places", what, rep.Layout, rep.Resettled)
	case rep.GaveUp:
		logf("window position memory: %s: gave up reading the monitor layout after %d attempts", what, maxLayoutSettleFailures)
	case rep.Retrying:
		logf("window position memory: %s: the monitor layout can't be read yet; waiting %v and trying again", what, layoutSettleRetryDelay)
	}
}

// runWindowLayoutTimer handles the layout timer. SetTimer is periodic, so it is stopped, the pass runs, and it is
// started again if a change is still to be settled (the quiet period was slid or the layout couldn't be read).
func runWindowLayoutTimer() {
	disarmMainThreadTimer(windowLayoutTimerID, &windowLayoutTimerArmed, "window memory layout")
	m := windowMemory
	if m == nil || !windowMemoryEnabled.Load() {
		return
	}
	defer armWindowLayoutTimerIfNeeded(m)
	defer armWindowRestoreTimerIfNeeded(m) // settling schedules a restore for every claimed window

	rep, err := m.settleLayoutDue()
	if err != nil {
		logf("window position memory: layout: %v", err)
		return
	}
	m.reportProblems("layout", rep.Problems)
	logLayoutReport("layout", rep)
}
