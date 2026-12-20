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
	"maps"
	"slices"
	"sync/atomic"
	"time"

	"golang.org/x/sys/windows"

	"github.com/workturnedplay/wincoe"
)

// Window position memory, part 7: the RESTORE executor. Every claim (see windowMemoryManager.claim) schedules one
// restore of its window, due restoreDetectDelay later (so the app can finish positioning itself first). When due, it
// re-validates the window and, if it isn't where its slot remembers it, writes the remembered rect and show state
// with ASYNC calls (posted requests run FIFO in the target's queue, so the order restore, move, state holds, and
// a busy target can't block the main thread), then restoreVerifyDelay later checks the result once and, if the window
// ended up elsewhere without the user having touched it, writes once more and gives up. The pending restore lives in
// the window's claimState, so releasing the claim cancels it. Everything here runs on the MAIN thread.

const (
	// windowRestoreTimerID is the main message window timer id of the restore pass; 1-6 are taken, see windowmemory_scan.go.
	windowRestoreTimerID = 7

	// windowRestoreTickMs is the pause between restore passes while any restore is pending. A pass with nothing due
	// only compares a few timestamps.
	windowRestoreTickMs = 100

	// restoreDetectDelay is how long after a window was claimed it is put back (lets the app finish positioning itself).
	restoreDetectDelay = 500 * time.Millisecond

	// restoreVerifyDelay is how long after a write the result is checked.
	restoreVerifyDelay = 500 * time.Millisecond

	// restoreBusyRetryDelay is how long a restore waits when one of our own gestures is active on the window.
	restoreBusyRetryDelay = 250 * time.Millisecond

	// restoreRetryDelay is how long a restore waits after a failed read or write.
	restoreRetryDelay = time.Second

	// restoreHangBackoff is how long a window that didn't answer the ping is left alone.
	restoreHangBackoff = 5 * time.Second

	// maxRestorePingsPerPass bounds how many (up to HungWindowTimeout long, main thread blocking) pings one pass does;
	// the restores that don't fit simply stay due and are done by the next pass.
	maxRestorePingsPerPass = 3

	// maxRestoreWrites is how many times the remembered placement is written to one window per claim: the first
	// write plus one more if verification found the window elsewhere.
	maxRestoreWrites = 2

	// maxRestoreFailures is how many failed attempts (unreadable window, failed write, hung window...) a restore
	// survives before it is given up on.
	maxRestoreFailures = 5

	// windowRestoreSlowThreshold is the duration of a restore pass above which it is logged (rate-limited).
	windowRestoreSlowThreshold = 50 * time.Millisecond
)

var (
	windowRestoreTimerArmed atomic.Bool

	lastSlowWindowRestoreLogTime atomic.Int64
)

type restorePhase uint8

const (
	restorePhaseApply  restorePhase = iota + 1 // waiting to put the window at its remembered placement
	restorePhaseVerify                         // written; waiting to check the result
)

// restoreGoal is what a restore wants the window to look like: the show state is the EFFECTIVE one, ie. a
// remembered maximized/minimized state the sub-settings don't want restored is already turned into normal.
type restoreGoal struct {
	Rect  wincoe.RECT
	State windowShowState
	Owner ownerOffset // see windowPlacement.Owner
}

// pendingRestore is the restore a claimed window still has to go through, see claimState.restore.
type pendingRestore struct {
	phase    restorePhase
	due      time.Time
	writes   int // how many times the placement was written to the window
	failures int // failed attempts since the last successful step

	// ownerWaits counts how often this restore waited for its owner's own restore, see ownerAdjustedTarget.
	ownerWaits int

	// The rest only has a meaning in restorePhaseVerify.
	goal          restoreGoal
	gestureStarts uint64 // src.gestureStarts() when the write was made
	userMoved     bool   // EVENT_SYSTEM_MOVESIZEEND was seen for the window since the write
}

// restoreEvent is one write made to a window, for the logs.
type restoreEvent struct {
	Hwnd     windows.Handle
	Ref      slotRef
	Goal     restoreGoal
	Adjusted bool // the remembered rect wasn't reachable on the current monitors and was fitted onto them (restoreTarget.Adjusted)
}

// restoreReport is the outcome of one restoreDue pass.
type restoreReport struct {
	Written   []restoreEvent // first writes
	Rewritten []restoreEvent // second writes, after verification found the window elsewhere
	Satisfied int            // windows found at their goal (nothing to write, or verified)
	GaveUp    int
	Deferred  bool    // the ping budget ran out: some due restores wait for the next pass
	Problems  []error // only the failures not already reported by an earlier pass
}

/* ---------------- Pure helpers ---------------- */

// restoreGoalFor turns the remembered placement into what is to be restored, honoring the sub-settings: a state the
// user doesn't want tracked is not restored, the window is simply left normal.
func restoreGoalFor(p windowPlacement, trackMaximized, trackMinimized bool) restoreGoal {
	g := restoreGoal{Rect: p.Rect, State: windowStateNormal, Owner: p.Owner}
	switch {
	case p.State == windowStateMaximized && trackMaximized:
		g.State = windowStateMaximized
	case p.State == windowStateMinimized && trackMinimized:
		g.State = windowStateMinimized
	}
	return g
}

// monitorRectForRect returns the full rect of the monitor r's center is on, or nearest to. ok is false for an empty list.
func monitorRectForRect(r wincoe.RECT, mons []monitorGeometry) (monitor wincoe.RECT, ok bool) {
	if len(mons) == 0 {
		return wincoe.RECT{}, false
	}
	rects := make([]wincoe.RECT, len(mons))
	for i, mg := range mons {
		rects[i] = mg.Rect
	}
	return nearestRectToCenterOf(r, rects), true
}

/* ---------------- The manager's side ---------------- */

// newPendingRestore is the restore a freshly made claim starts with.
func (m *windowMemoryManager) newPendingRestore() *pendingRestore {
	return &pendingRestore{phase: restorePhaseApply, due: m.now().Add(restoreDetectDelay)}
}

// hasPendingRestores reports whether any claimed window still has a restore to go through.
func (m *windowMemoryManager) hasPendingRestores() bool {
	for _, cl := range m.claims {
		if cl.restore != nil {
			return true
		}
	}
	return false
}

// noteMoveSizeEnded records that the user just finished moving/resizing hwnd themselves (EVENT_SYSTEM_MOVESIZEEND),
// which makes a pending verification of it stand down instead of fighting them, and asks for a sample of it right
// away (explicitly "finished moving", see sampleTrigger).
func (m *windowMemoryManager) noteMoveSizeEnded(hwnd windows.Handle) {
	cl, ok := m.claims[hwnd]
	if !ok {
		return
	}
	if cl.restore != nil {
		cl.restore.userMoved = true
	}
	m.triggerSample(cl, 0, true)
}

// slotFor returns the slot ref points at, or nil if its rule or the slot doesn't exist (anymore).
func (m *windowMemoryManager) slotFor(ref slotRef) *windowSlot {
	rule := m.store.ruleByID(ref.RuleID)
	if rule == nil || ref.Slot < 0 || ref.Slot >= len(rule.Slots) {
		return nil
	}
	return &rule.Slots[ref.Slot]
}

// goalReached reports whether snap already shows what goal wants. A minimized window counts as there once it is
// minimized (its rect can't be compared), a maximized one once it is maximized on the monitor the goal's rect
// belongs to: its snapshot rect is in workspace coordinates and can't be compared either.
func (m *windowMemoryManager) goalReached(hwnd windows.Handle, goal restoreGoal, snap windowSnapshot, mons []monitorGeometry) (bool, error) {
	if snap.State != goal.State {
		return false, nil
	}
	switch goal.State {
	case windowStateNormal:
		return rectsClose(snap.Rect, goal.Rect, rectMatchTolerancePx), nil
	case windowStateMinimized:
		return true, nil
	case windowStateMaximized:
		want, ok := monitorRectForRect(goal.Rect, mons)
		if !ok {
			return false, fmt.Errorf("goalReached: %w", errNoMonitors)
		}
		live, err := m.src.monitorRect(hwnd)
		if err != nil {
			return false, fmt.Errorf("goalReached: %w", err)
		}
		return live == want, nil
	default:
		return false, fmt.Errorf("goalReached: state %v: %w", goal.State, errInvalidState)
	}
}

// writeGoal puts the window at goal with async requests, in the order restore (if it isn't normal, its rect can't
// be set meaningfully), move, state. A rect of a window that is maximized or minimized is never written.
func (m *windowMemoryManager) writeGoal(hwnd windows.Handle, cur windowShowState, goal restoreGoal) error {
	if cur != windowStateNormal {
		if err := m.src.showAsync(hwnd, wincoe.SW_RESTORE); err != nil {
			return fmt.Errorf("writeGoal: restoring it from %v: %w", cur, err)
		}
	}
	if err := m.src.setRect(hwnd, goal.Rect); err != nil {
		return fmt.Errorf("writeGoal: moving it: %w", err)
	}
	switch goal.State {
	case windowStateNormal:
		// the rect above is all there is to do
	case windowStateMaximized:
		if err := m.src.showAsync(hwnd, wincoe.SW_MAXIMIZE); err != nil {
			return fmt.Errorf("writeGoal: maximizing it: %w", err)
		}
	case windowStateMinimized:
		if err := m.src.showAsync(hwnd, wincoe.SW_SHOWMINNOACTIVE); err != nil {
			return fmt.Errorf("writeGoal: minimizing it: %w", err)
		}
	default:
		return fmt.Errorf("writeGoal: state %v: %w", goal.State, errInvalidState)
	}
	return nil
}

/* ---------------- One pass ---------------- */

// restorePass is the state of one restoreDue pass: what is read lazily once (the layout) and the ping budget.
type restorePass struct {
	m   *windowMemoryManager
	rep *restoreReport
	now time.Time

	pings int

	layoutRead bool
	layout     layoutKey
	mons       []monitorGeometry
	layoutErr  error
}

func restoreProblemKey(hwnd windows.Handle) scanProblemKey {
	return scanProblemKey{hwnd: hwnd, op: scanOpRestore}
}

// readLayout reads the monitors at most once per pass (and so also fails at most once per pass).
func (p *restorePass) readLayout() (layoutKey, []monitorGeometry, error) {
	if !p.layoutRead {
		p.layoutRead = true
		var err error
		p.layout, p.mons, err = p.m.src.layout()
		if err != nil {
			p.layoutErr = fmt.Errorf("readLayout: %w", err)
		}
	}
	return p.layout, p.mons, p.layoutErr
}

// knownLayout is the layout this pass read successfully, or "" if it didn't (yet).
func (p *restorePass) knownLayout() layoutKey {
	if p.layoutRead && p.layoutErr == nil {
		return p.layout
	}
	return ""
}

// finish ends the restore of hwnd: it is done, or not wanted anymore.
func (p *restorePass) finish(hwnd windows.Handle, cl *claimState) {
	cl.restore = nil
	cl.sample.forgetBaseline() // the window's state is unknown now: the sampler takes it as it finds it
	p.m.noteProblem(&p.rep.Problems, restoreProblemKey(hwnd), nil)
}

// finishAtGoal is finish for a window that is at goal, or was just put there (and then taken over by the user right
// away): goal becomes the placement the sampler expects it to keep until the user changes it, so a user move made
// meanwhile is recorded and nothing else is.
func (p *restorePass) finishAtGoal(hwnd windows.Handle, cl *claimState, goal restoreGoal) {
	p.finish(hwnd, cl)
	cl.sample.adoptBaseline(goal, p.knownLayout(), p.m.src.gestureStarts())
}

// giveUp ends the restore of hwnd for good and reports why.
func (p *restorePass) giveUp(hwnd windows.Handle, cl *claimState, cause error) {
	ref := cl.ref
	cl.restore = nil
	cl.sample.forgetBaseline() // it is wherever it is, which must not be mistaken for a placement of the user's
	p.rep.GaveUp++
	p.m.noteProblem(&p.rep.Problems, restoreProblemKey(hwnd),
		fmt.Errorf("restore gave up on HWND=0x%X (rule %q slot %d): %w", hwnd, ref.RuleID, ref.Slot, cause))
}

// fail counts a failed attempt: the restore is retried after delay, or given up on after maxRestoreFailures. The
// retry message carries no counter, so noteProblem reports the same failure only once.
func (p *restorePass) fail(hwnd windows.Handle, cl *claimState, delay time.Duration, cause error) {
	pr := cl.restore
	pr.failures++
	if pr.failures >= maxRestoreFailures {
		p.giveUp(hwnd, cl, fmt.Errorf("failed %d times in a row, the last time: %w", pr.failures, cause))
		return
	}
	pr.due = p.now.Add(delay)
	p.m.noteProblem(&p.rep.Problems, restoreProblemKey(hwnd),
		fmt.Errorf("restore of HWND=0x%X (rule %q slot %d) failed, it will be retried: %w", hwnd, cl.ref.RuleID, cl.ref.Slot, cause))
}

// process runs the due restore of one claimed window.
func (p *restorePass) process(hwnd windows.Handle, cl *claimState) {
	if !p.m.src.isAlive(hwnd) {
		cl.restore = nil // the next scan prunes the claim itself
		return
	}
	if cl.restore.phase == restorePhaseVerify {
		p.verify(hwnd, cl)
		return
	}
	p.apply(hwnd, cl)
}

// apply re-validates the window and puts it at its remembered placement, if it isn't there already.
func (p *restorePass) apply(hwnd windows.Handle, cl *claimState) {
	m, pr := p.m, cl.restore

	why, err := m.staleReason(hwnd, cl)
	if err != nil {
		p.fail(hwnd, cl, restoreRetryDelay, err)
		return
	}
	if why != "" {
		cl.restore = nil // releaseStaleClaims drops the claim itself on the next scan
		return
	}
	if m.src.hasActiveGesture(hwnd) {
		pr.due = p.now.Add(restoreBusyRetryDelay)
		return
	}
	snap, err := m.src.snapshot(hwnd)
	if err != nil {
		p.fail(hwnd, cl, restoreRetryDelay, err)
		return
	}
	if snap.Fullscreen {
		p.finish(hwnd, cl) // fullscreen windows are left alone
		return
	}
	slot := m.slotFor(cl.ref)
	if slot == nil {
		cl.restore = nil // pruneClaimsToStore drops the claim itself
		return
	}
	layout, mons, err := p.readLayout()
	if err != nil {
		p.fail(hwnd, cl, restoreRetryDelay, err)
		return
	}
	target, err := restoreTargetFor(slot, layout, mons)
	if err != nil {
		p.fail(hwnd, cl, restoreRetryDelay, err)
		return
	}
	target, deferred, err := p.ownerAdjustedTarget(hwnd, cl, target, mons)
	if err != nil {
		p.fail(hwnd, cl, restoreRetryDelay, err)
		return
	}
	if deferred {
		return // the owner is still being put back, see ownerAdjustedTarget
	}
	goal := restoreGoalFor(target.Placement, m.restoreMaximized.Load(), m.restoreMinimized.Load())
	reached, err := m.goalReached(hwnd, goal, snap, mons)
	if err != nil {
		p.fail(hwnd, cl, restoreRetryDelay, err)
		return
	}
	if reached {
		p.rep.Satisfied++
		p.finishAtGoal(hwnd, cl, goal)
		return
	}

	if p.pings >= maxRestorePingsPerPass {
		p.rep.Deferred = true // stays due, the next pass does it
		return
	}
	p.pings++
	if pingErr := m.src.ping(hwnd); pingErr != nil {
		p.fail(hwnd, cl, restoreHangBackoff, fmt.Errorf("pinging it: %w: %w", errWindowUnresponsive, pingErr))
		return
	}
	if writeErr := m.writeGoal(hwnd, snap.State, goal); writeErr != nil {
		if errors.Is(writeErr, windows.ERROR_ACCESS_DENIED) {
			p.giveUp(hwnd, cl, fmt.Errorf("moving it needs Administrator rights (UIPI): %w", writeErr))
			return
		}
		p.fail(hwnd, cl, restoreRetryDelay, writeErr)
		return
	}

	pr.writes++
	pr.failures = 0
	pr.phase = restorePhaseVerify
	pr.due = p.now.Add(restoreVerifyDelay)
	pr.goal = goal
	pr.gestureStarts = m.src.gestureStarts()
	pr.userMoved = false
	m.noteProblem(&p.rep.Problems, restoreProblemKey(hwnd), nil)
	ev := restoreEvent{Hwnd: hwnd, Ref: cl.ref, Goal: goal, Adjusted: target.Adjusted}
	if pr.writes == 1 {
		p.rep.Written = append(p.rep.Written, ev)
	} else {
		p.rep.Rewritten = append(p.rep.Rewritten, ev)
	}
}

// verify checks, once, that the window stayed where the write put it. If the user touched it meanwhile their
// placement wins and the restore ends; if it is elsewhere without the user having touched it, the placement is
// written once more (apply), after which the restore gives up.
func (p *restorePass) verify(hwnd windows.Handle, cl *claimState) {
	m, pr := p.m, cl.restore

	if pr.userMoved || m.src.hasActiveGesture(hwnd) || m.src.gestureStarts() != pr.gestureStarts {
		p.finishAtGoal(hwnd, cl, pr.goal) // what the user did after the write then shows as a difference to it and is recorded
		return
	}
	snap, err := m.src.snapshot(hwnd)
	if err != nil {
		p.fail(hwnd, cl, restoreRetryDelay, err)
		return
	}
	if snap.Fullscreen {
		p.finish(hwnd, cl)
		return
	}
	_, mons, err := p.readLayout()
	if err != nil {
		p.fail(hwnd, cl, restoreRetryDelay, err)
		return
	}
	reached, err := m.goalReached(hwnd, pr.goal, snap, mons)
	if err != nil {
		p.fail(hwnd, cl, restoreRetryDelay, err)
		return
	}
	if reached {
		p.rep.Satisfied++
		p.finishAtGoal(hwnd, cl, pr.goal)
		return
	}
	if pr.writes >= maxRestoreWrites {
		p.giveUp(hwnd, cl, fmt.Errorf("the window isn't at its remembered placement even after %d write(s) (it resists or moves itself)", pr.writes))
		return
	}
	pr.phase = restorePhaseApply
	p.apply(hwnd, cl)
}

// restoreDue runs every restore whose time has come. A failure concerning one window is a Problem (and retried or
// given up on, see fail); an error means the pass couldn't run at all.
func (m *windowMemoryManager) restoreDue() (rep restoreReport, err error) {
	end, err := m.beginScan()
	if err != nil {
		return rep, fmt.Errorf("restoreDue: %w", err)
	}
	defer end()

	if m.inLayoutQuiet() {
		// The monitors are being changed: whatever is written now would be for a layout that is about to be gone, and
		// where a window is found is the system shoving it around. settleLayout schedules every restore afresh once
		// things have settled, see windowmemory_layout.go.
		return rep, nil
	}

	p := &restorePass{m: m, rep: &rep, now: m.now()}
	for _, hwnd := range slices.Sorted(maps.Keys(m.claims)) {
		cl := m.claims[hwnd]
		if cl.restore == nil || p.now.Before(cl.restore.due) {
			continue
		}
		p.process(hwnd, cl)
	}
	return rep, nil
}

/* ---------------- Timer & events (the live instance) ---------------- */

// armWindowRestoreTimerIfNeeded starts the restore ticks if m has any restore pending (no-op if already counting).
func armWindowRestoreTimerIfNeeded(m *windowMemoryManager) {
	if m == nil || !m.hasPendingRestores() {
		return
	}
	armMainThreadTimer(windowRestoreTimerID, windowRestoreTickMs, &windowRestoreTimerArmed, "window memory restore")
}

// noteWindowMoveSizeEnded is winEventProc's entry point for EVENT_SYSTEM_MOVESIZEEND, so it must stay O(1).
func noteWindowMoveSizeEnded(hwnd windows.Handle) {
	m := windowMemory
	if m == nil || !windowMemoryEnabled.Load() {
		return
	}
	m.noteMoveSizeEnded(hwnd)
	armWindowSampleTimerIfNeeded(m)
}

func logRestoreEvents(what string, events []restoreEvent) {
	for _, e := range events {
		logf("window position memory: restore: %s HWND=0x%X (rule %q slot %d) to (%d,%d)-(%d,%d), state %v",
			what, e.Hwnd, e.Ref.RuleID, e.Ref.Slot, e.Goal.Rect.Left, e.Goal.Rect.Top, e.Goal.Rect.Right, e.Goal.Rect.Bottom, e.Goal.State)
	}
}

// runWindowRestoreTimer handles the restore tick. SetTimer is periodic, so it is stopped, the pass runs, and it is
// started again if anything is still pending: a slow pass is never followed by an immediate one.
func runWindowRestoreTimer() {
	disarmMainThreadTimer(windowRestoreTimerID, &windowRestoreTimerArmed, "window memory restore")
	m := windowMemory
	if m == nil || !windowMemoryEnabled.Load() {
		return
	}
	defer armWindowRestoreTimerIfNeeded(m)

	start := time.Now()
	rep, err := m.restoreDue()
	if err != nil {
		logf("window position memory: restore: %v", err)
		return
	}
	m.reportProblems("restore", rep.Problems)
	logRestoreEvents("put", rep.Written)
	logRestoreEvents("put again (the first write didn't stick)", rep.Rewritten)
	m.noteClampedRestores(rep.Written, rep.Rewritten)
	if elapsed := time.Since(start); elapsed > windowRestoreSlowThreshold && rateLimitedLogDue(&lastSlowWindowRestoreLogTime, windowScanLogInterval) {
		logf("window position memory: slow restore pass: %v (%d written, %d rewritten, %d already in place, %d given up, deferred=%v) (log rate-limited)",
			elapsed, len(rep.Written), len(rep.Rewritten), rep.Satisfied, rep.GaveUp, rep.Deferred)
	}
}
