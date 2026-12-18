//go:build windows && amd64

package main

import (
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"github.com/workturnedplay/wincoe"
)

/* ---------------- fake source: the write side ---------------- */

// fakeWrite is one write the restore made: a setRect (cmd 0) or a showAsync (cmd is the SW_* code).
type fakeWrite struct {
	hwnd windows.Handle
	rect wincoe.RECT
	cmd  int32
}

func (f *fakeSource) ping(h windows.Handle) error {
	w, err := f.get(h)
	if err != nil {
		return wrapFake(err)
	}
	f.pings++
	return wrapFake(w.pingErr)
}

func (f *fakeSource) setRect(h windows.Handle, r wincoe.RECT) error {
	w, err := f.get(h)
	if err != nil {
		return wrapFake(err)
	}
	if w.writeErr != nil {
		return wrapFake(w.writeErr)
	}
	f.writes = append(f.writes, fakeWrite{hwnd: h, rect: r})
	if !w.resists {
		w.snap.Rect = r
	}
	return nil
}

func (f *fakeSource) showAsync(h windows.Handle, cmd int32) error {
	w, err := f.get(h)
	if err != nil {
		return wrapFake(err)
	}
	if w.writeErr != nil {
		return wrapFake(w.writeErr)
	}
	f.writes = append(f.writes, fakeWrite{hwnd: h, cmd: cmd})
	if w.resists {
		return nil
	}
	switch cmd {
	case wincoe.SW_RESTORE:
		w.snap.State = windowStateNormal
	case wincoe.SW_MAXIMIZE:
		w.snap.State = windowStateMaximized
	case wincoe.SW_SHOWMINNOACTIVE:
		w.snap.State = windowStateMinimized
	}
	return nil
}

func (f *fakeSource) monitorRect(h windows.Handle) (wincoe.RECT, error) {
	w, err := f.get(h)
	if err != nil {
		return wincoe.RECT{}, wrapFake(err)
	}
	if w.monitor != (wincoe.RECT{}) {
		return w.monitor, nil
	}
	return testMonA.Rect, nil
}

func (f *fakeSource) hasActiveGesture(h windows.Handle) bool { return f.gestureOn == h }

func (f *fakeSource) gestureStarts() uint64 { return f.gestureCount }

// writeCmds lists what was written as showAsync codes, with 0 standing for a setRect.
func writeCmds(src *fakeSource) []int32 {
	out := make([]int32, 0, len(src.writes))
	for _, w := range src.writes {
		out = append(out, w.cmd)
	}
	return out
}

/* ---------------- helpers ---------------- */

func slotWithPlacement(t *testing.T, p windowPlacement) windowSlot {
	t.Helper()
	var s windowSlot
	mustSucceed(t, s.set("L", p))
	return s
}

// newRestoreTestManager builds a ready manager with rule r1 (notepad) and the given slots, a clock the test
// advances itself, maximized restoring on and minimized restoring off (the production defaults).
func newRestoreTestManager(t *testing.T, src *fakeSource, slots ...windowSlot) (*windowMemoryManager, *time.Time) {
	t.Helper()
	m := newTestManager(t, testNotepadRules, map[string][]windowSlot{"r1": slots}, src)
	clock := time.Unix(2_000_000, 0)
	m.now = func() time.Time { return clock }
	m.restoreMaximized, m.restoreMinimized = new(atomic.Bool), new(atomic.Bool)
	m.restoreMaximized.Store(true)
	return m, &clock
}

func claimForRestore(t *testing.T, m *windowMemoryManager, hwnd windows.Handle, slot int) {
	t.Helper()
	mustSucceed(t, m.claim(hwnd, slotRef{RuleID: "r1", Slot: slot}, claimOwner{exe: "notepad.exe"}))
}

func mustRestoreDue(t *testing.T, m *windowMemoryManager) restoreReport {
	t.Helper()
	rep, err := m.restoreDue()
	mustSucceed(t, err)
	return rep
}

/* ---------------- pure helpers ---------------- */

func TestRestoreGoalFor(t *testing.T) {
	r := testRect(0, 0, 10, 10)
	tests := []struct {
		state          windowShowState
		trackMax       bool
		trackMin       bool
		want           windowShowState
		descriptionFor string
	}{
		{windowStateNormal, true, true, windowStateNormal, "normal stays normal"},
		{windowStateMaximized, true, false, windowStateMaximized, "maximized tracked"},
		{windowStateMaximized, false, true, windowStateNormal, "maximized not tracked"},
		{windowStateMinimized, false, true, windowStateMinimized, "minimized tracked"},
		{windowStateMinimized, true, false, windowStateNormal, "minimized not tracked"},
	}
	for _, tt := range tests {
		got := restoreGoalFor(windowPlacement{Rect: r, State: tt.state}, tt.trackMax, tt.trackMin)
		if got.State != tt.want || got.Rect != r {
			t.Errorf("%s: got %+v, want state %v", tt.descriptionFor, got, tt.want)
		}
	}
}

func TestMonitorRectForRect(t *testing.T) {
	mons := []monitorGeometry{testMonA, testMonB}
	if got, ok := monitorRectForRect(testRect(-1500, 100, -700, 700), mons); !ok || got != testMonB.Rect {
		t.Errorf("a rect on the second monitor: %+v %v", got, ok)
	}
	if got, ok := monitorRectForRect(testRect(100, 100, 500, 400), mons); !ok || got != testMonA.Rect {
		t.Errorf("a rect on the first monitor: %+v %v", got, ok)
	}
	if got, ok := monitorRectForRect(testRect(5000, 100, 5400, 400), mons); !ok || got != testMonA.Rect {
		t.Errorf("a rect far to the right is nearest to the first monitor: %+v %v", got, ok)
	}
	if _, ok := monitorRectForRect(testRect(0, 0, 10, 10), nil); ok {
		t.Error("no monitors, no answer")
	}
}

func TestGoalReachedRejectsAnInvalidState(t *testing.T) {
	m, _ := newRestoreTestManager(t, newFakeSource(), slotAtRect(t, "L", snapAt(0, 0, 400, 300)))
	snap := windowSnapshot{State: windowShowState(9)}
	if _, err := m.goalReached(1, restoreGoal{State: windowShowState(9)}, snap, []monitorGeometry{testMonA}); !errors.Is(err, errInvalidState) {
		t.Errorf("got %v", err)
	}
	if _, err := m.goalReached(1, restoreGoal{State: windowStateMaximized}, windowSnapshot{State: windowStateMaximized}, nil); !errors.Is(err, errNoMonitors) {
		t.Errorf("maximized without monitors: %v", err)
	}
}

/* ---------------- the executor ---------------- */

func TestRestoreMovesAWindowAfterTheDelayAndVerifiesIt(t *testing.T) {
	src := newFakeSource()
	win := src.add(1, notepadWindow(snapAt(500, 400, 900, 700)))
	want := testRect(0, 0, 400, 300)
	m, clock := newRestoreTestManager(t, src, slotAtRect(t, "L", snapAt(0, 0, 400, 300)))
	claimForRestore(t, m, 1, 0)

	if rep := mustRestoreDue(t, m); len(rep.Written) != 0 || len(src.writes) != 0 {
		t.Fatalf("nothing is due before the detect delay: %+v", rep)
	}
	*clock = clock.Add(restoreDetectDelay)
	rep := mustRestoreDue(t, m)
	if len(rep.Written) != 1 || len(rep.Problems) != 0 || win.snap.Rect != want || src.pings != 1 {
		t.Fatalf("the window must be pinged and put at its spot: %+v rect %+v pings %d", rep, win.snap.Rect, src.pings)
	}
	if len(src.writes) != 1 || src.writes[0].rect != want || src.writes[0].cmd != 0 {
		t.Errorf("writes: %+v", src.writes)
	}
	if rep = mustRestoreDue(t, m); rep.Satisfied != 0 || !m.hasPendingRestores() {
		t.Errorf("the verification isn't due yet: %+v", rep)
	}
	*clock = clock.Add(restoreVerifyDelay)
	if rep = mustRestoreDue(t, m); rep.Satisfied != 1 || len(rep.Rewritten) != 0 || m.hasPendingRestores() {
		t.Errorf("a window that stayed put verifies and ends the restore: %+v", rep)
	}
}

func TestRestoreLeavesAWindowThatIsAlreadyThereAlone(t *testing.T) {
	src := newFakeSource()
	src.add(1, notepadWindow(snapAt(1, 1, 401, 301))) // within the tolerance
	m, clock := newRestoreTestManager(t, src, slotAtRect(t, "L", snapAt(0, 0, 400, 300)))
	claimForRestore(t, m, 1, 0)
	*clock = clock.Add(restoreDetectDelay)
	if rep := mustRestoreDue(t, m); rep.Satisfied != 1 || len(src.writes) != 0 || src.pings != 0 || m.hasPendingRestores() {
		t.Errorf("nothing to write, so no ping and no write either: %+v pings %d", rep, src.pings)
	}
}

func TestRestoreMaximizedGoalFollowsTheSubSetting(t *testing.T) {
	for _, trackMax := range []bool{true, false} {
		src := newFakeSource()
		win := src.add(1, notepadWindow(snapAt(500, 400, 900, 700)))
		m, clock := newRestoreTestManager(t, src, slotWithPlacement(t, windowPlacement{Rect: testRect(0, 0, 400, 300), State: windowStateMaximized}))
		m.restoreMaximized.Store(trackMax)
		claimForRestore(t, m, 1, 0)
		*clock = clock.Add(restoreDetectDelay)
		mustRestoreDue(t, m)

		wantCmds := []int32{0}
		wantState := windowStateNormal
		if trackMax {
			wantCmds = []int32{0, wincoe.SW_MAXIMIZE}
			wantState = windowStateMaximized
		}
		if got := writeCmds(src); !slices.Equal(got, wantCmds) || win.snap.State != wantState {
			t.Errorf("trackMaximized=%v: writes %v state %v, want %v and %v", trackMax, got, win.snap.State, wantCmds, wantState)
		}
	}
}

func TestRestoreMaximizedWindowIsCheckedAgainstItsMonitor(t *testing.T) {
	maximized := windowSnapshot{State: windowStateMaximized, Rect: testRect(0, 0, 400, 300)}
	placement := windowPlacement{Rect: testRect(0, 0, 400, 300), State: windowStateMaximized}

	src := newFakeSource()
	src.add(1, fakeWindow{class: "Notepad", exe: "notepad.exe", title: "t", snap: maximized})
	m, clock := newRestoreTestManager(t, src, slotWithPlacement(t, placement))
	claimForRestore(t, m, 1, 0)
	*clock = clock.Add(restoreDetectDelay)
	if rep := mustRestoreDue(t, m); rep.Satisfied != 1 || len(src.writes) != 0 {
		t.Errorf("maximized on the right monitor is left alone: %+v writes %+v", rep, src.writes)
	}

	src2 := newFakeSource()
	src2.add(1, fakeWindow{class: "Notepad", exe: "notepad.exe", title: "t", snap: maximized, monitor: testMonB.Rect})
	m2, clock2 := newRestoreTestManager(t, src2, slotWithPlacement(t, placement))
	claimForRestore(t, m2, 1, 0)
	*clock2 = clock2.Add(restoreDetectDelay)
	mustRestoreDue(t, m2)
	if got, want := writeCmds(src2), []int32{wincoe.SW_RESTORE, 0, wincoe.SW_MAXIMIZE}; !slices.Equal(got, want) {
		t.Errorf("maximized on the wrong monitor: restore, move, maximize; got %v", got)
	}
}

func TestRestoreMinimizedWindow(t *testing.T) {
	minimized := windowSnapshot{State: windowStateMinimized, Rect: testRect(0, 0, 400, 300)}
	placement := windowPlacement{Rect: testRect(0, 0, 400, 300), State: windowStateMinimized}

	src := newFakeSource()
	src.add(1, fakeWindow{class: "Notepad", exe: "notepad.exe", title: "t", snap: minimized})
	m, clock := newRestoreTestManager(t, src, slotWithPlacement(t, placement))
	m.restoreMinimized.Store(true)
	claimForRestore(t, m, 1, 0)
	*clock = clock.Add(restoreDetectDelay)
	if rep := mustRestoreDue(t, m); rep.Satisfied != 1 || len(src.writes) != 0 {
		t.Errorf("a minimized window whose state is remembered as minimized is left alone: %+v", rep)
	}

	src2 := newFakeSource()
	win2 := src2.add(1, fakeWindow{class: "Notepad", exe: "notepad.exe", title: "t", snap: minimized})
	m2, clock2 := newRestoreTestManager(t, src2, slotWithPlacement(t, placement)) // minimized restoring is off
	claimForRestore(t, m2, 1, 0)
	*clock2 = clock2.Add(restoreDetectDelay)
	mustRestoreDue(t, m2)
	if got, want := writeCmds(src2), []int32{wincoe.SW_RESTORE, 0}; !slices.Equal(got, want) || win2.snap.State != windowStateNormal {
		t.Errorf("with minimized restoring off the window is brought back to normal: %v", got)
	}
}

func TestRestoreWaitsOutAGesture(t *testing.T) {
	src := newFakeSource()
	src.add(1, notepadWindow(snapAt(500, 400, 900, 700)))
	m, clock := newRestoreTestManager(t, src, slotAtRect(t, "L", snapAt(0, 0, 400, 300)))
	claimForRestore(t, m, 1, 0)
	src.gestureOn = 1

	*clock = clock.Add(restoreDetectDelay)
	mustRestoreDue(t, m)
	*clock = clock.Add(restoreBusyRetryDelay)
	mustRestoreDue(t, m)
	if src.pings != 0 || len(src.writes) != 0 || !m.hasPendingRestores() {
		t.Fatalf("nothing may be written while a gesture is active on the window: pings %d writes %+v", src.pings, src.writes)
	}
	src.gestureOn = 0
	*clock = clock.Add(restoreBusyRetryDelay)
	if rep := mustRestoreDue(t, m); len(rep.Written) != 1 {
		t.Errorf("once the gesture is over it is restored: %+v", rep)
	}
}

func TestRestoreBacksOffFromAHungWindow(t *testing.T) {
	hung := errors.New("hung")
	src := newFakeSource()
	win := src.add(1, notepadWindow(snapAt(500, 400, 900, 700)))
	win.pingErr = hung
	m, clock := newRestoreTestManager(t, src, slotAtRect(t, "L", snapAt(0, 0, 400, 300)))
	claimForRestore(t, m, 1, 0)

	*clock = clock.Add(restoreDetectDelay)
	rep := mustRestoreDue(t, m)
	if len(rep.Problems) != 1 || !errors.Is(rep.Problems[0], hung) || len(src.writes) != 0 || src.pings != 1 {
		t.Fatalf("a hung window is reported and not written to: %+v", rep)
	}
	*clock = clock.Add(restoreRetryDelay)
	mustRestoreDue(t, m)
	if src.pings != 1 {
		t.Errorf("it is left alone for the backoff, but was pinged %d times", src.pings)
	}
	*clock = clock.Add(restoreHangBackoff)
	if rep = mustRestoreDue(t, m); src.pings != 2 || len(rep.Problems) != 0 {
		t.Errorf("after the backoff it is pinged again, without reporting the same failure again: pings %d %+v", src.pings, rep.Problems)
	}
	win.pingErr = nil
	*clock = clock.Add(restoreHangBackoff)
	if rep = mustRestoreDue(t, m); len(rep.Written) != 1 {
		t.Errorf("once it answers it is restored: %+v", rep)
	}
}

func TestRestoreGivesUpAfterTooManyFailures(t *testing.T) {
	hung := errors.New("hung")
	src := newFakeSource()
	win := src.add(1, notepadWindow(snapAt(500, 400, 900, 700)))
	win.pingErr = hung
	m, clock := newRestoreTestManager(t, src, slotAtRect(t, "L", snapAt(0, 0, 400, 300)))
	claimForRestore(t, m, 1, 0)
	*clock = clock.Add(restoreDetectDelay)

	var last restoreReport
	for i := 0; i < maxRestoreFailures; i++ {
		last = mustRestoreDue(t, m)
		*clock = clock.Add(restoreHangBackoff)
	}
	if last.GaveUp != 1 || m.hasPendingRestores() || len(last.Problems) != 1 || !errors.Is(last.Problems[0], hung) {
		t.Errorf("the last failure gives up and says why: %+v", last)
	}
}

func TestRestoreLeavesFullscreenWindowsAlone(t *testing.T) {
	src := newFakeSource()
	win := src.add(1, notepadWindow(snapAt(500, 400, 900, 700)))
	win.snap.Fullscreen = true
	m, clock := newRestoreTestManager(t, src, slotAtRect(t, "L", snapAt(0, 0, 400, 300)))
	claimForRestore(t, m, 1, 0)
	*clock = clock.Add(restoreDetectDelay)
	mustRestoreDue(t, m)
	if len(src.writes) != 0 || src.pings != 0 || m.hasPendingRestores() {
		t.Errorf("a fullscreen window is left alone for good: pings %d writes %+v", src.pings, src.writes)
	}
}

func TestRestoreGivesUpOnAResistingWindow(t *testing.T) {
	src := newFakeSource()
	win := src.add(1, notepadWindow(snapAt(500, 400, 900, 700)))
	win.resists = true
	m, clock := newRestoreTestManager(t, src, slotAtRect(t, "L", snapAt(0, 0, 400, 300)))
	claimForRestore(t, m, 1, 0)

	*clock = clock.Add(restoreDetectDelay)
	if rep := mustRestoreDue(t, m); len(rep.Written) != 1 {
		t.Fatalf("first write: %+v", rep)
	}
	*clock = clock.Add(restoreVerifyDelay)
	if rep := mustRestoreDue(t, m); len(rep.Rewritten) != 1 || rep.GaveUp != 0 {
		t.Fatalf("verification finds it elsewhere and writes once more: %+v", rep)
	}
	*clock = clock.Add(restoreVerifyDelay)
	rep := mustRestoreDue(t, m)
	if rep.GaveUp != 1 || len(rep.Problems) != 1 || m.hasPendingRestores() || len(src.writes) != maxRestoreWrites {
		t.Errorf("then it gives up and says so: %+v writes %d", rep, len(src.writes))
	}
}

func TestRestoreStopsWhenTheUserTakesOver(t *testing.T) {
	tests := []struct {
		name  string
		touch func(m *windowMemoryManager, src *fakeSource)
	}{
		{"move/size ended", func(m *windowMemoryManager, _ *fakeSource) { m.noteMoveSizeEnded(1) }},
		{"gesture started and ended", func(_ *windowMemoryManager, src *fakeSource) { src.gestureCount++ }},
		{"gesture active", func(_ *windowMemoryManager, src *fakeSource) { src.gestureOn = 1 }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src := newFakeSource()
			win := src.add(1, notepadWindow(snapAt(500, 400, 900, 700)))
			win.resists = true // so a re-apply would be the visible result of not standing down
			m, clock := newRestoreTestManager(t, src, slotAtRect(t, "L", snapAt(0, 0, 400, 300)))
			claimForRestore(t, m, 1, 0)
			*clock = clock.Add(restoreDetectDelay)
			mustRestoreDue(t, m)

			tt.touch(m, src)
			*clock = clock.Add(restoreVerifyDelay)
			rep := mustRestoreDue(t, m)
			if len(src.writes) != 1 || len(rep.Rewritten) != 0 || rep.GaveUp != 0 || m.hasPendingRestores() {
				t.Errorf("the user's placement must win: writes %+v %+v", src.writes, rep)
			}
		})
	}
}

func TestRestoreIsCancelledByReleasingTheClaim(t *testing.T) {
	src := newFakeSource()
	src.add(1, notepadWindow(snapAt(500, 400, 900, 700)))
	m, clock := newRestoreTestManager(t, src, slotAtRect(t, "L", snapAt(0, 0, 400, 300)))
	claimForRestore(t, m, 1, 0)
	if !m.hasPendingRestores() {
		t.Fatal("a claim schedules a restore")
	}
	m.release(1)
	if m.hasPendingRestores() {
		t.Error("releasing the claim cancels the restore")
	}
	*clock = clock.Add(restoreDetectDelay)
	mustRestoreDue(t, m)
	if len(src.writes) != 0 {
		t.Errorf("a released window must not be touched: %+v", src.writes)
	}
}

func TestRestoreDoesNotRetryAnAccessDenied(t *testing.T) {
	src := newFakeSource()
	win := src.add(1, notepadWindow(snapAt(500, 400, 900, 700)))
	win.writeErr = windows.ERROR_ACCESS_DENIED
	m, clock := newRestoreTestManager(t, src, slotAtRect(t, "L", snapAt(0, 0, 400, 300)))
	claimForRestore(t, m, 1, 0)
	*clock = clock.Add(restoreDetectDelay)
	rep := mustRestoreDue(t, m)
	if rep.GaveUp != 1 || len(rep.Problems) != 1 || !errors.Is(rep.Problems[0], windows.ERROR_ACCESS_DENIED) || m.hasPendingRestores() {
		t.Errorf("an elevated window can't be fixed by retrying: %+v", rep)
	}
}

func TestRestoreSpreadsItsPings(t *testing.T) {
	src := newFakeSource()
	for h := windows.Handle(1); h <= 4; h++ {
		left := int32(1000 + int(h)*100)
		src.add(h, notepadWindow(snapAt(left, 500, left+50, 550)))
	}
	m, clock := newRestoreTestManager(t, src, slotRow(t, 4)...)
	for h := windows.Handle(1); h <= 4; h++ {
		claimForRestore(t, m, h, int(h)-1)
	}
	*clock = clock.Add(restoreDetectDelay)

	rep := mustRestoreDue(t, m)
	if len(rep.Written) != maxRestorePingsPerPass || !rep.Deferred {
		t.Fatalf("one pass pings at most %d windows: %+v", maxRestorePingsPerPass, rep)
	}
	if rep = mustRestoreDue(t, m); len(rep.Written) != 1 || rep.Deferred {
		t.Errorf("the deferred one is done by the next pass: %+v", rep)
	}
}

func TestRestoreRetriesAfterAnUnreadableLayout(t *testing.T) {
	src := newFakeSource()
	src.add(1, notepadWindow(snapAt(500, 400, 900, 700)))
	src.layoutErr = errNoMonitors
	m, clock := newRestoreTestManager(t, src, slotAtRect(t, "L", snapAt(0, 0, 400, 300)))
	claimForRestore(t, m, 1, 0)
	*clock = clock.Add(restoreDetectDelay)
	rep := mustRestoreDue(t, m)
	if len(rep.Problems) != 1 || !errors.Is(rep.Problems[0], errNoMonitors) || len(src.writes) != 0 {
		t.Fatalf("an unreadable layout is reported and nothing is written: %+v", rep)
	}
	src.layoutErr = nil
	*clock = clock.Add(restoreRetryDelay)
	if rep = mustRestoreDue(t, m); len(rep.Written) != 1 {
		t.Errorf("it is retried: %+v", rep)
	}
}

func TestRestoreDropsAWindowThatStoppedMatching(t *testing.T) {
	src := newFakeSource()
	win := src.add(1, notepadWindow(snapAt(500, 400, 900, 700)))
	m, clock := newRestoreTestManager(t, src, slotAtRect(t, "L", snapAt(0, 0, 400, 300)))
	claimForRestore(t, m, 1, 0)
	win.class = "Other"
	*clock = clock.Add(restoreDetectDelay)
	mustRestoreDue(t, m)
	if len(src.writes) != 0 || m.hasPendingRestores() || len(m.claims) != 1 {
		t.Errorf("a window that no longer matches isn't touched (the scan releases its claim): writes %+v claims %d", src.writes, len(m.claims))
	}
}

func TestRestoreRefusesReentry(t *testing.T) {
	m, _ := newRestoreTestManager(t, newFakeSource(), slotAtRect(t, "L", snapAt(0, 0, 400, 300)))
	m.scanning = true
	if _, err := m.restoreDue(); !errors.Is(err, errScanReentered) {
		t.Errorf("re-entry: %v", err)
	}
}

func TestClaimsScheduleARestoreThatSurvivesRenumbering(t *testing.T) {
	src := newFakeSource()
	src.add(1, notepadWindow(snapAt(0, 0, 50, 50)))
	src.add(2, notepadWindow(snapAt(100, 0, 150, 50)))
	m := newScanTestManager(t, testNotepadRules, 2, src)
	mustPass(t, m.scan)
	for _, h := range []windows.Handle{1, 2} {
		if cl := m.claims[h]; cl == nil || cl.restore == nil || cl.restore.phase != restorePhaseApply {
			t.Fatalf("every claim schedules a restore: window %d: %+v", h, cl)
		}
	}
	if released := m.afterSlotRemoved("r1", 0); released != 1 {
		t.Fatalf("released = %d", released)
	}
	if cl := m.claims[2]; cl == nil || cl.ref.Slot != 0 || cl.restore == nil {
		t.Errorf("a renumbered claim keeps its pending restore: %+v", cl)
	}
}