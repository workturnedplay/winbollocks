//go:build windows && amd64

package main

import (
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestRematchedWindowIsRestoredOnlyIfAsked(t *testing.T) {
	for _, restoreRematched := range []bool{true, false} {
		src := newFakeSource()
		win := src.add(1, notepadWindow(snapAt(500, 400, 900, 700)))
		m, clock := newRestoreTestManager(t, src, slotRow(t, 1)...)
		m.restoreRematched = new(atomic.Bool)
		m.restoreRematched.Store(restoreRematched)

		mustPass(t, m.scan)
		if m.claims[1] == nil || m.claims[1].restore == nil {
			t.Fatalf("restoreRematched=%v: a first claim is always restored: %+v", restoreRematched, m.claims[1])
		}
		settleRestore(t, m, clock)
		win.snap.Rect = testRect(500, 400, 550, 450) // the user moved it away

		win.class = "Other" // it stops matching its rule...
		mustPass(t, m.scan)
		if len(m.claims) != 0 {
			t.Fatalf("restoreRematched=%v: it must have been released: %+v", restoreRematched, m.claims)
		}
		win.class = "Notepad" // ...and matches again
		mustPass(t, m.scan)
		cl := m.claims[1]
		if cl == nil {
			t.Fatalf("restoreRematched=%v: it must be claimed again", restoreRematched)
		}
		if got := cl.restore != nil; got != restoreRematched {
			t.Errorf("restoreRematched=%v: restore pending = %v", restoreRematched, got)
		}
		if _, still := m.released[1]; still {
			t.Errorf("restoreRematched=%v: the mark must be consumed by the claim", restoreRematched)
		}
	}
}

func TestReusedHandleIsNotARematch(t *testing.T) {
	src := newFakeSource()
	win := src.add(1, notepadWindow(snapAt(500, 400, 900, 700)))
	win.pid = 7
	m, _ := newRestoreTestManager(t, src, slotRow(t, 1)...)
	m.restoreRematched = new(atomic.Bool) // off

	mustPass(t, m.scan)
	win.class = "Other"
	mustPass(t, m.scan)
	if len(m.claims) != 0 {
		t.Fatalf("it must have been released: %+v", m.claims)
	}
	win.pid, win.class = 99, "Notepad" // the handle now names a window of another process
	mustPass(t, m.scan)
	if cl := m.claims[1]; cl == nil || cl.restore == nil {
		t.Errorf("a window of another process is a new window and is restored: %+v", m.claims[1])
	}
}

func TestReleasedMarksArePrunedAndBounded(t *testing.T) {
	src := newFakeSource()
	win := src.add(1, notepadWindow(snapAt(0, 0, 50, 50)))
	m, _ := newRestoreTestManager(t, src, slotRow(t, 1)...)

	m.markReleased(1, 5)
	win.dead = true
	m.pruneReleasedMarks()
	if len(m.released) != 0 {
		t.Errorf("the mark of a dead window must go: %+v", m.released)
	}
	for h := windows.Handle(1); h <= maxReleasedMarks+10; h++ {
		m.markReleased(h, 1)
	}
	if len(m.released) != maxReleasedMarks {
		t.Errorf("marks must be capped: %d", len(m.released))
	}
	m.markReleased(1, 2) // an already known handle can still be updated at the cap
	if m.released[1] != 2 {
		t.Errorf("update at the cap: %d", m.released[1])
	}
	if !m.takeRematchMark(1, 2) || m.takeRematchMark(1, 2) {
		t.Error("a mark is taken exactly once, and only by the same pid")
	}
}

func TestRememberMovesOffRecordsNothingAfterTheRegistration(t *testing.T) {
	src := newFakeSource()
	win := src.add(1, notepadWindow(snapAt(0, 0, 400, 300)))
	m, clock := newRestoreTestManager(t, src, slotAtRect(t, "L", snapAt(0, 0, 400, 300)))
	m.rememberMoves = new(atomic.Bool)
	claimForRestore(t, m, 1, 0)
	settleRestore(t, m, clock)

	win.snap.Rect = testRect(100, 50, 500, 350)
	m.noteMoveSizeEnded(1)
	for i := 0; i < 3; i++ {
		if rep := scanSample(t, m); rep.Sampled != 0 || len(rep.Recorded) != 0 || rep.Reapplied != 0 {
			t.Fatalf("scan %d: with remembering moves off nothing is sampled: %+v", i, rep)
		}
	}
	if rep := mustSampleDue(t, m); len(rep.Recorded) != 0 || m.hasPendingSampleTriggers() {
		t.Fatalf("the trigger must be consumed without recording: %+v", rep)
	}
	if p, exact := storedPlacement(t, m, 0, "L"); !exact || p.Rect != testRect(0, 0, 400, 300) {
		t.Fatalf("the registered placement must stay: %+v", p)
	}

	// Turned on again: the window is taken as it is now, the difference isn't recorded.
	m.rememberMoves.Store(true)
	if rep := scanSample(t, m); len(rep.Recorded) != 0 {
		t.Fatalf("the first sample after turning it on only seeds: %+v", rep)
	}
	moved := testRect(300, 200, 700, 500)
	win.snap.Rect = moved
	scanSample(t, m)
	if rep := scanSample(t, m); len(rep.Recorded) != 1 || rep.Recorded[0].Placement.Rect != moved {
		t.Fatalf("a later move is recorded again: %+v", rep)
	}
}

func TestStartupAssignmentRestoresOnlyIfAsked(t *testing.T) {
	for _, restoreAtStartup := range []bool{false, true} {
		src := newFakeSource()
		win := src.add(1, notepadWindow(snapAt(500, 400, 900, 700)))
		m, clock := newRestoreTestManager(t, src, slotAtRect(t, "L", snapAt(0, 0, 400, 300)))
		m.restoreAtStartup = new(atomic.Bool)
		m.restoreAtStartup.Store(restoreAtStartup)

		rep, err := m.assignOpenWindows()
		mustSucceed(t, err)
		if len(rep.Claimed) != 1 {
			t.Fatalf("restoreAtStartup=%v: the window must be claimed either way: %+v", restoreAtStartup, rep)
		}
		if got := m.hasPendingRestores(); got != restoreAtStartup {
			t.Errorf("restoreAtStartup=%v: pending restores = %v", restoreAtStartup, got)
		}
		*clock = clock.Add(restoreDetectDelay)
		mustRestoreDue(t, m)
		if atPlace := win.snap.Rect == testRect(0, 0, 400, 300); atPlace != restoreAtStartup {
			t.Errorf("restoreAtStartup=%v: window at its remembered place = %v", restoreAtStartup, atPlace)
		}
		if !restoreAtStartup {
			for i := 0; i < 3; i++ {
				if srep := scanSample(t, m); len(srep.Recorded) != 0 {
					t.Fatalf("scan %d: where a window was left isn't a placement of the user's: %+v", i, srep)
				}
			}
			if p, _ := storedPlacement(t, m, 0, "L"); p.Rect != testRect(0, 0, 400, 300) {
				t.Errorf("the remembered place must be untouched: %+v", p)
			}
		}
	}
}

func TestLayoutSettleWithRememberMovesOffOnlyRestoresAfterAChangedLayout(t *testing.T) {
	m, src, _, clock := newLayoutTestManager(t)
	m.rememberMoves = new(atomic.Bool)
	mustPass(t, m.scan) // seeds the layout watch

	m.noteLayoutTrigger("test")
	*clock = clock.Add(layoutQuietPeriod + time.Millisecond)
	if rep := mustPass(t, m.scan); !rep.Layout.Settled || rep.Layout.Previous != "L" || rep.Layout.Layout != "L" {
		t.Fatalf("setup: %+v", rep.Layout)
	}
	if m.claims[1].restore != nil {
		t.Fatal("the same layout again: a window the user moved must not be put back")
	}

	src.layoutKey = "L2"
	mustPass(t, m.scan) // the watch notices the change
	*clock = clock.Add(layoutQuietPeriod + time.Millisecond)
	if rep := mustPass(t, m.scan); !rep.Layout.Settled || rep.Layout.Layout != "L2" {
		t.Fatalf("setup: %+v", rep.Layout)
	}
	if m.claims[1].restore == nil {
		t.Error("a really different layout puts the windows back in line even then")
	}
}
