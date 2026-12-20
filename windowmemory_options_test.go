//go:build windows && amd64

package main

import (
	"sync/atomic"
	"testing"
	"time"
)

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