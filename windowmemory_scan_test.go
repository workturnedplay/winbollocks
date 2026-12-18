//go:build windows && amd64

package main

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// wrapFake wraps a non-nil error of the fake source.
func wrapFake(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("fake source: %w", err)
}

func (f *fakeSource) processID(h windows.Handle) (uint32, error) {
	w, err := f.get(h)
	if err != nil {
		return 0, wrapFake(err)
	}
	return w.pid, wrapFake(w.pidErr)
}

func (f *fakeSource) root(h windows.Handle) (windows.Handle, error) {
	w, err := f.get(h)
	if err != nil {
		return 0, wrapFake(err)
	}
	if w.rootHwnd != 0 {
		return w.rootHwnd, nil
	}
	return h, nil
}

func (f *fakeSource) isVisible(h windows.Handle) bool { return !f.hidden[h] && f.isAlive(h) }

// slotRow builds n slots side by side.
func slotRow(t *testing.T, n int) []windowSlot {
	t.Helper()
	out := make([]windowSlot, n)
	for i := range out {
		out[i] = slotAtRect(t, "L", snapAt(int32(i*100), 0, int32(i*100+50), 50))
	}
	return out
}

func newScanTestManager(t *testing.T, rules string, slots int, src windowSource) *windowMemoryManager {
	t.Helper()
	return newTestManager(t, rules, map[string][]windowSlot{"r1": slotRow(t, slots)}, src)
}

func mustPass(t *testing.T, pass func() (scanReport, error)) scanReport {
	t.Helper()
	rep, err := pass()
	mustSucceed(t, err)
	return rep
}

func TestScanClaimsWindowsAsTheyAppear(t *testing.T) {
	src := newFakeSource()
	m := newScanTestManager(t, testNotepadRules, 2, src)
	if rep := mustPass(t, m.scan); len(rep.Claimed) != 0 {
		t.Fatalf("nothing is open: %+v", rep)
	}
	src.add(1, notepadWindow(snapAt(0, 0, 50, 50)))
	if rep := mustPass(t, m.scan); len(rep.Claimed) != 1 || len(rep.Problems) != 0 {
		t.Fatalf("a new window must be claimed: %+v", rep)
	}
	if rep := mustPass(t, m.scan); len(rep.Claimed) != 0 || rep.Released != 0 {
		t.Errorf("a steady state changes nothing: %+v", rep)
	}
}

func TestScanReleasesStaleClaims(t *testing.T) {
	const rules = "[rule r1]\nexe = notepad.exe\nclass = Notepad\ntitle = * - Notepad\n"
	tests := []struct {
		name      string
		change    func(w *fakeWindow)
		reclaimed bool
	}{
		{"title", func(w *fakeWindow) { w.title = "something else" }, false},
		{"class", func(w *fakeWindow) { w.class = "Other" }, false},
		{"reused handle", func(w *fakeWindow) { w.pid = 99 }, true}, // the new window matches too
		{"gone", func(w *fakeWindow) { w.dead = true }, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src := newFakeSource()
			win := notepadWindow(snapAt(0, 0, 50, 50))
			win.pid = 7
			w := src.add(1, win)
			m := newScanTestManager(t, rules, 1, src)
			mustPass(t, m.scan)
			if len(m.claims) != 1 {
				t.Fatalf("setup: %+v", m.claims)
			}
			tt.change(w)
			rep := mustPass(t, m.scan)
			if rep.Released != 1 || (len(rep.Claimed) == 1) != tt.reclaimed || (len(m.claims) == 1) != tt.reclaimed {
				t.Errorf("report %+v, claims %+v", rep, m.claims)
			}
		})
	}
}

func TestScanKeepsUnreadableClaimAndReportsOnce(t *testing.T) {
	src := newFakeSource()
	w := src.add(1, notepadWindow(snapAt(0, 0, 50, 50)))
	m := newScanTestManager(t, testNotepadRules, 1, src)
	mustPass(t, m.scan)

	w.titleErr = errWindowTitleUnreadable
	rep := mustPass(t, m.scan)
	if len(m.claims) != 1 || len(rep.Problems) != 1 || !errors.Is(rep.Problems[0], errWindowTitleUnreadable) {
		t.Fatalf("first failure: %+v claims %+v", rep, m.claims)
	}
	if rep = mustPass(t, m.scan); len(rep.Problems) != 0 {
		t.Errorf("the same failure must not be reported again: %v", rep.Problems)
	}
	w.titleErr = nil
	mustPass(t, m.scan)
	w.titleErr = errWindowTitleUnreadable
	if rep = mustPass(t, m.scan); len(rep.Problems) != 1 {
		t.Errorf("after it cleared, a new failure is news: %v", rep.Problems)
	}
}

func TestScanStopsAtItsBudgetAndResumes(t *testing.T) {
	src := newFakeSource()
	for h := windows.Handle(1); h <= 5; h++ {
		src.add(h, notepadWindow(snapAt(0, 0, 50, 50)))
	}
	m := newScanTestManager(t, testNotepadRules, 5, src)
	clock := time.Unix(1_000_000, 0)
	m.now = func() time.Time {
		clock = clock.Add(windowScanBudget * 3 / 5)
		return clock
	}
	if rep := mustPass(t, m.scan); !rep.Truncated || len(rep.Claimed) != 2 {
		t.Fatalf("first scan: %+v", rep)
	}
	mustPass(t, m.scan)
	mustPass(t, m.scan)
	if len(m.claims) != 5 {
		t.Errorf("later scans must reach the rest: %d claims", len(m.claims))
	}
}

func TestScanHintedClaimsShownWindows(t *testing.T) {
	src := newFakeSource()
	src.add(1, notepadWindow(snapAt(0, 0, 50, 50)))
	src.add(2, fakeWindow{class: "Edit", rootHwnd: 1})
	src.add(3, notepadWindow(snapAt(100, 0, 150, 50)))
	src.hidden[3] = true
	m := newScanTestManager(t, testNotepadRules, 2, src)

	if m.addWindowHint(0) {
		t.Error("HWND 0 is no hint")
	}
	if !m.addWindowHint(2) || !m.addWindowHint(3) {
		t.Fatal("hints must be accepted")
	}
	rep := mustPass(t, m.scanHinted)
	if len(rep.Claimed) != 1 || rep.Claimed[0].Hwnd != 1 || len(m.hints) != 0 {
		t.Errorf("only the visible top-level window of a hint is claimed: %+v", rep)
	}
	for h := windows.Handle(1); h <= maxWindowHints+10; h++ {
		m.addWindowHint(h)
	}
	if len(m.hints) != maxWindowHints {
		t.Errorf("hints must be capped: %d", len(m.hints))
	}
}

func TestScanNoticesAFirstRuleAddedByHand(t *testing.T) {
	files := newTestMemoryFiles(t)
	m := newManagerOnFiles(t, files, newFakeSource())
	mustSucceed(t, m.start())
	mustWriteFile(t, files.rulesPath, []byte(testNotepadRules))
	mustPass(t, m.scan)
	if s := m.status(); s.Rules != 1 {
		t.Errorf("status: %+v", s)
	}
}

func TestScanRefusals(t *testing.T) {
	m := newScanTestManager(t, testNotepadRules, 1, newFakeSource())
	m.scanning = true
	if _, err := m.scan(); !errors.Is(err, errScanReentered) {
		t.Errorf("re-entry: %v", err)
	}
	if _, err := m.scanHinted(); !errors.Is(err, errScanReentered) {
		t.Errorf("re-entry of the hint pass: %v", err)
	}
	notReady := newManagerOnFiles(t, newTestMemoryFiles(t), newFakeSource())
	if _, err := notReady.scan(); !errors.Is(err, errManagerNotReady) {
		t.Errorf("not ready: %v", err)
	}
}
