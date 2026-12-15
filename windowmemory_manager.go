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
	claims map[windows.Handle]slotRef

	problemCount int
	lastProblem  string
}

func newWindowMemoryManager(files *windowMemoryFiles, writer *windowStateWriter, src windowSource) (*windowMemoryManager, error) {
	if files == nil || writer == nil || src == nil {
		return nil, fmt.Errorf("newWindowMemoryManager: nil files, writer or source: %w", errManagerSetup)
	}
	return &windowMemoryManager{
		files:  files,
		writer: writer,
		src:    src,
		now:    time.Now,
		claims: make(map[windows.Handle]slotRef),
	}, nil
}

/* ---------------- Problems & status ---------------- */

// reportProblems logs every problem (the systray reporting comes on top of this later) and remembers the last one
// for the status line.
func (m *windowMemoryManager) reportProblems(where string, problems []error) {
	for _, p := range problems {
		if p == nil {
			continue
		}
		m.problemCount++
		m.lastProblem = p.Error()
		logf("window position memory: %s: %v", where, p)
	}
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

// claim records that hwnd holds the slot ref.
func (m *windowMemoryManager) claim(hwnd windows.Handle, ref slotRef) error {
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
		return fmt.Errorf("claim: HWND=0x%X already holds rule %q slot %d: %w", hwnd, cur.RuleID, cur.Slot, errWindowAlreadyClaim)
	}
	for other, r := range m.claims {
		if r == ref {
			return fmt.Errorf("claim: rule %q slot %d is held by HWND=0x%X: %w", ref.RuleID, ref.Slot, other, errSlotAlreadyClaimed)
		}
	}
	m.claims[hwnd] = ref
	return nil
}

// release forgets hwnd's claim (the slot stays remembered), reporting whether it held one.
func (m *windowMemoryManager) release(hwnd windows.Handle) bool {
	_, held := m.claims[hwnd]
	delete(m.claims, hwnd)
	return held
}

// claimedSlotsOf returns which slots of rule ruleID are held by a live window.
func (m *windowMemoryManager) claimedSlotsOf(ruleID string) map[int]bool {
	out := make(map[int]bool)
	for _, ref := range m.claims {
		if ref.RuleID == ruleID {
			out[ref.Slot] = true
		}
	}
	return out
}

// afterSlotRemoved fixes the claims after slot removed of rule ruleID was removed from the store (removal
// renumbers the slots after it): the window that held it, if any, is released and returned; the claims on
// higher slots move down by one.
func (m *windowMemoryManager) afterSlotRemoved(ruleID string, removed int) (released windows.Handle) {
	for hwnd, ref := range m.claims {
		if ref.RuleID != ruleID {
			continue
		}
		switch {
		case ref.Slot == removed:
			released = hwnd
			delete(m.claims, hwnd)
		case ref.Slot > removed:
			ref.Slot--
			m.claims[hwnd] = ref
		}
	}
	return released
}

// dropClaimsOfRule releases every window holding a slot of rule ruleID and returns how many there were.
func (m *windowMemoryManager) dropClaimsOfRule(ruleID string) int {
	n := 0
	for hwnd, ref := range m.claims {
		if ref.RuleID == ruleID {
			delete(m.claims, hwnd)
			n++
		}
	}
	return n
}

// pruneClaimsToStore drops the claims whose rule or slot doesn't exist in the current store.
func (m *windowMemoryManager) pruneClaimsToStore() int {
	n := 0
	for hwnd, ref := range m.claims {
		rule := m.store.ruleByID(ref.RuleID)
		if rule == nil || ref.Slot < 0 || ref.Slot >= len(rule.Slots) {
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
	Scanned  int // visible top-level windows looked at
	Matched  int // windows covered by a rule (whether or not a slot was free for them)
	Problems []error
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
	layout, _, err := m.src.layout()
	if err != nil {
		return rep, fmt.Errorf("assignOpenWindows: %w", err)
	}
	hwnds, walkErr := m.src.topLevelWindows(maxZOrderWalkSteps)
	if walkErr != nil {
		rep.Problems = append(rep.Problems, fmt.Errorf("assignOpenWindows: %w", walkErr))
	}

	type candidateInfo struct {
		hwnd windows.Handle
		snap windowSnapshot
	}
	byRule := make(map[string][]slotCandidate)
	info := make(map[uintptr]candidateInfo)
	for _, hwnd := range hwnds {
		rep.Scanned++
		if m.src.isOwn(hwnd) {
			continue
		}
		if _, held := m.claims[hwnd]; held {
			continue
		}
		who, relevant, identErr := m.identify(hwnd, classes)
		if identErr != nil {
			rep.Problems = append(rep.Problems, fmt.Errorf("assignOpenWindows: HWND=0x%X: %w", hwnd, identErr))
			continue
		}
		if !relevant {
			continue
		}
		rule := m.store.matchRule(who)
		if rule == nil {
			continue
		}
		snap, snapErr := m.src.snapshot(hwnd)
		if snapErr != nil {
			rep.Problems = append(rep.Problems, fmt.Errorf("assignOpenWindows: HWND=0x%X: %w", hwnd, snapErr))
			continue
		}
		if snap.Fullscreen {
			continue
		}
		rep.Matched++
		order, orderErr := m.src.startOrder(hwnd)
		if orderErr != nil {
			order = math.MaxUint64 // can't tell how old it is: it goes last among equals
			rep.Problems = append(rep.Problems, fmt.Errorf("assignOpenWindows: HWND=0x%X: %w", hwnd, orderErr))
		}
		byRule[rule.ID] = append(byRule[rule.ID], slotCandidate{ID: uintptr(hwnd), Order: order, Rect: snap.Rect})
		info[uintptr(hwnd)] = candidateInfo{hwnd: hwnd, snap: snap}
	}

	for _, ruleID := range slices.Sorted(maps.Keys(byRule)) {
		rule := m.store.ruleByID(ruleID)
		if rule == nil {
			continue // can't happen: matchRule just returned it
		}
		free := slotAnchorsFor(&rule.windowRule, m.claimedSlotsOf(ruleID), layout)
		for _, a := range assignSlots(free, byRule[ruleID]) {
			ci, ok := info[a.ID]
			if !ok {
				rep.Problems = append(rep.Problems, fmt.Errorf("assignOpenWindows: rule %q: assigned an unknown window 0x%X: %w", ruleID, a.ID, errInvalidClaim))
				continue
			}
			ref := slotRef{RuleID: ruleID, Slot: a.Slot}
			if claimErr := m.claim(ci.hwnd, ref); claimErr != nil {
				rep.Problems = append(rep.Problems, fmt.Errorf("assignOpenWindows: %w", claimErr))
				continue
			}
			rep.Claimed = append(rep.Claimed, claimedWindow{Hwnd: ci.hwnd, Ref: ref, Snap: ci.snap})
		}
	}
	return rep, nil
}

/* ---------------- The live instance ---------------- */

// windowMemory is the live feature instance: created by startWindowMemory (runApplication), stopped by
// stopWindowMemory (deinit); main thread only.
var windowMemory *windowMemoryManager

// startWindowMemory sets the feature up. Nothing in here is fatal: if the files can't be read the feature stays
// off for this run (and writes nothing), and the rest of the program carries on.
func startWindowMemory() {
	if !windowMemoryEnabled.Load() {
		logf("window position memory is turned off (windowMemoryEnabled in %s)", settingsFilePath)
		return
	}
	files, err := defaultWindowMemoryFiles()
	if err != nil {
		logf("window position memory: off for this run: %v", err)
		return
	}
	writer, err := newWindowStateWriter(files, stateWriteDebounce, stateWriteMaxDelay, nil)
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
	logf("window position memory: %d rule(s), %d remembered spot(s); of %d visible window(s), %d are covered by a rule and %d got their spot back",
		st.Rules, st.Slots, rep.Scanned, rep.Matched, len(rep.Claimed))
}

// stopWindowMemory flushes and stops the feature. Idempotent.
func stopWindowMemory() {
	m := windowMemory
	windowMemory = nil
	if m == nil {
		return
	}
	if err := m.shutdown(); err != nil {
		logf("window position memory: shutting down: %v", err)
	}
}