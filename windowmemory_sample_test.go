//go:build windows && amd64

package main

import (
	"errors"
	"runtime"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"github.com/workturnedplay/wincoe"
)

func (f *fakeSource) inMoveSizeLoop(h windows.Handle) (bool, error) {
	w, err := f.get(h)
	if err != nil {
		return false, wrapFake(err)
	}
	return w.inLoop, nil
}

// settleRestore runs the restore of the claimed windows to its end (write, then verification).
func settleRestore(t *testing.T, m *windowMemoryManager, clock *time.Time) {
	t.Helper()
	*clock = clock.Add(restoreDetectDelay)
	mustRestoreDue(t, m)
	if m.hasPendingRestores() {
		*clock = clock.Add(restoreVerifyDelay)
		mustRestoreDue(t, m)
	}
}

// scanSample runs one periodic scan and returns what its sampling did.
func scanSample(t *testing.T, m *windowMemoryManager) sampleReport {
	t.Helper()
	return mustPass(t, m.scan).Sample
}

func mustSampleDue(t *testing.T, m *windowMemoryManager) sampleReport {
	t.Helper()
	rep, err := m.sampleDue()
	mustSucceed(t, err)
	return rep
}

// storedPlacement returns what slot of rule r1 remembers for layout, and whether that is an entry of that very layout.
func storedPlacement(t *testing.T, m *windowMemoryManager, slot int, layout layoutKey) (windowPlacement, bool) {
	t.Helper()
	rule := m.store.ruleByID("r1")
	if rule == nil || slot >= len(rule.Slots) {
		t.Fatalf("rule r1 or its slot %d is gone", slot)
	}
	p, exact, ok := rule.Slots[slot].lookup(layout)
	if !ok {
		t.Fatalf("slot %d remembers nothing", slot)
	}
	return p, exact
}

func TestSampleRecordsAMovedWindowOnceItSitsStill(t *testing.T) {
	src := newFakeSource()
	win := src.add(1, notepadWindow(snapAt(0, 0, 400, 300)))
	m, clock := newRestoreTestManager(t, src, slotAtRect(t, "L", snapAt(0, 0, 400, 300)))
	claimForRestore(t, m, 1, 0)
	settleRestore(t, m, clock)

	if rep := scanSample(t, m); rep.Sampled != 1 || len(rep.Recorded) != 0 {
		t.Fatalf("an unmoved window records nothing: %+v", rep)
	}
	moved := testRect(100, 50, 500, 350)
	win.snap.Rect = moved
	if rep := scanSample(t, m); len(rep.Recorded) != 0 {
		t.Fatalf("a rect that just changed isn't known to be done changing: %+v", rep)
	}
	rep := scanSample(t, m)
	if len(rep.Recorded) != 1 || rep.Recorded[0].Placement.Rect != moved || len(rep.Problems) != 0 {
		t.Fatalf("a window that sits still at a new place is recorded: %+v", rep)
	}
	if p, exact := storedPlacement(t, m, 0, "L"); !exact || p.Rect != moved || p.State != windowStateNormal {
		t.Errorf("stored: %+v exact=%v", p, exact)
	}
	if rep = scanSample(t, m); len(rep.Recorded) != 0 {
		t.Errorf("the same place isn't recorded again: %+v", rep)
	}

	mustSucceed(t, m.writer.Flush())
	if l, ok := stateLeft(m.files); !ok || l != 100 {
		t.Errorf("the state file must have been handed the new placement: %d %v", l, ok)
	}
}

func TestSampleExplicitTriggerRecordsRightAway(t *testing.T) {
	src := newFakeSource()
	win := src.add(1, notepadWindow(snapAt(0, 0, 400, 300)))
	m, clock := newRestoreTestManager(t, src, slotAtRect(t, "L", snapAt(0, 0, 400, 300)))
	claimForRestore(t, m, 1, 0)
	settleRestore(t, m, clock)

	moved := testRect(100, 50, 500, 350)
	win.snap.Rect = moved
	m.noteMoveSizeEnded(1)
	if !m.hasPendingSampleTriggers() {
		t.Fatal("the end of a native move must ask for a sample")
	}
	rep := mustSampleDue(t, m)
	if len(rep.Recorded) != 1 || rep.Recorded[0].Placement.Rect != moved {
		t.Fatalf("a window known to be done moving is recorded by one sample: %+v", rep)
	}
	if m.hasPendingSampleTriggers() {
		t.Error("the trigger must be consumed")
	}
}

func TestSampleWaitsForAPendingRestore(t *testing.T) {
	src := newFakeSource()
	src.add(1, notepadWindow(snapAt(500, 400, 900, 700)))
	m, _ := newRestoreTestManager(t, src, slotAtRect(t, "L", snapAt(0, 0, 400, 300)))
	claimForRestore(t, m, 1, 0)

	if rep := scanSample(t, m); rep.Sampled != 0 || len(rep.Recorded) != 0 {
		t.Fatalf("a window being put back isn't sampled: %+v", rep)
	}
	m.noteMoveSizeEnded(1)
	if rep := mustSampleDue(t, m); rep.Sampled != 0 || !m.hasPendingSampleTriggers() {
		t.Errorf("the trigger waits for the restore to end: %+v pending=%v", rep, m.hasPendingSampleTriggers())
	}
}

func TestSampleLeavesAWindowInAModalMoveLoopAlone(t *testing.T) {
	src := newFakeSource()
	win := src.add(1, notepadWindow(snapAt(0, 0, 400, 300)))
	m, clock := newRestoreTestManager(t, src, slotAtRect(t, "L", snapAt(0, 0, 400, 300)))
	claimForRestore(t, m, 1, 0)
	settleRestore(t, m, clock)

	moved := testRect(100, 50, 500, 350)
	win.snap.Rect = moved
	win.inLoop = true
	for i := 0; i < 3; i++ {
		if rep := scanSample(t, m); rep.Sampled != 0 || len(rep.Recorded) != 0 {
			t.Fatalf("scan %d: a window being dragged by the user isn't sampled: %+v", i, rep)
		}
	}
	m.noteMoveSizeEnded(1)
	if rep := mustSampleDue(t, m); rep.Sampled != 0 || !m.hasPendingSampleTriggers() {
		t.Fatalf("the trigger stays while the loop flag is still set: %+v", rep)
	}
	win.inLoop = false
	if rep := mustSampleDue(t, m); len(rep.Recorded) != 1 || rep.Recorded[0].Placement.Rect != moved {
		t.Errorf("once the loop is over the final place is recorded: %+v", rep)
	}
}

func TestSampleAfterAGestureTakesTheStateBeforeItAsCurrent(t *testing.T) {
	src := newFakeSource()
	maximized := windowSnapshot{State: windowStateMaximized, Rect: testRect(0, 0, 400, 300)}
	win := src.add(1, notepadWindow(maximized))
	m, clock := newRestoreTestManager(t, src, slotWithPlacement(t, windowPlacement{Rect: testRect(0, 0, 400, 300), State: windowStateMaximized}))
	claimForRestore(t, m, 1, 0)
	settleRestore(t, m, clock)
	if len(src.writes) != 0 {
		t.Fatalf("a window that is already maximized on the right monitor isn't touched: %+v", src.writes)
	}

	// The user drags it with our winkey+LMB gesture: that un-maximizes it and moves it elsewhere.
	moved := testRect(500, 400, 900, 700)
	src.gestureOn = 1
	win.snap = windowSnapshot{State: windowStateNormal, Rect: moved}
	if rep := scanSample(t, m); rep.Sampled != 0 || len(rep.Recorded) != 0 {
		t.Fatalf("nothing is sampled during a gesture: %+v", rep)
	}
	src.gestureOn = 0
	if !m.noteGestureEnded(1, false) {
		t.Fatal("a claimed window's gesture end must be accepted")
	}
	*clock = clock.Add(sampleGestureEndDelay)
	rep := mustSampleDue(t, m)
	if len(rep.Recorded) != 1 || rep.Reapplied != 0 || m.hasPendingRestores() {
		t.Fatalf("the window must NOT be snapped back after the user dragged it: %+v", rep)
	}
	if p, _ := storedPlacement(t, m, 0, "L"); p.Rect != moved || p.State != windowStateNormal {
		t.Errorf("the dragged place and the normal state are remembered: %+v", p)
	}
}

func TestSampleCancelledGestureWaitsForStability(t *testing.T) {
	src := newFakeSource()
	win := src.add(1, notepadWindow(snapAt(0, 0, 400, 300)))
	m, clock := newRestoreTestManager(t, src, slotAtRect(t, "L", snapAt(0, 0, 400, 300)))
	claimForRestore(t, m, 1, 0)
	settleRestore(t, m, clock)

	win.snap.Rect = testRect(100, 50, 500, 350) // the cancel hasn't landed yet
	m.noteGestureEnded(1, true)
	*clock = clock.Add(sampleGestureEndDelay)
	if rep := mustSampleDue(t, m); len(rep.Recorded) != 0 {
		t.Fatalf("a cancelled gesture's window may still be changing: %+v", rep)
	}
	win.snap.Rect = testRect(0, 0, 400, 300) // the async cancel landed
	if rep := scanSample(t, m); len(rep.Recorded) != 0 {
		t.Errorf("back at the remembered place nothing is recorded: %+v", rep)
	}
	if p, _ := storedPlacement(t, m, 0, "L"); p.Rect != testRect(0, 0, 400, 300) {
		t.Errorf("stored: %+v", p)
	}
}

func TestSampleUnmaximizedElsewhereIsPutBack(t *testing.T) {
	src := newFakeSource()
	win := src.add(1, notepadWindow(windowSnapshot{State: windowStateMaximized, Rect: testRect(0, 0, 400, 300)}))
	m, clock := newRestoreTestManager(t, src, slotWithPlacement(t, windowPlacement{Rect: testRect(0, 0, 400, 300), State: windowStateMaximized}))
	claimForRestore(t, m, 1, 0)
	settleRestore(t, m, clock)

	win.snap = windowSnapshot{State: windowStateNormal, Rect: testRect(500, 400, 900, 700)} // the restore button put it elsewhere
	rep := scanSample(t, m)
	if rep.Reapplied != 1 || len(rep.Recorded) != 1 || m.claims[1].restore == nil {
		t.Fatalf("its state is recorded and its restore scheduled again: %+v", rep)
	}
	if p, _ := storedPlacement(t, m, 0, "L"); p.State != windowStateNormal || p.Rect != testRect(0, 0, 400, 300) {
		t.Errorf("the remembered rect stays, the state is now normal: %+v", p)
	}
	*clock = clock.Add(restoreDetectDelay)
	mustRestoreDue(t, m)
	if win.snap.Rect != testRect(0, 0, 400, 300) {
		t.Errorf("the window must be put back at its remembered rect: %+v (writes %+v)", win.snap, src.writes)
	}
}

func TestSampleKeepsARememberedStateThatIsNotTracked(t *testing.T) {
	src := newFakeSource()
	win := src.add(1, notepadWindow(snapAt(500, 400, 900, 700)))
	m, clock := newRestoreTestManager(t, src, slotWithPlacement(t, windowPlacement{Rect: testRect(0, 0, 400, 300), State: windowStateMaximized}))
	m.restoreMaximized.Store(false)
	claimForRestore(t, m, 1, 0)
	settleRestore(t, m, clock)
	if win.snap.Rect != testRect(0, 0, 400, 300) || win.snap.State != windowStateNormal {
		t.Fatalf("with maximized restoring off it is put back as a normal window: %+v", win.snap)
	}
	if rep := scanSample(t, m); len(rep.Recorded) != 0 {
		t.Fatalf("being normal while maximized is remembered isn't a change: %+v", rep)
	}

	moved := testRect(100, 50, 500, 350)
	win.snap.Rect = moved
	scanSample(t, m)
	if rep := scanSample(t, m); len(rep.Recorded) != 1 {
		t.Fatalf("a real move is recorded: %+v", rep)
	}
	if p, _ := storedPlacement(t, m, 0, "L"); p.Rect != moved || p.State != windowStateMaximized {
		t.Errorf("the rect follows the user, the remembered maximized state stays: %+v", p)
	}
}

func TestSampleRecordsOnlyRealMovesUnderAnotherLayout(t *testing.T) {
	var slot windowSlot
	mustSucceed(t, slot.set("OLD", windowPlacement{Rect: testRect(1870, 100, 2670, 700)}))
	src := newFakeSource()
	win := src.add(1, notepadWindow(snapAt(1120, 100, 1920, 700))) // where fitRectToMonitors puts the remembered rect
	m, clock := newRestoreTestManager(t, src, slot)
	claimForRestore(t, m, 1, 0)
	settleRestore(t, m, clock)

	for i := 0; i < 3; i++ {
		if rep := scanSample(t, m); len(rep.Recorded) != 0 {
			t.Fatalf("scan %d: the fitted rect must not be recorded as if the user had placed it: %+v", i, rep)
		}
	}
	if rule := m.store.ruleByID("r1"); len(rule.Slots[0].Entries) != 1 || rule.Slots[0].Entries[0].Layout != "OLD" {
		t.Fatalf("no entry may be created for the current layout out of nothing: %+v", rule.Slots[0].Entries)
	}

	moved := testRect(1000, 100, 1800, 700)
	win.snap.Rect = moved
	scanSample(t, m)
	if rep := scanSample(t, m); len(rep.Recorded) != 1 {
		t.Fatalf("a real move is recorded: %+v", rep)
	}
	rule := m.store.ruleByID("r1")
	if len(rule.Slots[0].Entries) != 2 || rule.Slots[0].Entries[0].Layout != "L" || rule.Slots[0].Entries[0].Placement.Rect != moved {
		t.Errorf("it is recorded under the current layout: %+v", rule.Slots[0].Entries)
	}
}

func TestSampleTakesAWindowTheRestoreGaveUpOnAsItIs(t *testing.T) {
	src := newFakeSource()
	win := src.add(1, notepadWindow(snapAt(500, 400, 900, 700)))
	win.resists = true
	m, clock := newRestoreTestManager(t, src, slotAtRect(t, "L", snapAt(0, 0, 400, 300)))
	claimForRestore(t, m, 1, 0)
	*clock = clock.Add(restoreDetectDelay)
	mustRestoreDue(t, m)
	*clock = clock.Add(restoreVerifyDelay)
	mustRestoreDue(t, m)
	*clock = clock.Add(restoreVerifyDelay)
	mustRestoreDue(t, m)
	if m.claims[1].restore != nil {
		t.Fatal("setup: the restore must have given up")
	}

	for i := 0; i < 3; i++ {
		if rep := scanSample(t, m); len(rep.Recorded) != 0 {
			t.Fatalf("scan %d: where a window that can't be moved sits is not a placement of the user's: %+v", i, rep)
		}
	}
	if p, _ := storedPlacement(t, m, 0, "L"); p.Rect != testRect(0, 0, 400, 300) {
		t.Fatalf("the remembered place must be untouched: %+v", p)
	}
	moved := testRect(600, 500, 1000, 800)
	win.snap.Rect = moved
	scanSample(t, m)
	if rep := scanSample(t, m); len(rep.Recorded) != 1 {
		t.Fatalf("a later real move is recorded: %+v", rep)
	}
	if p, _ := storedPlacement(t, m, 0, "L"); p.Rect != moved {
		t.Errorf("stored: %+v", p)
	}
}

func TestSampleDoesNotRecordWhatAMonitorChangeDid(t *testing.T) {
	src := newFakeSource()
	win := src.add(1, notepadWindow(snapAt(0, 0, 400, 300)))
	m, clock := newRestoreTestManager(t, src, slotAtRect(t, "L", snapAt(0, 0, 400, 300)))
	claimForRestore(t, m, 1, 0)
	settleRestore(t, m, clock)

	src.layoutKey = "L2"
	win.snap.Rect = testRect(50, 50, 450, 350) // shoved by the system
	for i := 0; i < 3; i++ {
		if rep := scanSample(t, m); len(rep.Recorded) != 0 {
			t.Fatalf("scan %d: %+v", i, rep)
		}
	}
	if m.claims[1].sample.layout != "L2" {
		t.Errorf("the baseline must now belong to the new layout: %q", m.claims[1].sample.layout)
	}
	if rule := m.store.ruleByID("r1"); len(rule.Slots[0].Entries) != 1 {
		t.Errorf("nothing may be remembered under the new layout: %+v", rule.Slots[0].Entries)
	}
}

func TestSampleLeavesFullscreenWindowsAlone(t *testing.T) {
	src := newFakeSource()
	win := src.add(1, notepadWindow(snapAt(0, 0, 400, 300)))
	m, clock := newRestoreTestManager(t, src, slotAtRect(t, "L", snapAt(0, 0, 400, 300)))
	claimForRestore(t, m, 1, 0)
	settleRestore(t, m, clock)

	win.snap = windowSnapshot{State: windowStateNormal, Rect: testRect(0, 0, 1920, 1080), Fullscreen: true}
	for i := 0; i < 3; i++ {
		if rep := scanSample(t, m); len(rep.Recorded) != 0 {
			t.Fatalf("scan %d: %+v", i, rep)
		}
	}
	if m.claims[1].sample.seeded {
		t.Error("a fullscreen window has no baseline")
	}
}

func TestSampleTriggersMerge(t *testing.T) {
	src := newFakeSource()
	src.add(1, notepadWindow(snapAt(0, 0, 400, 300)))
	m, clock := newRestoreTestManager(t, src, slotAtRect(t, "L", snapAt(0, 0, 400, 300)))
	claimForRestore(t, m, 1, 0)
	cl := m.claims[1]

	if m.noteGestureEnded(99, false) {
		t.Error("an unclaimed window has nothing to sample")
	}
	if !m.noteGestureEnded(1, true) || !cl.sample.resync {
		t.Fatalf("a claimed window's gesture end asks for a resync: %+v", cl.sample)
	}
	want := clock.Add(sampleGestureEndDelay)
	if tr := cl.sample.trigger; !tr.pending || tr.stable || !tr.due.Equal(want) {
		t.Fatalf("a cancelled gesture's trigger: %+v", tr)
	}
	m.noteMoveSizeEnded(1)
	if tr := cl.sample.trigger; !tr.due.Equal(want) || tr.stable {
		t.Errorf("merging keeps the later due time and the weaker claim: %+v", tr)
	}

	m.ready = false
	if m.noteGestureEnded(1, false) {
		t.Error("a manager that isn't ready ignores gesture ends")
	}
}

func TestSampleDueRefusesReentry(t *testing.T) {
	m, _ := newRestoreTestManager(t, newFakeSource(), slotAtRect(t, "L", snapAt(0, 0, 400, 300)))
	m.scanning = true
	if _, err := m.sampleDue(); !errors.Is(err, errScanReentered) {
		t.Errorf("re-entry: %v", err)
	}
}

func TestWin32WindowSourceInMoveSizeLoop(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	hwnd := createTestWindow(t, "winbollocks sample test", 10, 20, 300, 200)
	defer func() {
		if res := wincoe.DestroyWindow(hwnd); res.Failed() {
			t.Errorf("DestroyWindow: %v", res.Err)
		}
	}()

	var src win32WindowSource
	if in, err := src.inMoveSizeLoop(hwnd); err != nil || in {
		t.Errorf("a window nobody is dragging: in=%v err=%v", in, err)
	}
	if _, err := src.inMoveSizeLoop(0); !errors.Is(err, errWindowThreadUnreadable) {
		t.Errorf("HWND 0: %v", err)
	}
}