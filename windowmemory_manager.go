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
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/sys/windows"
)

// Window position memory, part 5: the MANAGER, which ties the store, the files, the writer and the live windows
// together. Everything here runs on the MAIN thread only (it owns the store, like it owns every other window
// mutating thing in this program), so none of it is synchronized; the only other goroutine involved is the state
// writer, which is handed store.clone() snapshots.

var (
	errManagerNotReady    = errors.New("the window memory manager isn't started")
	errManagerSetup       = errors.New("invalid window memory manager setup")
	errWindowAlreadyClaim = errors.New("window already holds a slot")
	errSlotAlreadyClaimed = errors.New("slot is already held by another window")
	errInvalidClaim       = errors.New("invalid claim")
)

// windowMemoryEnabled gates the whole feature. Persisted like every other systray toggle (see persistedSettings);
// default on (set in main.go's init()), since it only ever acts on windows the user registered.
var windowMemoryEnabled atomic.Bool

// windowMemoryTrackMaximized/windowMemoryTrackMinimized are the feature's sub-settings: whether a window remembered
// as maximized/minimized is put back in that state (and, from the sampling step on, whether those states are
// remembered at all); with one off, such a window is restored as a normal one at its remembered rect. Persisted like
// every other systray toggle (see persistedSettings). Maximized defaults on, minimized off (re-minimizing windows at
// startup would hide them), see init() in main.go.
var (
	windowMemoryTrackMaximized atomic.Bool
	windowMemoryTrackMinimized atomic.Bool
)

// windowMemoryTrackDuplicates is the sub-setting for identical windows (two Notepads): on, each one registered gets a
// slot of its own in the rule that covers them and comes back where it was; off, a rule remembers one window only
// and registering a second identical one is refused. Persisted like every other systray toggle (see
// persistedSettings), default on, see init() in main.go.
var windowMemoryTrackDuplicates atomic.Bool

// windowMemoryRememberMoves is the sub-setting for what happens after a window was registered: on, every placement the
// user gives it (moves, resizes, maximizing/minimizing) is remembered by the sampler; off, only the placement it had when
// it was registered is, and it is restored to that whenever it (re)appears, so remembering a new place means
// un-registering and registering it again. Persisted like every other systray toggle (see persistedSettings), default on,
// see init() in main.go.
var windowMemoryRememberMoves atomic.Bool

// windowMemoryRestoreAtStartup is the sub-setting for the windows that are already open when the feature starts (winbollocks
// was just started, or the master switch was just turned on): on, they are put at their remembered place like any window that
// appears; off, they are claimed but left where they are. Persisted like every other systray toggle (see persistedSettings),
// default off, see init() in main.go.
var windowMemoryRestoreAtStartup atomic.Bool

// windowMemoryRestoreRematched is the sub-setting for a window that was released in this run because it stopped matching
// its rule (eg. its title changed away) and now matches it again: on, it is put back at its remembered place like any
// window that is claimed; off, it is claimed but left where it is (the sampler then seeds its baseline from there). A
// window whose handle now belongs to another process is a new window and always restored. Persisted like every other
// systray toggle (see persistedSettings), default on (the decided behaviour), see init() in main.go.
var windowMemoryRestoreRematched atomic.Bool

// rulesReloadRetryInterval is how long, after the rules file couldn't be (re)loaded, to wait before trying again
// even if the file didn't change (a transient lock by an antivirus or indexer), and the minimum gap between
// failure reports.
const rulesReloadRetryInterval = 30 * time.Second

// windowMemoryManager: see the part header above.
type windowMemoryManager struct {
	files  *windowMemoryFiles
	writer *windowStateWriter
	src    windowSource
	now    func() time.Time // time.Now, replaceable by tests

	// ready is true once start() loaded the files; until then (and if loading failed) nothing is ever written, so
	// files this run couldn't read can't be overwritten.
	ready      bool
	store      *windowMemoryStore
	rulesStamp fileStamp // of the rules file as the store was built from it (or as we last edited it)

	rulesReloadFailed bool
	rulesRetryAt      time.Time

	// claims: which live window holds which slot (never persisted: HWNDs mean nothing across runs). A window
	// holds at most one slot and a slot is held by at most one window.
	claims map[windows.Handle]*claimState

	problemCount int
	lastProblem  string

	// The systray notices, see windowmemory_notify.go. notify is showTrayInfo in the live instance and nil in tests
	// that don't care (a nil notify drops the notices, which were logged anyway); asyncSink collects the problems
	// of other goroutines (the state writer's) for the main thread's next reportProblems.
	notifier  problemNotifier
	notify    func(title, msg string) bool
	asyncSink *asyncProblemSink

	// restoreMaximized/restoreMinimized say whether a remembered maximized/minimized state is put back: the live
	// instance points them at windowMemoryTrackMaximized/windowMemoryTrackMinimized, tests at their own.
	restoreMaximized *atomic.Bool
	restoreMinimized *atomic.Bool

	// trackDuplicates says whether identical windows are remembered separately, one slot each: the live instance
	// points it at windowMemoryTrackDuplicates, tests at their own.
	trackDuplicates *atomic.Bool

	// rememberMoves says whether the sampler records what the user does to a registered window: the live instance points
	// it at windowMemoryRememberMoves, tests at their own.
	rememberMoves *atomic.Bool

	// restoreAtStartup says whether the windows that are open when the feature starts are restored: the live instance
	// points it at windowMemoryRestoreAtStartup, tests at their own.
	restoreAtStartup *atomic.Bool

	// restoreRematched says whether a window that matches its rule again after having been released in this run is
	// restored: the live instance points it at windowMemoryRestoreRematched, tests at their own.
	restoreRematched *atomic.Bool

	// released remembers, per window handle, the PID of the process of the window that gave up its claim because it stopped
	// matching its rule (not because it died); see markReleased/takeRematchMark.
	released map[windows.Handle]uint32

	// Layout change handling, see windowmemory_layout.go.
	layoutQuietUntil     time.Time // the monitors are being changed until then (zero: no quiet period)
	layoutResettle       bool      // a change happened: the claimed windows are put back in line once the quiet period is over
	layoutSettleFailures int       // unreadable layouts in a row while settling
	watchedLayout        layoutKey // the layout key at the previous watch ("" until first seen)
	settledLayout        layoutKey // the layout the claimed windows were last put in line with

	// The scan engine's state, see windowmemory_scan.go.
	scanning     bool
	scanOffset   int // where the next scan starts in the window list, after one that ran out of time
	hints        map[windows.Handle]struct{}
	sampleOffset int                       // where the next periodic sampling pass starts in the sorted claims, after one that ran out of time
	openProblems map[scanProblemKey]string // reported failures that haven't cleared yet
}

func newWindowMemoryManager(files *windowMemoryFiles, writer *windowStateWriter, src windowSource) (*windowMemoryManager, error) {
	if files == nil || writer == nil || src == nil {
		return nil, fmt.Errorf("newWindowMemoryManager: nil files, writer or source: %w", errManagerSetup)
	}
	return &windowMemoryManager{
		files:            files,
		writer:           writer,
		src:              src,
		now:              time.Now,
		claims:           make(map[windows.Handle]*claimState),
		hints:            make(map[windows.Handle]struct{}),
		openProblems:     make(map[scanProblemKey]string),
		restoreMaximized: &windowMemoryTrackMaximized,
		restoreMinimized: &windowMemoryTrackMinimized,
		trackDuplicates:  &windowMemoryTrackDuplicates,
		rememberMoves:    &windowMemoryRememberMoves,
		restoreAtStartup: &windowMemoryRestoreAtStartup,
		restoreRematched: &windowMemoryRestoreRematched,
		released:         make(map[windows.Handle]uint32),
	}, nil
}

/* ---------------- Problems & status ---------------- */

// reportProblems logs every problem (and queues it for the aggregated systray notice, see windowmemory_notify.go) and
// remembers the last one for the status line. Problems found on other goroutines (the state writer's) are taken in too.
func (m *windowMemoryManager) reportProblems(where string, problems []error) {
	for _, p := range m.withAsyncProblems(problems) {
		if p == nil {
			continue
		}
		m.problemCount++
		m.lastProblem = p.Error()
		logf("window position memory: %s: %v", where, p)
		m.queueNotice(p)
	}
	m.flushNotices()
}

// windowMemoryStatus is what the (later) read-only systray status line shows.
type windowMemoryStatus struct {
	Ready       bool
	Rules       int
	Slots       int
	Claimed     int
	Problems    int
	LastProblem string
}

func (m *windowMemoryManager) status() windowMemoryStatus {
	rules, slots := m.store.counts() // nil-safe
	return windowMemoryStatus{
		Ready:       m.ready,
		Rules:       rules,
		Slots:       slots,
		Claimed:     len(m.claims),
		Problems:    m.problemCount,
		LastProblem: m.lastProblem,
	}
}

/* ---------------- Loading ---------------- */

// adopt makes load the store in use: claims that no longer point at an existing slot are dropped and the load's
// problems reported (so a bad pattern is reported once per file load, not once per scan).
func (m *windowMemoryManager) adopt(where string, load windowMemoryLoad) {
	m.store = load.Store
	m.rulesStamp = load.RulesStamp
	m.rulesReloadFailed = false
	dropped := m.pruneClaimsToStore()
	m.reportProblems(where, load.Problems)
	if load.StateRecoveredFromStaging {
		logf("window position memory: %s: the state file was recovered from a leftover staging copy of an interrupted write", where)
	}
	if load.StateQuarantinedAs != "" {
		logf("window position memory: %s: the unusable state file was moved to %q", where, load.StateQuarantinedAs)
	}
	if dropped > 0 {
		logf("window position memory: %s: %d window(s) no longer hold a slot because their rule or slot is gone", where, dropped)
	}
}

// start loads both files. On error the manager stays not ready and nothing will ever be written.
func (m *windowMemoryManager) start() error {
	load, err := m.files.loadAll()
	if err != nil {
		return fmt.Errorf("windowMemoryManager.start: %w", err)
	}
	m.adopt("startup load", load)
	m.ready = true
	return nil
}

// markRulesReloadFailed starts the retry gate, see reloadRulesIfChanged.
func (m *windowMemoryManager) markRulesReloadFailed() {
	m.rulesReloadFailed = true
	m.rulesRetryAt = m.now().Add(rulesReloadRetryInterval)
}

// reloadRulesIfChanged re-reads the rules file if it changed (by (mtime,size) stamp) since the store was built.
// The new rules keep the remembered slots of the old store. If it can't be read, the old store stays in use and
// the attempt is not repeated before rulesReloadRetryInterval has passed (when it is retried even if unchanged),
// so a persistent problem is reported once per interval instead of once per scan.
func (m *windowMemoryManager) reloadRulesIfChanged() (reloaded bool, err error) {
	if !m.ready {
		return false, fmt.Errorf("reloadRulesIfChanged: %w", errManagerNotReady)
	}
	if m.rulesReloadFailed && m.now().Before(m.rulesRetryAt) {
		return false, nil
	}
	changed, cur, statErr := m.files.rulesChanged(m.rulesStamp)
	if statErr != nil {
		m.markRulesReloadFailed()
		return false, fmt.Errorf("reloadRulesIfChanged: %w", statErr)
	}
	if !changed && !m.rulesReloadFailed {
		return false, nil
	}
	load, loadErr := m.files.reloadRules(m.store)
	if loadErr != nil {
		m.markRulesReloadFailed()
		m.rulesStamp = cur
		return false, fmt.Errorf("reloadRulesIfChanged: %w", loadErr)
	}
	m.adopt("rules file reloaded", load)
	return true, nil
}

// persistState hands the writer a snapshot of the store (see windowStateWriter for when it hits the disk).
func (m *windowMemoryManager) persistState() error {
	if !m.ready {
		return fmt.Errorf("persistState: %w", errManagerNotReady)
	}
	if err := m.writer.Submit(m.store.clone()); err != nil {
		return fmt.Errorf("persistState: %w", err)
	}
	return nil
}

// shutdown writes what is pending and stops the writer. Idempotent.
func (m *windowMemoryManager) shutdown() error {
	m.ready = false
	if err := m.writer.Close(); err != nil {
		return fmt.Errorf("windowMemoryManager.shutdown: %w", err)
	}
	return nil
}

/* ---------------- Claims ---------------- */

// claim records that hwnd holds the slot ref. owner is what its later rechecks compare against.
func (m *windowMemoryManager) claim(hwnd windows.Handle, ref slotRef, owner claimOwner) error {
	if hwnd == 0 {
		return fmt.Errorf("claim: HWND is 0: %w", errInvalidClaim)
	}
	rule := m.store.ruleByID(ref.RuleID)
	if rule == nil {
		return fmt.Errorf("claim: rule %q: %w", ref.RuleID, errUnknownRule)
	}
	if ref.Slot < 0 || ref.Slot >= len(rule.Slots) {
		return fmt.Errorf("claim: rule %q has %d slot(s), not slot %d: %w", ref.RuleID, len(rule.Slots), ref.Slot, errBadSlotIndex)
	}
	if cur, held := m.claims[hwnd]; held {
		return fmt.Errorf("claim: HWND=0x%X already holds rule %q slot %d: %w", hwnd, cur.ref.RuleID, cur.ref.Slot, errWindowAlreadyClaim)
	}
	for other, c := range m.claims {
		if c.ref == ref {
			return fmt.Errorf("claim: rule %q slot %d is held by HWND=0x%X: %w", ref.RuleID, ref.Slot, other, errSlotAlreadyClaimed)
		}
	}
	cl := &claimState{ref: ref, owner: owner, restore: m.newPendingRestore()}
	if m.takeRematchMark(hwnd, owner.pid) && !m.restoreRematched.Load() {
		cl.restore = nil // see windowMemoryRestoreRematched: it stays where it is, the sampler seeds its baseline from there
		logf("window position memory: HWND=0x%X matches rule %q again after having been released in this run; leaving it where it is (restoring rematched windows is off in the systray)", hwnd, ref.RuleID)
	}
	m.claims[hwnd] = cl
	return nil
}

// release forgets hwnd's claim (the slot stays remembered), reporting whether it held one.
func (m *windowMemoryManager) release(hwnd windows.Handle) bool {
	_, held := m.claims[hwnd]
	delete(m.claims, hwnd)
	return held
}

// maxReleasedMarks bounds m.released (dead windows are pruned on every scan, so this only matters for a pathological number of windows).
const maxReleasedMarks = 1024

// markReleased remembers that the window hwnd of process pid gave up its claim because it stopped matching its rule.
func (m *windowMemoryManager) markReleased(hwnd windows.Handle, pid uint32) {
	if m.released == nil {
		m.released = make(map[windows.Handle]uint32)
	}
	if _, known := m.released[hwnd]; !known && len(m.released) >= maxReleasedMarks {
		return // not remembered: such a window is simply restored when it matches again, the safe default
	}
	m.released[hwnd] = pid
}

// takeRematchMark forgets the mark of hwnd and reports whether it was one of a window of the very same process, ie.
// whether this claim is a rematch (a reused handle of another process is a new window).
func (m *windowMemoryManager) takeRematchMark(hwnd windows.Handle, pid uint32) bool {
	releasedPID, ok := m.released[hwnd]
	if !ok {
		return false
	}
	delete(m.released, hwnd)
	return releasedPID == pid
}

// pruneReleasedMarks forgets the marks of windows that no longer exist (their handles may be reused).
func (m *windowMemoryManager) pruneReleasedMarks() {
	for hwnd := range m.released {
		if !m.src.isAlive(hwnd) {
			delete(m.released, hwnd)
		}
	}
}

// claimedSlotsOf returns which slots of rule ruleID are held by a live window.
func (m *windowMemoryManager) claimedSlotsOf(ruleID string) map[int]bool {
	out := make(map[int]bool)
	for _, cl := range m.claims {
		if cl.ref.RuleID == ruleID {
			out[cl.ref.Slot] = true
		}
	}
	return out
}

// afterSlotRemoved fixes the claims after slot removed of rule ruleID was removed from the store (removal
// renumbers the slots after it): the window that held it, if any, is released and returned; the claims on
// higher slots move down by one.
func (m *windowMemoryManager) afterSlotRemoved(ruleID string, removed int) (released windows.Handle) {
	for hwnd, cl := range m.claims {
		if cl.ref.RuleID != ruleID {
			continue
		}
		switch {
		case cl.ref.Slot == removed:
			released = hwnd
			delete(m.claims, hwnd)
		case cl.ref.Slot > removed:
			cl.ref.Slot--
		}
	}
	return released
}

// dropClaimsOfRule releases every window holding a slot of rule ruleID and returns how many there were.
func (m *windowMemoryManager) dropClaimsOfRule(ruleID string) int {
	n := 0
	for hwnd, cl := range m.claims {
		if cl.ref.RuleID == ruleID {
			delete(m.claims, hwnd)
			n++
		}
	}
	return n
}

// pruneClaimsToStore drops the claims whose rule or slot doesn't exist in the current store.
func (m *windowMemoryManager) pruneClaimsToStore() int {
	n := 0
	for hwnd, cl := range m.claims {
		rule := m.store.ruleByID(cl.ref.RuleID)
		if rule == nil || cl.ref.Slot < 0 || cl.ref.Slot >= len(rule.Slots) {
			delete(m.claims, hwnd)
			n++
		}
	}
	return n
}

// pruneDeadClaims drops the claims of windows that no longer exist (their HWND values may be reused by
// unrelated windows later) and returns how many.
func (m *windowMemoryManager) pruneDeadClaims() int {
	n := 0
	for hwnd := range m.claims {
		if !m.src.isAlive(hwnd) {
			delete(m.claims, hwnd)
			n++
		}
	}
	return n
}

/* ---------------- Identifying windows ---------------- */

// identify reads hwnd's identity, but only if its class is one some rule mentions (classes, lower-cased): the
// class is the cheap pre-filter, the exe and the title are only read for windows that pass it. relevant is false
// for a window that doesn't pass, or that vanished meanwhile (both normal and silent); an error means a
// window of an interesting class whose exe or title couldn't be read.
func (m *windowMemoryManager) identify(hwnd windows.Handle, classes map[string]struct{}) (who windowIdentity, relevant bool, err error) {
	class, err := m.src.class(hwnd)
	if err != nil {
		if !m.src.isAlive(hwnd) {
			return windowIdentity{}, false, nil // it died between listing and reading it
		}
		return windowIdentity{}, false, fmt.Errorf("identify: %w", err)
	}
	if _, ok := classes[strings.ToLower(class)]; !ok {
		return windowIdentity{}, false, nil
	}
	exe, err := m.src.exeName(hwnd)
	if err != nil {
		return windowIdentity{}, true, fmt.Errorf("identify: %w", err)
	}
	title, err := m.src.title(hwnd)
	if err != nil {
		return windowIdentity{}, true, fmt.Errorf("identify: %w", err)
	}
	return windowIdentity{Exe: exe, Class: class, Title: title}, true, nil
}

/* ---------------- Startup assignment ---------------- */

// claimedWindow is a window that was just paired with a slot.
type claimedWindow struct {
	Hwnd windows.Handle
	Ref  slotRef
	Snap windowSnapshot // how the window looked when it was claimed
}

// assignReport is the outcome of assignOpenWindows.
type assignReport struct {
	Claimed  []claimedWindow
	Scanned  int     // visible top-level windows looked at
	Matched  int     // windows covered by a rule (whether or not a slot was free for them)
	Problems []error // only the failures not already reported by an earlier pass
}

/* ---------------- The live instance ---------------- */

// windowMemory is the live feature instance: created by startWindowMemory (runApplication), stopped by
// stopWindowMemory (deinit); main thread only.
var windowMemory *windowMemoryManager

// startWindowMemory sets the feature up. Nothing in here is fatal: if the files can't be read the feature stays
// off for this run (and writes nothing), and the rest of the program carries on.
func startWindowMemory() {
	if windowMemory != nil {
		logf("window position memory: already running, not starting it again")
		return
	}
	if !windowMemoryEnabled.Load() {
		logf("window position memory is turned off (windowMemoryEnabled in %s)", settingsFilePath)
		return
	}
	files, err := defaultWindowMemoryFiles()
	if err != nil {
		logf("window position memory: off for this run: %v", err)
		return
	}
	sink := &asyncProblemSink{} // the writer goroutine's failures, handed over to the main thread: see reportProblems
	writer, err := newWindowStateWriter(files, stateWriteDebounce, stateWriteMaxDelay, sink.add)
	if err != nil {
		logf("window position memory: off for this run: %v", err)
		return
	}
	closeWriter := func() {
		if closeErr := writer.Close(); closeErr != nil {
			logf("window position memory: closing the state writer: %v", closeErr)
		}
	}
	m, err := newWindowMemoryManager(files, writer, win32WindowSource{})
	if err != nil {
		logf("window position memory: off for this run: %v", err)
		closeWriter()
		return
	}
	m.asyncSink = sink
	m.notify = showTrayInfo // before start(): problems found while loading the files are announced too
	if err = m.start(); err != nil {
		logf("window position memory: off for this run, and nothing will be written: %v", err)
		showTrayInfo(selfName, "Window position memory is off for this run: its files couldn't be read (see the log).")
		closeWriter()
		return
	}
	windowMemory = m

	rep, err := m.assignOpenWindows()
	if err != nil {
		logf("window position memory: matching the open windows to remembered spots failed: %v", err)
	}
	m.reportProblems("startup window matching", rep.Problems)
	st := m.status()
	startupNote := "each claimed window is put at its spot in a moment"
	if !m.restoreAtStartup.Load() {
		startupNote = "they are left where they are, restoring the windows that were already open is off in the systray"
	}
	logf("window position memory: %d rule(s), %d remembered spot(s); of %d visible window(s), %d are covered by a rule and %d claimed a spot (%s)",
		st.Rules, st.Slots, rep.Scanned, rep.Matched, len(rep.Claimed), startupNote)
	armWindowScanTimer()
	armWindowRestoreTimerIfNeeded(m)
}

// stopWindowMemory flushes and stops the feature. Idempotent.
func stopWindowMemory() {
	m := windowMemory
	windowMemory = nil
	stopWindowScanTimers()
	if m == nil {
		return
	}
	if err := m.shutdown(); err != nil {
		logf("window position memory: shutting down: %v", err)
	}
}
