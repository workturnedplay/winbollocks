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
	"maps"
	"slices"
	"sync/atomic"
	"time"

	"golang.org/x/sys/windows"

	"github.com/workturnedplay/wincoe"
)

// Window position memory, part 8: SAMPLING and RECORDING. Every periodic scan (and, sooner, every explicit trigger:
// the end of a native move/size loop, the end of one of our own gestures) reads the claimed windows and lets
// decideSample say what, if anything, the user changed, which is then written into the slot (and handed to the state
// writer). Everything here runs on the MAIN thread, and none of the reads messages the sampled window.
//
// What a sample is compared against is the window's BASELINE, not what the slot remembers: the placement the window is
// expected to have until the user changes it. They differ when the remembered rect had to be fitted onto the current
// monitors or was remembered under another layout (recording the fitted rect would create an entry for the current
// layout out of nothing, and make it the fallback for every other unknown layout), when a remembered state isn't
// tracked, and when a restore gave up (then the baseline is simply what was seen, so a window that can't be moved
// isn't mistaken for one the user placed). The restore executor sets the baseline when it ends, the sampler seeds it from
// what it sees otherwise.
//
// A window with a restore pending is never sampled (that's us moving it), nor one with one of our own gestures active
// or in a modal move/size loop (the user is mid-move). After such a gesture/loop the next sample treats the state seen
// before it as the current one (resync), or decideSample would take eg. "maximized, then dragged away" for the user
// un-maximizing it and snap it back.

const (
	// windowSampleTimerID is the main message window timer id of the trigger pass; 1-7 are taken, see
	// windowmemory_scan.go and windowmemory_restore.go.
	windowSampleTimerID = 8

	// windowSampleTickMs is the pause between trigger passes while any trigger is pending.
	windowSampleTickMs = 100

	// sampleGestureEndDelay is how long after one of our own gestures ended the window is sampled: cancelling with ESC
	// restores the window with ASYNC calls, an immediate sample could read a half-restored window.
	sampleGestureEndDelay = 250 * time.Millisecond
)

var (
	windowSampleTimerArmed atomic.Bool

	lastTruncatedWindowSampleLogTime atomic.Int64
)

/* ---------------- State ---------------- */

// sampleTrigger is an explicit request to sample one claimed window, made when something is known to have just
// happened to it (as opposed to the periodic scan, which samples everything).
type sampleTrigger struct {
	pending bool
	due     time.Time
	// stable: the window is known to be done moving, so its rect counts as stable at once instead of only after
	// two identical samples in a row.
	stable bool
}

func (t sampleTrigger) isDue(now time.Time) bool { return t.pending && !now.Before(t.due) }

// sampleState is what the sampler knows about one claimed window. The zero value is "nothing known yet": the first
// sample then only takes the window as it is (see samplePass.seed) and decides nothing.
type sampleState struct {
	// seeded: baseline, layout, prev, lastRect and gestureStarts are meaningful.
	seeded bool

	// baseline is the placement the window is expected to have until the user changes it, see the part header.
	// baseline.State is the EFFECTIVE state (a remembered state that isn't tracked reads as normal here).
	baseline windowPlacement

	// layout is the layout baseline belongs to; "" if not known (the first sample then fills it in).
	layout layoutKey

	// prev and lastRect are the state and rect at the previous sample (or what the restore put).
	prev     windowShowState
	lastRect wincoe.RECT

	// resync: one of our gestures (or a native move/size loop) was going on, the next sample takes the state it sees
	// as the previous one too.
	resync bool

	// gestureStarts is src.gestureStarts() at the previous sample: a gesture that started since without us having been
	// told it ended also forces a resync.
	gestureStarts uint64

	trigger sampleTrigger
}

// forgetBaseline drops what is known about where the window is expected to be; the next sample re-reads it. A
// pending trigger is kept.
func (s *sampleState) forgetBaseline() {
	*s = sampleState{trigger: s.trigger}
}

// adoptBaseline makes goal the expectation: the window was just put there (or found there). layout may be "" if it
// isn't known.
func (s *sampleState) adoptBaseline(goal restoreGoal, layout layoutKey, gestureStarts uint64) {
	s.seeded = true
	s.baseline = windowPlacement(goal) // restoreGoal and windowPlacement have the same fields; a new field in either one stops this from compiling, on purpose
	s.layout = layout
	s.prev = goal.State
	s.lastRect = goal.Rect
	s.gestureStarts = gestureStarts
}

// consumeTrigger forgets the trigger, if due says it was the one that caused the sample just done.
func (s *sampleState) consumeTrigger(due bool) {
	if due {
		s.trigger = sampleTrigger{}
	}
}

/* ---------------- Triggers ---------------- */

// triggerSample asks for a sample of cl's window delay from now. A trigger already pending is merged: the later due
// time wins, and the rect only counts as stable if every request said so.
func (m *windowMemoryManager) triggerSample(cl *claimState, delay time.Duration, stable bool) {
	due := m.now().Add(delay)
	t := &cl.sample.trigger
	if !t.pending {
		*t = sampleTrigger{pending: true, due: due, stable: stable}
		return
	}
	if due.After(t.due) {
		t.due = due
	}
	t.stable = t.stable && stable
}

// noteGestureEnded records that one of our own gestures on hwnd ended (cancelled with ESC if cancelled): the window is
// sampled sampleGestureEndDelay later, with the state seen before the gesture no longer counting as the previous one.
// A cancelled gesture's sample can't assume the window is done changing (the cancel is applied asynchronously), a
// finished one's can. Reports whether hwnd is a claimed window, ie. whether there is something to sample.
func (m *windowMemoryManager) noteGestureEnded(hwnd windows.Handle, cancelled bool) bool {
	if !m.ready {
		return false
	}
	cl, ok := m.claims[hwnd]
	if !ok {
		return false
	}
	cl.sample.resync = true
	m.triggerSample(cl, sampleGestureEndDelay, !cancelled)
	return true
}

// hasPendingSampleTriggers reports whether any claimed window still waits for a triggered sample.
func (m *windowMemoryManager) hasPendingSampleTriggers() bool {
	for _, cl := range m.claims {
		if cl.sample.trigger.pending {
			return true
		}
	}
	return false
}

/* ---------------- The pass ---------------- */

// sampleRecord is one thing remembered by a sample, for the logs.
type sampleRecord struct {
	Hwnd      windows.Handle
	Ref       slotRef
	What      string
	Placement windowPlacement
}

// sampleReport is the outcome of one sampling pass.
type sampleReport struct {
	Sampled   int            // windows actually read and judged
	Recorded  []sampleRecord // what was written into slots
	Reapplied int            // windows that came back to normal somewhere else than they belong: their restore was scheduled again
	Truncated bool           // the time budget ran out before every claimed window was sampled
	Problems  []error        // only the failures not already reported by an earlier pass
}

// samplePass is the state of one sampleClaims pass: what is read lazily once (the layout).
type samplePass struct {
	m       *windowMemoryManager
	rep     *sampleReport
	now     time.Time
	changed bool // something was written into a slot: the state file has to follow

	layoutRead bool
	layout     layoutKey
	mons       []monitorGeometry
	layoutErr  error
}

// readLayout reads the monitors at most once per pass; ok is false (the failure was reported once) if they can't be
// read, and nothing is sampled then.
func (p *samplePass) readLayout() (layout layoutKey, mons []monitorGeometry, ok bool) {
	if !p.layoutRead {
		p.layoutRead = true
		p.layout, p.mons, p.layoutErr = p.m.src.layout()
		if p.layoutErr != nil {
			p.layoutErr = fmt.Errorf("readLayout: %w", p.layoutErr)
		}
		p.m.noteProblem(&p.rep.Problems, scanProblemKey{op: scanOpLayout}, p.layoutErr)
	}
	return p.layout, p.mons, p.layoutErr == nil
}

// sample runs the sample of one claimed window.
func (p *samplePass) sample(hwnd windows.Handle, cl *claimState) {
	m, s := p.m, &cl.sample
	if cl.restore != nil || !m.src.isAlive(hwnd) {
		// Being (or about to be) put back is not a placement of the user's, and a dead window is pruned by the next
		// scan. A pending trigger waits for the restore to end.
		return
	}
	due := s.trigger.isDue(p.now)
	stableHint := due && s.trigger.stable
	key := scanProblemKey{hwnd: hwnd, op: scanOpSample}

	if !m.rememberMoves.Load() {
		// Only the placement given at registration counts (see windowMemoryRememberMoves): nothing the user does to the
		// window afterwards is recorded, and a window that is still there is never put back. The baseline is forgotten,
		// so that turning the option on again takes the window as it is then instead of recording the difference.
		s.forgetBaseline()
		s.consumeTrigger(due)
		return
	}

	if m.src.hasActiveGesture(hwnd) {
		s.resync = true
		s.consumeTrigger(due) // the gesture's end asks for a new one
		return
	}
	inLoop := p.inMoveSizeLoop(hwnd, cl)
	if inLoop {
		s.resync = true // the trigger stays: the end of the loop may be racing the thread's flag being cleared
		return
	}

	p.rep.Sampled++
	err := p.settle(hwnd, cl, stableHint)
	s.consumeTrigger(due)
	if err != nil {
		err = fmt.Errorf("sample: HWND=0x%X (rule %q slot %d): %w", hwnd, cl.ref.RuleID, cl.ref.Slot, err)
	}
	m.noteProblem(&p.rep.Problems, key, err)
}

// inMoveSizeLoop is src.inMoveSizeLoop for the sampler, where not being able to tell is not worth stopping for: the GUI
// state of a thread can't always be read (observed: GetGUIThreadInfo fails with ERROR_INVALID_PARAMETER for a classic
// console window, class ConsoleWindowClass, even with both winbollocks and the console elevated, so it isn't UIPI; the
// cause is unknown). Such a window is sampled as if it was not
// in a loop, which the sampler's rect-stability rule (and the MOVESIZEEND trigger) already makes safe. The failure is
// logged once per window until it clears, and deliberately NOT announced in the systray.
func (p *samplePass) inMoveSizeLoop(hwnd windows.Handle, cl *claimState) bool {
	m := p.m
	key := scanProblemKey{hwnd: hwnd, op: scanOpMoveLoop}
	inLoop, err := m.src.inMoveSizeLoop(hwnd)
	if err == nil {
		if _, open := m.openProblems[key]; !open {
			return inLoop
		}
	} else {
		err = fmt.Errorf("sample: HWND=0x%X (rule %q slot %d): can't tell whether it is being dragged (cause unknown, seen for classic console windows), sampling it anyway: %w", hwnd, cl.ref.RuleID, cl.ref.Slot, err)
	}
	var fresh []error
	m.noteProblem(&fresh, key, err)
	for _, e := range fresh {
		logf("window position memory: %v", e)
	}
	return inLoop
}

// settle reads the window and judges it.
func (p *samplePass) settle(hwnd windows.Handle, cl *claimState, stableHint bool) error {
	m, s := p.m, &cl.sample
	snap, err := m.src.snapshot(hwnd)
	if err != nil {
		return fmt.Errorf("settle: %w", err)
	}
	if snap.Fullscreen {
		s.forgetBaseline() // fullscreen windows are left alone; what it looks like afterwards is read again
		return nil
	}
	layout, mons, ok := p.readLayout()
	if !ok {
		return nil
	}
	slot := m.slotFor(cl.ref)
	if slot == nil {
		return nil // pruneClaimsToStore drops the claim itself
	}
	if s.seeded && s.layout != "" && s.layout != layout {
		// The monitors changed since: the system shoves windows around then, which isn't the user's doing. Whatever
		// the window looks like now is taken as it is.
		s.forgetBaseline()
	}
	if !s.seeded {
		return p.seed(cl, slot, layout, mons, snap)
	}
	s.layout = layout

	if starts := m.src.gestureStarts(); starts != s.gestureStarts {
		s.gestureStarts = starts
		s.resync = true
	}
	prev := s.prev
	if s.resync {
		prev = snap.State
		s.resync = false
	}
	d := decideSample(sampleInput{
		Prev:           prev,
		Cur:            snap.State,
		CurRect:        snap.Rect,
		Stored:         s.baseline,
		RectStable:     stableHint || snap.Rect == s.lastRect,
		TrackMaximized: m.restoreMaximized.Load(),
		TrackMinimized: m.restoreMinimized.Load(),
	})
	s.prev, s.lastRect = snap.State, snap.Rect
	return p.remember(hwnd, cl, slot, layout, snap, d)
}

// seed takes the window as it is, as the placement it is expected to keep. The rect of a maximized or minimized
// window can't be used (it is in workspace coordinates), the remembered one stands in for it.
func (p *samplePass) seed(cl *claimState, slot *windowSlot, layout layoutKey, mons []monitorGeometry, snap windowSnapshot) error {
	rect := snap.Rect
	if snap.State != windowStateNormal {
		target, err := restoreTargetFor(slot, layout, mons)
		if err != nil {
			return fmt.Errorf("seed: %w", err)
		}
		rect = target.Placement.Rect
	}
	s := &cl.sample
	s.adoptBaseline(restoreGoal{Rect: rect, State: snap.State}, layout, p.m.src.gestureStarts())
	s.lastRect = snap.Rect
	s.resync = false
	return nil
}

// recordedWhat names what d records, for the logs.
func recordedWhat(d sampleDecision) string {
	switch {
	case d.RecordRect && d.RecordState:
		return "position and state"
	case d.RecordRect:
		return "position"
	default:
		return "state"
	}
}

// remember carries out decision d for the window: writes what is to be remembered into the slot, and schedules the
// restore that puts a window that came back to normal in the wrong place back where it belongs. A rect that isn't
// recorded is the baseline's, so a remembered state never drags a rect of another layout (or an unfitted one) along.
func (p *samplePass) remember(hwnd windows.Handle, cl *claimState, slot *windowSlot, layout layoutKey, snap windowSnapshot, d sampleDecision) error {
	m, s := p.m, &cl.sample
	stored, _, hasStored := slot.lookup(layout)
	if d.RecordState && !d.RecordRect && hasStored && stored.State == snap.State {
		// Already remembered that way (eg. the window came back from a state that isn't tracked): nothing to write,
		// and writing would create an entry for this layout out of nothing.
		s.baseline.State = snap.State
		d.RecordState = false
	}
	var ownerErr error
	if d.RecordRect || d.RecordState {
		np := windowPlacement{Rect: s.baseline.Rect, State: s.baseline.State, Owner: s.baseline.Owner}
		if hasStored {
			np.State = stored.State // keeps a remembered state that isn't tracked
			np.Owner = stored.Owner // and the owner offset, unless the rect is recorded just below
		}
		if d.RecordRect {
			np.Rect = snap.Rect
			// The offset to the owner moves with the window (the zero value for a window without a usable owner).
			np.Owner, ownerErr = m.ownerOffsetOf(hwnd, snap.Rect)
			if ownerErr != nil {
				ownerErr = fmt.Errorf("remember: the position is remembered without its owner offset: %w", ownerErr)
			}
		}
		if d.RecordState {
			np.State = snap.State
		}
		if err := slot.set(layout, np); err != nil {
			return fmt.Errorf("remember: remembering the %s: %w", recordedWhat(d), err)
		}
		if d.RecordRect {
			s.baseline.Rect = snap.Rect
			s.baseline.Owner = np.Owner
		}
		if d.RecordState {
			s.baseline.State = snap.State
		}
		p.changed = true
		p.rep.Recorded = append(p.rep.Recorded, sampleRecord{Hwnd: hwnd, Ref: cl.ref, What: recordedWhat(d), Placement: np})
	}
	if d.ApplyStoredRect {
		cl.restore = m.newPendingRestore() // when it ends the baseline is the remembered placement again
		p.rep.Reapplied++
	}
	return ownerErr
}

// sampleClaims samples the claimed windows: all of them if periodic (within windowScanBudget, resuming where it
// stopped), else only those with a trigger that is due. What was recorded is handed to the state writer.
func (m *windowMemoryManager) sampleClaims(periodic bool) sampleReport {
	var rep sampleReport
	hwnds := slices.Sorted(maps.Keys(m.claims))
	if len(hwnds) == 0 {
		m.sampleOffset = 0
		return rep
	}
	p := &samplePass{m: m, rep: &rep, now: m.now()}

	ordered := hwnds
	offset := 0
	if periodic {
		offset = m.sampleOffset % len(hwnds)
		ordered = slices.Concat(hwnds[offset:], hwnds[:offset])
	}
	processed := 0
	for _, hwnd := range ordered {
		cl := m.claims[hwnd]
		if !periodic && !cl.sample.trigger.isDue(p.now) {
			continue
		}
		if periodic && processed > 0 && m.now().Sub(p.now) >= windowScanBudget {
			rep.Truncated = true
			break
		}
		processed++
		p.sample(hwnd, cl)
	}
	if periodic {
		m.sampleOffset = 0
		if rep.Truncated {
			m.sampleOffset = (offset + processed) % len(hwnds)
		}
	}

	if p.changed {
		err := m.persistState()
		if err != nil {
			err = fmt.Errorf("sampleClaims: %w", err)
		}
		m.noteProblem(&rep.Problems, scanProblemKey{op: scanOpSample}, err)
	}
	return rep
}

// sampleDue samples the windows whose trigger is due.
func (m *windowMemoryManager) sampleDue() (sampleReport, error) {
	end, err := m.beginScan()
	if err != nil {
		return sampleReport{}, fmt.Errorf("sampleDue: %w", err)
	}
	defer end()
	if m.inLayoutQuiet() {
		return sampleReport{}, nil // the triggers stay pending, see windowmemory_layout.go
	}
	return m.sampleClaims(false), nil
}

/* ---------------- Timer & events (the live instance) ---------------- */

// postGestureEnded runs on whichever thread ended the gesture (usually the hook thread): it only posts
// WM_GESTURE_ENDED, the sampling happens on the main thread.
func postGestureEnded(msgHwnd windows.Handle, ended *dragSession) {
	if msgHwnd == 0 || ended == nil || !windowMemoryEnabled.Load() {
		return
	}
	var cancelled uintptr
	if ended.token != nil && ended.token.cancelled.Load() {
		cancelled = 1
	}
	if res := wincoe.PostMessage(msgHwnd, WM_GESTURE_ENDED, uintptr(ended.targetWnd), cancelled); res.Failed() {
		logf("postGestureEnded: PostMessage WM_GESTURE_ENDED for HWND=0x%X failed: %v; the window will be sampled by the next periodic scan instead", ended.targetWnd, res.Err)
	}
}

// armWindowSampleTimerIfNeeded starts the trigger ticks if m has any trigger pending (no-op if already counting).
func armWindowSampleTimerIfNeeded(m *windowMemoryManager) {
	if m == nil || !m.hasPendingSampleTriggers() {
		return
	}
	armMainThreadTimer(windowSampleTimerID, windowSampleTickMs, &windowSampleTimerArmed, "window memory sample")
}

// noteWindowGestureEnded is wndProc's entry point for WM_GESTURE_ENDED.
func noteWindowGestureEnded(hwnd windows.Handle, cancelled bool) {
	m := windowMemory
	if m == nil || !windowMemoryEnabled.Load() {
		return
	}
	if m.noteGestureEnded(hwnd, cancelled) {
		armWindowSampleTimerIfNeeded(m)
	}
}

func logSampleReport(what string, rep sampleReport) {
	for _, r := range rep.Recorded {
		logf("window position memory: %s: remembered the %s of HWND=0x%X (rule %q slot %d): (%d,%d)-(%d,%d), state %v",
			what, r.What, r.Hwnd, r.Ref.RuleID, r.Ref.Slot,
			r.Placement.Rect.Left, r.Placement.Rect.Top, r.Placement.Rect.Right, r.Placement.Rect.Bottom, r.Placement.State)
	}
	if rep.Reapplied > 0 {
		logf("window position memory: %s: %d window(s) came back to normal somewhere else than where they belong; putting them back", what, rep.Reapplied)
	}
	if rep.Truncated && rateLimitedLogDue(&lastTruncatedWindowSampleLogTime, windowScanLogInterval) {
		logf("window position memory: %s: sampling the claimed windows ran out of its %v budget after %d window(s); the rest follows later (log rate-limited)", what, windowScanBudget, rep.Sampled)
	}
}

// runWindowSampleTimer handles the trigger tick. SetTimer is periodic, so it is stopped, the pass runs, and it is
// started again if any trigger is still pending.
func runWindowSampleTimer() {
	disarmMainThreadTimer(windowSampleTimerID, &windowSampleTimerArmed, "window memory sample")
	m := windowMemory
	if m == nil || !windowMemoryEnabled.Load() {
		return
	}
	defer armWindowSampleTimerIfNeeded(m)
	defer armWindowRestoreTimerIfNeeded(m) // a window that came back to the wrong place has a restore scheduled now

	rep, err := m.sampleDue()
	if err != nil {
		logf("window position memory: sample: %v", err)
		return
	}
	m.reportProblems("sample", rep.Problems)
	logSampleReport("sample", rep)
}
