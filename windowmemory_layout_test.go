//go:build windows && amd64

package main

import (
	"errors"
	"testing"
	"time"

	"github.com/workturnedplay/wincoe"
)

// newLayoutTestManager is a manager with one claimed window that already sits where its slot remembers it, and whose
// restore is over, so the sampler has a baseline.
func newLayoutTestManager(t *testing.T) (*windowMemoryManager, *fakeSource, *fakeWindow, *time.Time) {
	t.Helper()
	src := newFakeSource()
	win := src.add(1, notepadWindow(snapAt(0, 0, 400, 300)))
	m, clock := newRestoreTestManager(t, src, slotAtRect(t, "L", snapAt(0, 0, 400, 300)))
	claimForRestore(t, m, 1, 0)
	settleRestore(t, m, clock)
	return m, src, win, clock
}

func TestLayoutTriggerStartsAQuietPeriodThatSlides(t *testing.T) {
	m, _, _, clock := newLayoutTestManager(t)
	if m.inLayoutQuiet() || m.layoutResettle {
		t.Fatal("there is no quiet period before a trigger")
	}
	m.noteLayoutTrigger("test")
	if !m.inLayoutQuiet() || !m.layoutResettle {
		t.Fatal("a trigger starts a quiet period")
	}
	*clock = clock.Add(layoutQuietPeriod - time.Millisecond)
	if !m.inLayoutQuiet() {
		t.Fatal("still quiet just before it ends")
	}
	m.noteLayoutTrigger("again") // slides
	*clock = clock.Add(layoutQuietPeriod - time.Millisecond)
	if !m.inLayoutQuiet() {
		t.Fatal("a second trigger slides the end")
	}
	*clock = clock.Add(2 * time.Millisecond)
	if m.inLayoutQuiet() {
		t.Fatal("over after the slid period")
	}
	if !m.layoutResettle {
		t.Fatal("the change is still to be settled")
	}

	m.ready = false
	m.layoutResettle = false
	m.noteLayoutTrigger("ignored")
	if m.layoutResettle {
		t.Error("a manager that isn't ready ignores triggers")
	}
}

func TestLayoutChangeQuietPeriodThenResettle(t *testing.T) {
	m, src, win, clock := newLayoutTestManager(t)

	// The monitors change, and the system shoves the window.
	src.layoutKey = "L2"
	win.snap.Rect = testRect(50, 50, 450, 350)
	m.noteLayoutTrigger("test")

	for i := 0; i < 2; i++ {
		rep := mustPass(t, m.scan)
		if rep.Sample.Sampled != 0 || len(rep.Sample.Recorded) != 0 || rep.Layout.Settled {
			t.Fatalf("scan %d: nothing is sampled during the quiet period: %+v", i, rep)
		}
		*clock = clock.Add(100 * time.Millisecond)
	}

	m.claims[1].restore = m.newPendingRestore()
	*clock = clock.Add(restoreDetectDelay)
	if rep := mustRestoreDue(t, m); len(rep.Written) != 0 || len(src.writes) != 0 {
		t.Fatalf("nothing is restored during the quiet period: %+v writes %+v", rep, src.writes)
	}

	*clock = clock.Add(layoutQuietPeriod)
	rep := mustPass(t, m.scan)
	if !rep.Layout.Settled || rep.Layout.Layout != "L2" || rep.Layout.Resettled != 1 || m.layoutResettle {
		t.Fatalf("the layout must settle and resettle the claim: %+v", rep.Layout)
	}

	*clock = clock.Add(restoreDetectDelay)
	if rep := mustRestoreDue(t, m); len(rep.Written) != 1 || win.snap.Rect != testRect(0, 0, 400, 300) {
		t.Fatalf("the window must be put back at its remembered place: %+v rect %+v", rep, win.snap.Rect)
	}
	*clock = clock.Add(restoreVerifyDelay)
	mustRestoreDue(t, m)
	cl := m.claims[1]
	if cl.restore != nil || cl.sample.layout != "L2" || cl.sample.baseline.Rect != testRect(0, 0, 400, 300) {
		t.Errorf("the sampler's baseline must belong to the new layout: %+v restore %+v", cl.sample, cl.restore)
	}
	if rule := m.store.ruleByID("r1"); len(rule.Slots[0].Entries) != 1 {
		t.Errorf("nothing may be remembered under the new layout out of nothing: %+v", rule.Slots[0].Entries)
	}
}

func TestLayoutWatchNoticesAKeyChangeByItself(t *testing.T) {
	m, src, _, clock := newLayoutTestManager(t)
	mustPass(t, m.scan)
	mustPass(t, m.scan)
	if m.watchedLayout != "L" || m.layoutResettle {
		t.Fatalf("an unchanged key never triggers: watched %q resettle %v", m.watchedLayout, m.layoutResettle)
	}

	src.layoutKey = "L2"
	mustPass(t, m.scan)
	if !m.layoutResettle || !m.inLayoutQuiet() || m.watchedLayout != "L2" {
		t.Fatalf("a changed key must start the quiet period: resettle %v quiet %v watched %q", m.layoutResettle, m.inLayoutQuiet(), m.watchedLayout)
	}
	mustPass(t, m.scan)
	if until := m.layoutQuietUntil; !m.inLayoutQuiet() || until.IsZero() {
		t.Fatal("still quiet")
	}

	*clock = clock.Add(layoutQuietPeriod)
	rep := mustPass(t, m.scan)
	if !rep.Layout.Settled || rep.Layout.Previous != "L" || rep.Layout.Layout != "L2" {
		t.Fatalf("settle: %+v", rep.Layout)
	}
	mustPass(t, m.scan)
	if m.layoutResettle {
		t.Error("the same key again must not trigger again")
	}
}

func TestLayoutWatchIgnoresAManagerWithoutClaims(t *testing.T) {
	src := newFakeSource()
	m, _ := newRestoreTestManager(t, src, slotAtRect(t, "L", snapAt(0, 0, 400, 300)))
	mustPass(t, m.scan)
	if m.watchedLayout != "" {
		t.Errorf("nothing is claimed, nothing is watched: %q", m.watchedLayout)
	}
	src.layoutKey = "L2"
	mustPass(t, m.scan)
	if m.layoutResettle {
		t.Error("a change while nothing is claimed has nothing to put back")
	}
}

func TestLayoutUnreadableRetriesThenGivesUp(t *testing.T) {
	m, src, _, clock := newLayoutTestManager(t)
	mustPass(t, m.scan) // seeds the watch

	src.layoutErr = errNoMonitors
	rep := mustPass(t, m.scan)
	if !m.layoutResettle || !m.inLayoutQuiet() || len(rep.Layout.Problems) != 1 || !errors.Is(rep.Layout.Problems[0], errNoMonitors) {
		t.Fatalf("an unreadable layout is a trigger and a problem: resettle %v %+v", m.layoutResettle, rep.Layout)
	}
	for attempt := 1; attempt <= maxLayoutSettleFailures; attempt++ {
		*clock = clock.Add(layoutQuietPeriod)
		rep = mustPass(t, m.scan)
		if attempt < maxLayoutSettleFailures {
			if !rep.Layout.Retrying || rep.Layout.GaveUp || !m.layoutResettle {
				t.Fatalf("attempt %d must retry: %+v", attempt, rep.Layout)
			}
		} else if !rep.Layout.GaveUp || m.layoutResettle || m.watchedLayout != "" {
			t.Fatalf("attempt %d must give up and forget what it watched: %+v watched %q", attempt, rep.Layout, m.watchedLayout)
		}
	}

	src.layoutErr = nil
	mustPass(t, m.scan)
	if m.layoutResettle || m.watchedLayout != "L" {
		t.Errorf("once readable again the watch only seeds: resettle %v watched %q", m.layoutResettle, m.watchedLayout)
	}
}

func TestSampleDueWaitsOutTheQuietPeriod(t *testing.T) {
	m, _, win, clock := newLayoutTestManager(t)
	moved := testRect(100, 50, 500, 350)
	win.snap.Rect = moved
	m.noteMoveSizeEnded(1)
	m.noteLayoutTrigger("test")
	if rep := mustSampleDue(t, m); rep.Sampled != 0 || len(rep.Recorded) != 0 || !m.hasPendingSampleTriggers() {
		t.Fatalf("nothing is sampled during the quiet period, the trigger waits: %+v", rep)
	}
	*clock = clock.Add(layoutQuietPeriod)
	if rep := mustSampleDue(t, m); len(rep.Recorded) != 1 || rep.Recorded[0].Placement.Rect != moved {
		t.Errorf("after it the trigger is served: %+v", rep)
	}
}

func TestHintedScanWaitsOutTheQuietPeriod(t *testing.T) {
	src := newFakeSource()
	src.add(1, notepadWindow(snapAt(0, 0, 50, 50)))
	m := newScanTestManager(t, testNotepadRules, 1, src)
	m.noteLayoutTrigger("test")
	if !m.addWindowHint(1) {
		t.Fatal("the hint must be accepted")
	}
	rep, err := m.scanHinted()
	mustSucceed(t, err)
	if len(rep.Claimed) != 0 || len(m.hints) != 0 || len(m.claims) != 0 {
		t.Errorf("nothing is claimed during the quiet period, the periodic scan takes over later: %+v hints %d", rep, len(m.hints))
	}
}

func TestDurationToTimerMs(t *testing.T) {
	tests := []struct {
		in   time.Duration
		want uint32
	}{
		{-time.Second, windowLayoutMinTickMs},
		{0, windowLayoutMinTickMs},
		{10 * time.Millisecond, windowLayoutMinTickMs},
		{700 * time.Millisecond, 700},
		{time.Hour, windowLayoutMaxTickMs},
	}
	for _, tt := range tests {
		if got := durationToTimerMs(tt.in); got != tt.want {
			t.Errorf("durationToTimerMs(%v) = %d, want %d", tt.in, got, tt.want)
		}
	}
}

func TestLayoutEventClassifiers(t *testing.T) {
	for _, wp := range []uintptr{wincoe.PBT_APMRESUMEAUTOMATIC, wincoe.PBT_APMRESUMESUSPEND, wincoe.PBT_APMRESUMECRITICAL} {
		if name, ok := powerResumeEventName(wp); !ok || name == "" {
			t.Errorf("0x%X must be a resume event", wp)
		}
	}
	for _, wp := range []uintptr{0, 0x4 /*PBT_APMSUSPEND*/, 0x18 /*PBT_POWERSETTINGCHANGE*/} {
		if _, ok := powerResumeEventName(wp); ok {
			t.Errorf("0x%X must not be a resume event", wp)
		}
	}
	if !isWorkAreaSettingChange(wincoe.SPI_SETWORKAREA) || isWorkAreaSettingChange(0) {
		t.Error("only SPI_SETWORKAREA is the work area setting")
	}
}