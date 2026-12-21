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
	"math"
	"slices"
	"sync/atomic"
	"time"

	"golang.org/x/sys/windows"
)

// Window position memory, part 6: the SCAN engine. It claims free slots for windows as they appear and releases
// the claims of windows that stop matching their rule; it moves nothing. Everything runs on the MAIN thread (the
// timer and WinEvent callbacks are delivered there), and, like all of the manager's reads, none of it sends a
// message to the examined windows.

const (
	// windowScanTimerID/windowHintTimerID are main message window timer ids; 1-4 are taken (gesture cursor,
	// move flow, refusal overlay, shell send-to-back recheck).
	windowScanTimerID = 5
	windowHintTimerID = 6

	// windowScanIntervalMs is the pause between the end of one periodic scan and the start of the next.
	windowScanIntervalMs = 1000

	// windowHintDelayMs coalesces the burst of "a window was shown" events an app start produces.
	windowHintDelayMs = 100

	// windowScanBudget bounds how long one pass may keep examining windows; the rest follows in the next one.
	windowScanBudget = 50 * time.Millisecond

	// maxWindowHints bounds the shown windows remembered between two hint passes; the periodic scan covers
	// whatever didn't fit.
	maxWindowHints = 64

	// windowScanLogInterval rate-limits the "slow scan" and "out of time" log lines.
	windowScanLogInterval = 10 * time.Second
)

var errScanReentered = errors.New("a window memory scan is already running")

var (
	windowScanTimerArmed atomic.Bool
	windowHintTimerArmed atomic.Bool

	lastSlowWindowScanLogTime      atomic.Int64
	lastTruncatedWindowScanLogTime atomic.Int64
)

/* ---------------- Claim state ---------------- */

// claimOwner is what identified a window when it claimed its slot and can't change during a window's life.
type claimOwner struct {
	pid uint32
	exe string
}

// claimState is what the manager knows about a window holding a slot.
type claimState struct {
	ref   slotRef
	owner claimOwner

	// restore is the window's pending restore (nil once it is done or given up on), see windowmemory_restore.go.
	// It lives in the claim so that releasing the claim cancels it.
	restore *pendingRestore

	// sample is what the sampler knows about the window, see windowmemory_sample.go.
	sample sampleState
}

/* ---------------- Problems that would repeat on every scan ---------------- */

type scanOp uint8

const (
	scanOpExamine scanOp = iota + 1
	scanOpRecheck
	scanOpRoot
	scanOpWalk
	scanOpLayout
	scanOpRestore
	scanOpSample
	scanOpLayoutWatch  // the layout watch of a scan pass (watchLayout)
	scanOpLayoutSettle // settling a layout change (settleLayout)
	scanOpClamp        // a restore had to fit a remembered place onto the monitors (see problemKindLayoutClamped)
	scanOpMoveLoop     // the sampler couldn't tell whether a window's thread is in a modal move/size loop (logged only)
)

type scanProblemKey struct {
	hwnd windows.Handle // 0 for a problem that isn't about one window
	op   scanOp
}

// noteProblem adds err to problems unless the same failure was already reported for key, so a window that
// can't be read isn't reported once per scan. A nil err forgets key: a later failure is news again.
func (m *windowMemoryManager) noteProblem(problems *[]error, key scanProblemKey, err error) {
	if err == nil {
		delete(m.openProblems, key)
		m.notifier.forgetKey(key) // the problem is over: a later one is news again, and an unshown notice is moot
		return
	}
	msg := err.Error()
	if m.openProblems[key] == msg {
		return
	}
	m.openProblems[key] = msg
	*problems = append(*problems, &windowProblem{key: key, err: err}) // reads exactly like err, but remembers what it was about
}

func (m *windowMemoryManager) forgetProblemsOfDeadWindows() {
	maps.DeleteFunc(m.openProblems, func(key scanProblemKey, _ string) bool {
		return key.hwnd != 0 && !m.src.isAlive(key.hwnd)
	})
	m.notifier.forgetDeadWindows(m.src.isAlive)
}

/* ---------------- Claiming ---------------- */

// listWindows returns the visible top-level windows, top of the z-order first. A walk error is a problem: what
// was found until then is still returned.
func (m *windowMemoryManager) listWindows(problems *[]error) []windows.Handle {
	hwnds, err := m.src.topLevelWindows(maxZOrderWalkSteps)
	if err != nil {
		err = fmt.Errorf("listWindows: %w", err)
	}
	m.noteProblem(problems, scanProblemKey{op: scanOpWalk}, err)
	return hwnds
}

// slotSeeker is an unclaimed window that competes for a free slot of a rule.
type slotSeeker struct {
	hwnd   windows.Handle
	ruleID string
	cand   slotCandidate
	owner  claimOwner
	snap   windowSnapshot
}

// examineWindow reads one unclaimed window. covered: a rule covers it (and it isn't fullscreen). seeker is
// non-nil if it should compete for a free slot; err may accompany a seeker (the process start time couldn't be
// read, so it goes last among equals).
func (m *windowMemoryManager) examineWindow(hwnd windows.Handle, classes map[string]struct{}) (seeker *slotSeeker, covered bool, err error) {
	if m.src.isOwn(hwnd) {
		return nil, false, nil
	}
	who, relevant, err := m.identify(hwnd, classes)
	if err != nil {
		return nil, false, fmt.Errorf("examineWindow: %w", err)
	}
	if !relevant {
		return nil, false, nil
	}
	rule := m.store.matchRule(who)
	if rule == nil {
		return nil, false, nil
	}
	snap, err := m.src.snapshot(hwnd)
	if err != nil {
		return nil, false, fmt.Errorf("examineWindow: %w", err)
	}
	if snap.Fullscreen {
		return nil, false, nil
	}
	if len(m.claimedSlotsOf(rule.ID)) >= len(rule.Slots) {
		return nil, true, nil
	}
	pid, err := m.src.processID(hwnd)
	if err != nil {
		return nil, true, fmt.Errorf("examineWindow: %w", err)
	}
	order, orderErr := m.src.startOrder(hwnd)
	if orderErr != nil {
		order = math.MaxUint64 // can't tell how old it is: it goes last among equals
		err = fmt.Errorf("examineWindow: %w", orderErr)
	}
	return &slotSeeker{
		hwnd:   hwnd,
		ruleID: rule.ID,
		cand:   slotCandidate{ID: uintptr(hwnd), Order: order, Rect: snap.Rect},
		owner:  claimOwner{pid: pid, exe: who.Exe},
		snap:   snap,
	}, true, err
}

// claimWindows examines hwnds in order and pairs those that want a slot with the free slots of their rule
// (assignSlots, so all of a rule's candidates of this pass compete by proximity). With a budget > 0 it stops
// examining once that much time has passed (but always examines at least one window); processed says how many
// of hwnds were examined. The only error is an unreadable monitor layout, and then nothing is claimed.
func (m *windowMemoryManager) claimWindows(hwnds []windows.Handle, classes map[string]struct{}, budget time.Duration, rep *assignReport) (processed int, err error) {
	var start time.Time
	if budget > 0 {
		start = m.now()
	}
	byRule := make(map[string][]slotCandidate)
	seekers := make(map[uintptr]*slotSeeker)
	var layout layoutKey // read only once somebody needs it: it isn't free
	for _, hwnd := range hwnds {
		if budget > 0 && processed > 0 && m.now().Sub(start) >= budget {
			break
		}
		processed++
		rep.Scanned++
		if _, held := m.claims[hwnd]; held {
			continue
		}
		seeker, covered, examErr := m.examineWindow(hwnd, classes)
		if examErr != nil {
			examErr = fmt.Errorf("claimWindows: HWND=0x%X: %w", hwnd, examErr)
		}
		m.noteProblem(&rep.Problems, scanProblemKey{hwnd: hwnd, op: scanOpExamine}, examErr)
		if covered {
			rep.Matched++
		}
		if seeker == nil {
			continue
		}
		if layout == "" {
			var layoutErr error
			if layout, _, layoutErr = m.src.layout(); layoutErr != nil {
				return processed, fmt.Errorf("claimWindows: %w", layoutErr)
			}
			delete(m.openProblems, scanProblemKey{op: scanOpLayout})
		}
		byRule[seeker.ruleID] = append(byRule[seeker.ruleID], seeker.cand)
		seekers[seeker.cand.ID] = seeker
	}

	for _, ruleID := range slices.Sorted(maps.Keys(byRule)) {
		rule := m.store.ruleByID(ruleID)
		if rule == nil {
			continue // can't happen: matchRule just returned it
		}
		free := slotAnchorsFor(&rule.windowRule, m.claimedSlotsOf(ruleID), layout)
		for _, a := range assignSlots(free, byRule[ruleID]) {
			seeker, ok := seekers[a.ID]
			if !ok {
				rep.Problems = append(rep.Problems, fmt.Errorf("claimWindows: rule %q: assigned an unknown window 0x%X: %w", ruleID, a.ID, errInvalidClaim))
				continue
			}
			ref := slotRef{RuleID: ruleID, Slot: a.Slot}
			if claimErr := m.claim(seeker.hwnd, ref, seeker.owner); claimErr != nil {
				rep.Problems = append(rep.Problems, fmt.Errorf("claimWindows: %w", claimErr))
				continue
			}
			rep.Claimed = append(rep.Claimed, claimedWindow{Hwnd: seeker.hwnd, Ref: ref, Snap: seeker.snap})
		}
	}
	return processed, nil
}

// assignOpenWindows pairs the windows that are open right now with the free slots of the rules covering them, by
// proximity to where each slot remembers its window (assignSlots), and claims those slots. It moves nothing: what
// happens to a claimed window is the restore's business. Windows that are fullscreen, ours, already claimed, or
// without a free slot are left unclaimed. A failure to read one window is a Problem, not an error; an error means
// the whole pass couldn't be done (no layout).
func (m *windowMemoryManager) assignOpenWindows() (assignReport, error) {
	var rep assignReport
	if !m.ready {
		return rep, fmt.Errorf("assignOpenWindows: %w", errManagerNotReady)
	}
	classes := m.store.classNames()
	if len(classes) == 0 {
		return rep, nil
	}
	hwnds := m.listWindows(&rep.Problems)
	if _, err := m.claimWindows(hwnds, classes, 0, &rep); err != nil {
		return rep, fmt.Errorf("assignOpenWindows: %w", err)
	}
	if !m.restoreAtStartup.Load() {
		// Claimed, but left where they are: no restore (claim scheduled one), the sampler seeds its baseline from
		// wherever it finds them, so that isn't mistaken for a placement of the user's either.
		for _, c := range rep.Claimed {
			if cl, ok := m.claims[c.Hwnd]; ok {
				cl.restore = nil
			}
		}
	}
	return rep, nil
}

/* ---------------- Releasing ---------------- */

// staleReason re-reads a claimed window: why it must give up its slot, or "" if it keeps it. An unreadable
// window keeps its claim (err says what couldn't be read). The exe is the cached one: a window's process never
// changes, and a different pid means the HWND now names another window.
func (m *windowMemoryManager) staleReason(hwnd windows.Handle, cl *claimState) (why string, err error) {
	pid, err := m.src.processID(hwnd)
	if err != nil {
		return "", fmt.Errorf("staleReason: %w", err)
	}
	if pid != cl.owner.pid {
		return "its handle now belongs to another process", nil
	}
	class, err := m.src.class(hwnd)
	if err != nil {
		return "", fmt.Errorf("staleReason: %w", err)
	}
	title, err := m.src.title(hwnd)
	if err != nil {
		return "", fmt.Errorf("staleReason: %w", err)
	}
	rule := m.store.ruleByID(cl.ref.RuleID)
	if rule == nil || !rule.matches(cl.owner.exe, class, title) {
		return "it no longer matches its rule", nil
	}
	return "", nil
}

// releaseStaleClaims drops the claims of windows that are gone or no longer match. The slots stay remembered.
func (m *windowMemoryManager) releaseStaleClaims(problems *[]error) (released int) {
	released = m.pruneDeadClaims()
	m.pruneReleasedMarks()
	if released > 0 {
		logf("window position memory: %d window(s) holding a slot no longer exist; the remembered spots are kept", released)
	}
	for _, hwnd := range slices.Sorted(maps.Keys(m.claims)) {
		cl := m.claims[hwnd]
		why, err := m.staleReason(hwnd, cl)
		if err != nil {
			if !m.src.isAlive(hwnd) {
				continue // it died while being read: the next scan prunes it
			}
			err = fmt.Errorf("releaseStaleClaims: HWND=0x%X: %w", hwnd, err)
		}
		m.noteProblem(problems, scanProblemKey{hwnd: hwnd, op: scanOpRecheck}, err)
		if why == "" {
			continue
		}
		m.release(hwnd)
		m.markReleased(hwnd, cl.owner.pid)
		released++
		logf("window position memory: HWND=0x%X gave up rule %q slot %d because %s; the remembered spot is kept", hwnd, cl.ref.RuleID, cl.ref.Slot, why)
	}
	return released
}

/* ---------------- The passes ---------------- */

// scanReport is the outcome of one scan or hint pass.
type scanReport struct {
	assignReport
	Released  int  // claims dropped: the window is gone or no longer matches
	Truncated bool // the time budget ran out before every window was examined

	// Sample is what sampling the claimed windows did in this pass, see windowmemory_sample.go.
	Sample sampleReport

	// Layout is what the layout handling did in this pass, see windowmemory_layout.go.
	Layout layoutReport
}

// beginScan refuses to run a pass inside another one (something in a pass might dispatch messages).
func (m *windowMemoryManager) beginScan() (end func(), err error) {
	if !m.ready {
		return nil, fmt.Errorf("beginScan: %w", errManagerNotReady)
	}
	if m.scanning {
		return nil, fmt.Errorf("beginScan: %w", errScanReentered)
	}
	m.scanning = true
	return func() { m.scanning = false }, nil
}

// claimReporting is claimWindows for a pass: an unreadable layout is a problem (reported once), not an error.
func (m *windowMemoryManager) claimReporting(hwnds []windows.Handle, classes map[string]struct{}, rep *scanReport) (processed int, ok bool) {
	processed, err := m.claimWindows(hwnds, classes, windowScanBudget, &rep.assignReport)
	if err != nil {
		m.noteProblem(&rep.Problems, scanProblemKey{op: scanOpLayout}, fmt.Errorf("claimReporting: %w", err))
		return processed, false
	}
	rep.Truncated = processed < len(hwnds)
	return processed, true
}

// scan is one periodic pass: pick up rule edits, release stale claims, claim what can be claimed.
func (m *windowMemoryManager) scan() (rep scanReport, err error) {
	end, err := m.beginScan()
	if err != nil {
		return rep, fmt.Errorf("scan: %w", err)
	}
	defer end()

	// Before looking at the rules: a first rule added by hand must be noticed even while there are none.
	// No noteProblem: reloadRulesIfChanged already limits how often it fails.
	if _, reloadErr := m.reloadRulesIfChanged(); reloadErr != nil {
		rep.Problems = append(rep.Problems, fmt.Errorf("scan: %w", reloadErr))
	}
	m.forgetProblemsOfDeadWindows()
	rep.Released = m.releaseStaleClaims(&rep.Problems)
	m.watchLayout(&rep.Layout)
	m.settleLayout(&rep.Layout)
	rep.Problems = append(rep.Problems, rep.Layout.Problems...)
	if m.inLayoutQuiet() {
		// The monitors are being changed: the windows are being shoved around by the system, which must not be
		// sampled, and a window claimed now would be paired with a slot by where it was shoved to. The claims of
		// windows that are gone were released above, the rest waits until settleLayout has put everything in line.
		return rep, nil
	}
	rep.Sample = m.sampleClaims(true)
	rep.Problems = append(rep.Problems, rep.Sample.Problems...)

	classes := m.store.classNames()
	if len(classes) == 0 {
		return rep, nil
	}
	hwnds := m.listWindows(&rep.Problems)
	if len(hwnds) == 0 {
		m.scanOffset = 0
		return rep, nil
	}
	offset := m.scanOffset % len(hwnds)
	processed, ok := m.claimReporting(slices.Concat(hwnds[offset:], hwnds[:offset]), classes, &rep)
	if ok {
		m.scanOffset = 0
		if rep.Truncated {
			m.scanOffset = (offset + processed) % len(hwnds)
		}
	}
	return rep, nil
}

// addWindowHint remembers a window that was just shown and reports whether there is something for a hint pass.
func (m *windowMemoryManager) addWindowHint(hwnd windows.Handle) bool {
	if !m.ready || hwnd == 0 {
		return false
	}
	if len(m.hints) < maxWindowHints {
		m.hints[hwnd] = struct{}{}
	}
	return len(m.hints) > 0
}

// scanHinted examines only the top-level windows of the hinted ones.
func (m *windowMemoryManager) scanHinted() (rep scanReport, err error) {
	end, err := m.beginScan()
	if err != nil {
		return rep, fmt.Errorf("scanHinted: %w", err)
	}
	defer end()

	if m.inLayoutQuiet() {
		clear(m.hints) // the periodic scan picks these windows up once the monitors have settled
		return rep, nil
	}

	hinted := slices.Sorted(maps.Keys(m.hints))
	clear(m.hints)
	classes := m.store.classNames()
	if len(classes) == 0 {
		return rep, nil
	}
	var roots []windows.Handle
	for _, hwnd := range hinted {
		root, rootErr := m.src.root(hwnd)
		if rootErr != nil {
			if !m.src.isAlive(hwnd) {
				continue // shown and gone again: normal
			}
			rootErr = fmt.Errorf("scanHinted: HWND=0x%X: %w", hwnd, rootErr)
		}
		m.noteProblem(&rep.Problems, scanProblemKey{hwnd: hwnd, op: scanOpRoot}, rootErr)
		if rootErr == nil && root != 0 && m.src.isVisible(root) && !slices.Contains(roots, root) {
			roots = append(roots, root)
		}
	}
	m.claimReporting(roots, classes, &rep)
	return rep, nil
}

/* ---------------- Timers & events (the live instance) ---------------- */

// armWindowScanTimer starts the countdown to the next periodic scan (no-op if already counting).
func armWindowScanTimer() {
	armMainThreadTimer(windowScanTimerID, windowScanIntervalMs, &windowScanTimerArmed, "window memory scan")
}

func stopWindowScanTimers() {
	disarmMainThreadTimer(windowScanTimerID, &windowScanTimerArmed, "window memory scan")
	disarmMainThreadTimer(windowHintTimerID, &windowHintTimerArmed, "window memory hint")
	disarmMainThreadTimer(windowRestoreTimerID, &windowRestoreTimerArmed, "window memory restore")
	disarmMainThreadTimer(windowSampleTimerID, &windowSampleTimerArmed, "window memory sample")
	disarmMainThreadTimer(windowLayoutTimerID, &windowLayoutTimerArmed, "window memory layout")
}

// noteWindowShown is winEventProc's entry point, so it must stay O(1).
func noteWindowShown(hwnd windows.Handle) {
	m := windowMemory
	if m == nil || !windowMemoryEnabled.Load() {
		return
	}
	armWindowScanTimer() // also revives the periodic scan, should arming it ever have failed
	if m.addWindowHint(hwnd) {
		armMainThreadTimer(windowHintTimerID, windowHintDelayMs, &windowHintTimerArmed, "window memory hint")
	}
}

// runWindowScanPass runs one pass on the live instance and logs what it did and if it was slow.
func runWindowScanPass(what string, pass func(*windowMemoryManager) (scanReport, error)) {
	m := windowMemory
	if m == nil || !windowMemoryEnabled.Load() {
		return
	}
	defer armWindowRestoreTimerIfNeeded(m) // whatever the pass claimed has a restore scheduled now
	start := time.Now()
	rep, err := pass(m)
	if err != nil {
		logf("window position memory: %s: %v", what, err)
		return
	}
	m.reportProblems(what, rep.Problems)
	for _, c := range rep.Claimed {
		logf("window position memory: %s: HWND=0x%X claimed rule %q slot %d", what, c.Hwnd, c.Ref.RuleID, c.Ref.Slot)
	}
	logLayoutReport(what, rep.Layout)
	logSampleReport(what, rep.Sample)
	if rep.Truncated && rateLimitedLogDue(&lastTruncatedWindowScanLogTime, windowScanLogInterval) {
		logf("window position memory: %s ran out of its %v budget after %d window(s); the rest follows later (log rate-limited)", what, windowScanBudget, rep.Scanned)
	}
	if elapsed := time.Since(start); elapsed > Duration5ms && rateLimitedLogDue(&lastSlowWindowScanLogTime, windowScanLogInterval) {
		logf("window position memory: slow %s: %v for %d window(s) (log rate-limited)", what, elapsed, rep.Scanned)
	}
}

// runWindowScanTimer handles the periodic timer. SetTimer is periodic, so it is stopped, the scan runs, and it
// is started again: a slow scan is never followed by an immediate one.
func runWindowScanTimer() {
	disarmMainThreadTimer(windowScanTimerID, &windowScanTimerArmed, "window memory scan")
	runWindowScanPass("scan", (*windowMemoryManager).scan)
	if windowMemory != nil && windowMemoryEnabled.Load() {
		armWindowScanTimer()
	}
}

// runWindowHintTimer handles the one-shot hint timer.
func runWindowHintTimer() {
	disarmMainThreadTimer(windowHintTimerID, &windowHintTimerArmed, "window memory hint")
	runWindowScanPass("shown-window check", (*windowMemoryManager).scanHinted)
}
