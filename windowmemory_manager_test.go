//go:build windows && amd64

package main

import (
	"errors"
	"math"
	"os"
	"runtime"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"github.com/workturnedplay/wincoe"
)

/* ---------------- fake source ---------------- */

type fakeWindow struct {
	class, exe, title string
	snap              windowSnapshot
	order             uint64
	own, dead         bool
	classErr, exeErr  error
	titleErr, snapErr error
	orderErr, pidErr  error
	pid               uint32
	rootHwnd          windows.Handle // 0: the window is top-level itself

	pingErr  error          // what ping() reports for it
	writeErr error          // what setRect()/showAsync() report for it
	resists  bool           // writes succeed but change nothing, like a window that fights its placement
	monitor  wincoe.RECT    // what monitorRect() reports for it; the zero value means testMonA's
	inLoop   bool           // whether the window's thread is inside a modal move/size loop, see inMoveSizeLoop
	owner    windows.Handle // the window that owns it (0: none; a missing or dead one counts as none), see ownerOf
}

type fakeSource struct {
	wins      map[windows.Handle]*fakeWindow
	zorder    []windows.Handle // top first; includes the ones not visible
	hidden    map[windows.Handle]bool
	layoutKey layoutKey
	layoutErr error
	walkErr   error

	exeCalls int

	// What the restore executor did to the windows, see windowmemory_restore_test.go.
	pings        int
	writes       []fakeWrite
	gestureOn    windows.Handle // the window an own gesture is active on, 0: none
	gestureCount uint64         // how many gestures were ever started
}

func newFakeSource() *fakeSource {
	return &fakeSource{wins: make(map[windows.Handle]*fakeWindow), hidden: make(map[windows.Handle]bool), layoutKey: "L"}
}

func (f *fakeSource) add(h windows.Handle, w fakeWindow) *fakeWindow {
	cp := w
	f.wins[h] = &cp
	f.zorder = append(f.zorder, h)
	return &cp
}

func (f *fakeSource) topLevelWindows(limit int) ([]windows.Handle, error) {
	var out []windows.Handle
	for _, h := range f.zorder {
		if f.hidden[h] {
			continue
		}
		out = append(out, h)
		if len(out) >= limit {
			break
		}
	}
	return out, f.walkErr
}

func (f *fakeSource) get(h windows.Handle) (*fakeWindow, error) {
	w, ok := f.wins[h]
	if !ok || w.dead {
		return nil, errors.New("fake: no such window")
	}
	return w, nil
}

func (f *fakeSource) class(h windows.Handle) (string, error) {
	w, err := f.get(h)
	if err != nil {
		return "", err
	}
	return w.class, w.classErr
}

func (f *fakeSource) exeName(h windows.Handle) (string, error) {
	f.exeCalls++
	w, err := f.get(h)
	if err != nil {
		return "", err
	}
	return w.exe, w.exeErr
}

func (f *fakeSource) title(h windows.Handle) (string, error) {
	w, err := f.get(h)
	if err != nil {
		return "", err
	}
	return w.title, w.titleErr
}

func (f *fakeSource) snapshot(h windows.Handle) (windowSnapshot, error) {
	w, err := f.get(h)
	if err != nil {
		return windowSnapshot{}, err
	}
	return w.snap, w.snapErr
}

func (f *fakeSource) isAlive(h windows.Handle) bool {
	w, ok := f.wins[h]
	return ok && !w.dead
}

func (f *fakeSource) isOwn(h windows.Handle) bool {
	w, ok := f.wins[h]
	return ok && w.own
}

func (f *fakeSource) startOrder(h windows.Handle) (uint64, error) {
	w, err := f.get(h)
	if err != nil {
		return 0, err
	}
	return w.order, w.orderErr
}

func (f *fakeSource) layout() (layoutKey, []monitorGeometry, error) {
	return f.layoutKey, []monitorGeometry{testMonA}, f.layoutErr
}

/* ---------------- helpers ---------------- */

const testNotepadRules = "[rule r1]\nexe = notepad.exe\nclass = Notepad\ntitle = *\n"

func notepadWindow(rect windowSnapshot) fakeWindow {
	return fakeWindow{class: "Notepad", exe: "notepad.exe", title: "a.txt - Notepad", snap: rect}
}

func snapAt(l, tp, r, b int32) windowSnapshot {
	return windowSnapshot{State: windowStateNormal, Rect: testRect(l, tp, r, b)}
}

func slotAtRect(t *testing.T, layout layoutKey, r windowSnapshot) windowSlot {
	t.Helper()
	var s windowSlot
	if err := s.set(layout, windowPlacement{Rect: r.Rect, State: windowStateNormal}); err != nil {
		t.Fatal(err)
	}
	return s
}

func newManagerOnFiles(t *testing.T, files *windowMemoryFiles, src windowSource) *windowMemoryManager {
	t.Helper()
	w, err := newWindowStateWriter(files, time.Hour, 2*time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := w.Close(); closeErr != nil {
			t.Errorf("closing the test writer: %v", closeErr)
		}
	})
	m, err := newWindowMemoryManager(files, w, src)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// newTestManager builds a ready manager around a store made from rulesText and slots, without touching any file.
func newTestManager(t *testing.T, rulesText string, slots map[string][]windowSlot, src windowSource) *windowMemoryManager {
	t.Helper()
	m := newManagerOnFiles(t, newTestMemoryFiles(t), src)
	st, problems := newWindowMemoryStore(mustParseRules(t, rulesText), stateFileResult{Slots: slots})
	if len(problems) != 0 {
		t.Fatalf("store problems: %v", problems)
	}
	m.store, m.ready = st, true
	return m
}

func claimOf(m *windowMemoryManager, h windows.Handle) (slotRef, bool) {
	cl, ok := m.claims[h]
	if !ok {
		return slotRef{}, false
	}
	return cl.ref, true
}

/* ---------------- tests: startup assignment ---------------- */

func TestAssignOpenWindowsByProximity(t *testing.T) {
	src := newFakeSource()
	left := snapAt(0, 0, 400, 300)
	right := snapAt(1000, 0, 1400, 300)
	src.add(1, notepadWindow(snapAt(998, 0, 1400, 301))) // sits at slot 1
	src.add(2, notepadWindow(snapAt(2, 1, 401, 300)))    // sits at slot 0
	m := newTestManager(t, testNotepadRules, map[string][]windowSlot{"r1": {slotAtRect(t, "L", left), slotAtRect(t, "L", right)}}, src)

	rep, err := m.assignOpenWindows()
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Problems) != 0 || rep.Scanned != 2 || rep.Matched != 2 || len(rep.Claimed) != 2 {
		t.Fatalf("report: %+v", rep)
	}
	if r, ok := claimOf(m, 2); !ok || r != (slotRef{RuleID: "r1", Slot: 0}) {
		t.Errorf("window 2 must hold slot 0: %+v %v", r, ok)
	}
	if r, ok := claimOf(m, 1); !ok || r != (slotRef{RuleID: "r1", Slot: 1}) {
		t.Errorf("window 1 must hold slot 1: %+v %v", r, ok)
	}

	again, err := m.assignOpenWindows()
	if err != nil || len(again.Claimed) != 0 || again.Matched != 0 {
		t.Errorf("claimed windows must not be claimed again: %+v err=%v", again, err)
	}
}

func TestAssignOpenWindowsFiltering(t *testing.T) {
	src := newFakeSource()
	slot := slotAtRect(t, "L", snapAt(0, 0, 400, 300))
	src.add(10, fakeWindow{class: "Notepad", exe: "notepad.exe", title: "own", snap: snapAt(0, 0, 400, 300), own: true})
	src.add(11, fakeWindow{class: "Notepad", exe: "notepad.exe", title: "full", snap: windowSnapshot{Rect: testRect(0, 0, 1920, 1080), Fullscreen: true}})
	src.add(12, fakeWindow{class: "Other", exe: "notepad.exe", title: "wrong class", snap: snapAt(0, 0, 400, 300)})
	src.add(13, fakeWindow{class: "Notepad", exe: "other.exe", title: "wrong exe", snap: snapAt(0, 0, 400, 300)})
	src.add(14, fakeWindow{class: "Notepad", exe: "notepad.exe", title: "hidden", snap: snapAt(0, 0, 400, 300)})
	src.hidden[14] = true
	good := src.add(15, notepadWindow(snapAt(0, 0, 400, 300)))
	m := newTestManager(t, testNotepadRules, map[string][]windowSlot{"r1": {slot}}, src)

	rep, err := m.assignOpenWindows()
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Claimed) != 1 || rep.Claimed[0].Hwnd != 15 {
		t.Fatalf("only the plain matching window may be claimed: %+v", rep)
	}
	// own (10) and wrong-class (12) must be skipped before the exe is even read; 11, 13, 15 get their exe read.
	if src.exeCalls != 3 {
		t.Errorf("the class must be the pre-filter, exe was read %d times, want 3", src.exeCalls)
	}
	good.dead = true
	if n := m.pruneDeadClaims(); n != 1 || len(m.claims) != 0 {
		t.Errorf("pruneDeadClaims: %d, claims %+v", n, m.claims)
	}
}

func TestAssignOpenWindowsTitleMustMatch(t *testing.T) {
	src := newFakeSource()
	src.add(1, fakeWindow{class: "Notepad", exe: "notepad.exe", title: "something else", snap: snapAt(0, 0, 400, 300)})
	rules := "[rule r1]\nexe = notepad.exe\nclass = Notepad\ntitle = ^wanted$\n"
	m := newTestManager(t, rules, map[string][]windowSlot{"r1": {slotAtRect(t, "L", snapAt(0, 0, 400, 300))}}, src)
	rep, err := m.assignOpenWindows()
	if err != nil || len(rep.Claimed) != 0 || rep.Matched != 0 {
		t.Errorf("a window whose title doesn't match must stay unclaimed: %+v err=%v", rep, err)
	}
}

func TestAssignOpenWindowsMoreWindowsThanSlots(t *testing.T) {
	src := newFakeSource()
	for h := windows.Handle(1); h <= 3; h++ {
		src.add(h, notepadWindow(snapAt(0, 0, 400, 300)))
	}
	m := newTestManager(t, testNotepadRules, map[string][]windowSlot{"r1": {slotAtRect(t, "L", snapAt(0, 0, 400, 300)), slotAtRect(t, "L", snapAt(500, 0, 900, 300))}}, src)
	rep, err := m.assignOpenWindows()
	if err != nil || len(rep.Claimed) != 2 || rep.Matched != 3 {
		t.Errorf("2 slots, 3 windows: %+v err=%v", rep, err)
	}
}

func TestAssignOpenWindowsEqualMeritPrefersOlderProcess(t *testing.T) {
	src := newFakeSource()
	same := snapAt(0, 0, 400, 300)
	src.add(1, fakeWindow{class: "Notepad", exe: "notepad.exe", title: "t", snap: same, order: 500})
	src.add(2, fakeWindow{class: "Notepad", exe: "notepad.exe", title: "t", snap: same, order: 100})
	m := newTestManager(t, testNotepadRules, map[string][]windowSlot{"r1": {slotAtRect(t, "L", same)}}, src)
	rep, err := m.assignOpenWindows()
	if err != nil || len(rep.Claimed) != 1 || rep.Claimed[0].Hwnd != 2 {
		t.Errorf("the older process must win the only slot: %+v err=%v", rep, err)
	}
}

func TestAssignOpenWindowsProblems(t *testing.T) {
	src := newFakeSource()
	same := snapAt(0, 0, 400, 300)
	src.add(1, fakeWindow{class: "Notepad", exe: "notepad.exe", title: "t", snap: same, exeErr: errProcessNameUnreadable})
	src.add(2, fakeWindow{class: "Notepad", exe: "notepad.exe", title: "t", snap: same, snapErr: errWindowStateUnreadable})
	src.add(3, fakeWindow{class: "Notepad", exe: "notepad.exe", title: "t", snap: same, orderErr: errProcessTimesUnreadable, order: 0})
	src.add(4, fakeWindow{class: "Notepad", exe: "notepad.exe", title: "t", snap: same, classErr: errWindowClassUnreadable})
	src.add(5, fakeWindow{class: "Notepad", exe: "notepad.exe", title: "t", snap: same, titleErr: errWindowTitleUnreadable})
	src.walkErr = errZOrderWalkTooLong
	m := newTestManager(t, testNotepadRules, map[string][]windowSlot{"r1": {slotAtRect(t, "L", same)}}, src)

	rep, err := m.assignOpenWindows()
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Claimed) != 1 || rep.Claimed[0].Hwnd != 3 {
		t.Errorf("the one fully readable window must still be claimed: %+v", rep.Claimed)
	}
	want := []error{errProcessNameUnreadable, errWindowStateUnreadable, errProcessTimesUnreadable, errWindowClassUnreadable, errWindowTitleUnreadable, errZOrderWalkTooLong}
	for _, w := range want {
		found := false
		for _, p := range rep.Problems {
			found = found || errors.Is(p, w)
		}
		if !found {
			t.Errorf("a problem wrapping %v is missing: %v", w, rep.Problems)
		}
	}

	// A window that merely died between listing and reading is not a problem.
	src2 := newFakeSource()
	dead := src2.add(1, notepadWindow(same))
	dead.dead = true
	m2 := newTestManager(t, testNotepadRules, map[string][]windowSlot{"r1": {slotAtRect(t, "L", same)}}, src2)
	if rep2, err := m2.assignOpenWindows(); err != nil || len(rep2.Problems) != 0 || len(rep2.Claimed) != 0 {
		t.Errorf("a vanished window must be silent: %+v err=%v", rep2, err)
	}
}

func TestAssignOpenWindowsErrors(t *testing.T) {
	src := newFakeSource()
	src.layoutErr = errNoMonitors
	src.add(1, notepadWindow(snapAt(0, 0, 400, 300)))
	m := newTestManager(t, testNotepadRules, map[string][]windowSlot{"r1": {slotAtRect(t, "L", snapAt(0, 0, 400, 300))}}, src)
	if _, err := m.assignOpenWindows(); !errors.Is(err, errNoMonitors) {
		t.Errorf("no layout: %v", err)
	}
	if len(m.claims) != 0 {
		t.Error("nothing may be claimed without a layout")
	}

	notReady := newManagerOnFiles(t, newTestMemoryFiles(t), newFakeSource())
	if _, err := notReady.assignOpenWindows(); !errors.Is(err, errManagerNotReady) {
		t.Errorf("not ready: %v", err)
	}

	// No rule mentions any class: nothing to do, not even reading the layout.
	src3 := newFakeSource()
	src3.layoutErr = errNoMonitors
	m3 := newTestManager(t, "", nil, src3)
	if rep, err := m3.assignOpenWindows(); err != nil || rep.Scanned != 0 {
		t.Errorf("no rules: %+v err=%v", rep, err)
	}
}

/* ---------------- tests: claims ---------------- */

func TestClaimRules(t *testing.T) {
	two := []windowSlot{slotAtRect(t, "L", snapAt(0, 0, 100, 100)), slotAtRect(t, "L", snapAt(200, 0, 300, 100))}
	m := newTestManager(t, testNotepadRules, map[string][]windowSlot{"r1": two}, newFakeSource())

	claim := func(h windows.Handle, ref slotRef) error { return m.claim(h, ref, claimOwner{}) }
	if err := claim(0, slotRef{"r1", 0}); !errors.Is(err, errInvalidClaim) {
		t.Errorf("HWND 0: %v", err)
	}
	if err := claim(1, slotRef{"nope", 0}); !errors.Is(err, errUnknownRule) {
		t.Errorf("unknown rule: %v", err)
	}
	for _, bad := range []int{-1, 2} {
		if err := claim(1, slotRef{"r1", bad}); !errors.Is(err, errBadSlotIndex) {
			t.Errorf("slot %d: %v", bad, err)
		}
	}
	if err := claim(1, slotRef{"r1", 0}); err != nil {
		t.Fatal(err)
	}
	if err := claim(1, slotRef{"r1", 1}); !errors.Is(err, errWindowAlreadyClaim) {
		t.Errorf("second slot for one window: %v", err)
	}
	if err := claim(2, slotRef{"r1", 0}); !errors.Is(err, errSlotAlreadyClaimed) {
		t.Errorf("one slot for two windows: %v", err)
	}
	if got := m.claimedSlotsOf("r1"); len(got) != 1 || !got[0] {
		t.Errorf("claimedSlotsOf: %v", got)
	}
	if !m.release(1) || m.release(1) {
		t.Error("release must report whether the window held a claim")
	}
	if len(m.claimedSlotsOf("r1")) != 0 {
		t.Error("released slot must be free again")
	}
}

func TestAfterSlotRemovedRenumbersClaims(t *testing.T) {
	rules := testNotepadRules + "[rule r2]\nexe = calc.exe\nclass = C\ntitle = *\n"
	m := newTestManager(t, rules, map[string][]windowSlot{"r1": slotRow(t, 3), "r2": slotRow(t, 2)}, newFakeSource())
	for h, ref := range map[windows.Handle]slotRef{1: {"r1", 0}, 2: {"r1", 1}, 3: {"r1", 2}, 4: {"r2", 1}} {
		if err := m.claim(h, ref, claimOwner{}); err != nil {
			t.Fatal(err)
		}
	}
	if released := m.afterSlotRemoved("r1", 1); released != 2 {
		t.Errorf("released = %d, want 2", released)
	}
	want := map[windows.Handle]slotRef{1: {"r1", 0}, 3: {"r1", 1}, 4: {"r2", 1}}
	if len(m.claims) != len(want) {
		t.Fatalf("claims: %+v", m.claims)
	}
	for h, ref := range want {
		if got, ok := claimOf(m, h); !ok || got != ref {
			t.Errorf("window %d: %+v %v, want %+v", h, got, ok, ref)
		}
	}
	if released := m.afterSlotRemoved("r1", 7); released != 0 {
		t.Errorf("removing a slot nobody holds must release nobody, got %d", released)
	}
	if n := m.dropClaimsOfRule("r1"); n != 2 || len(m.claims) != 1 {
		t.Errorf("dropClaimsOfRule: %d, claims %+v", n, m.claims)
	}
}

/* ---------------- tests: files-backed lifecycle ---------------- */

func TestStartFailureKeepsManagerNotReady(t *testing.T) {
	files := newTestMemoryFiles(t)
	if err := os.Mkdir(files.rulesPath, 0o750); err != nil { // a directory where the rules file should be
		t.Fatal(err)
	}
	m := newManagerOnFiles(t, files, newFakeSource())
	if err := m.start(); !errors.Is(err, errRulesUnreadable) {
		t.Fatalf("start: %v", err)
	}
	if m.ready || m.status().Ready {
		t.Error("must not be ready")
	}
	if err := m.persistState(); !errors.Is(err, errManagerNotReady) {
		t.Errorf("persistState: %v", err)
	}
	if _, err := m.reloadRulesIfChanged(); !errors.Is(err, errManagerNotReady) {
		t.Errorf("reloadRulesIfChanged: %v", err)
	}
}

func TestStartPersistAndShutdown(t *testing.T) {
	files := newTestMemoryFiles(t)
	st, _ := registeredStore(t, files, "Untitled - Notepad")
	mustWriteState(t, files, st)

	m := newManagerOnFiles(t, files, newFakeSource())
	if err := m.start(); err != nil {
		t.Fatal(err)
	}
	if s := m.status(); !s.Ready || s.Rules != 1 || s.Slots != 1 || s.Problems != 0 {
		t.Errorf("status: %+v", s)
	}

	if err := m.store.ruleByID("r1").Slots[0].set("L", windowPlacement{Rect: testRect(300, 300, 900, 800)}); err != nil {
		t.Fatal(err)
	}
	if err := m.persistState(); err != nil {
		t.Fatal(err)
	}
	if err := m.shutdown(); err != nil {
		t.Fatal(err)
	}
	if l, ok := stateLeft(files); !ok || l != 300 {
		t.Errorf("shutdown must flush the pending snapshot: %d %v", l, ok)
	}
	if err := m.shutdown(); err != nil {
		t.Errorf("shutdown must be idempotent: %v", err)
	}
	if err := m.persistState(); !errors.Is(err, errManagerNotReady) {
		t.Errorf("persist after shutdown: %v", err)
	}
}

func TestReloadRulesIfChanged(t *testing.T) {
	files := newTestMemoryFiles(t)
	st, _ := registeredStore(t, files, "Untitled - Notepad")
	mustWriteState(t, files, st)
	m := newManagerOnFiles(t, files, newFakeSource())
	clock := time.Unix(1_000_000, 0)
	m.now = func() time.Time { return clock }
	if err := m.start(); err != nil {
		t.Fatal(err)
	}
	if err := m.claim(5, slotRef{"r1", 0}, claimOwner{}); err != nil {
		t.Fatal(err)
	}
	if reloaded, err := m.reloadRulesIfChanged(); err != nil || reloaded {
		t.Fatalf("unchanged file: %v %v", reloaded, err)
	}

	appendToTestFile(t, files.rulesPath, "# a comment from the user\n")
	if reloaded, err := m.reloadRulesIfChanged(); err != nil || !reloaded {
		t.Fatalf("edited file: %v %v", reloaded, err)
	}
	if _, ok := claimOf(m, 5); !ok {
		t.Error("an unrelated edit must keep the claims")
	}
	if s := m.status(); s.Slots != 1 {
		t.Errorf("the remembered slots must survive a reload: %+v", s)
	}

	// The file becomes unreadable: the old store stays, and retries are gated.
	if err := os.Remove(files.rulesPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(files.rulesPath, 0o750); err != nil {
		t.Fatal(err)
	}
	if reloaded, err := m.reloadRulesIfChanged(); err == nil || reloaded {
		t.Fatalf("an unreadable file must be an error: %v %v", reloaded, err)
	}
	if s := m.status(); s.Rules != 1 || len(m.claims) != 1 {
		t.Errorf("the old store must stay in use: %+v", s)
	}
	if reloaded, err := m.reloadRulesIfChanged(); err != nil || reloaded {
		t.Errorf("inside the retry interval nothing is attempted or reported: %v %v", reloaded, err)
	}
	clock = clock.Add(rulesReloadRetryInterval + time.Second)
	if _, err := m.reloadRulesIfChanged(); err == nil {
		t.Error("after the interval it is retried (and still fails)")
	}

	// Fixed: the rule is gone from the file, so its claim goes too.
	if err := os.Remove(files.rulesPath); err != nil {
		t.Fatal(err)
	}
	mustWriteFile(t, files.rulesPath, []byte(rulesFileHeader))
	clock = clock.Add(rulesReloadRetryInterval + time.Second)
	if reloaded, err := m.reloadRulesIfChanged(); err != nil || !reloaded {
		t.Fatalf("fixed file: %v %v", reloaded, err)
	}
	if s := m.status(); s.Rules != 0 || s.Claimed != 0 || m.rulesReloadFailed {
		t.Errorf("after the fix: %+v failed=%v", s, m.rulesReloadFailed)
	}
	if m.status().LastProblem == "" {
		t.Error("the dropped positions of the deleted rule must have been reported")
	}
}

func TestNewWindowMemoryManagerValidation(t *testing.T) {
	files := newTestMemoryFiles(t)
	w, err := newWindowStateWriter(files, time.Hour, 2*time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if closeErr := w.Close(); closeErr != nil {
			t.Errorf("Close: %v", closeErr)
		}
	}()
	if _, err := newWindowMemoryManager(nil, w, newFakeSource()); !errors.Is(err, errManagerSetup) {
		t.Errorf("nil files: %v", err)
	}
	if _, err := newWindowMemoryManager(files, nil, newFakeSource()); !errors.Is(err, errManagerSetup) {
		t.Errorf("nil writer: %v", err)
	}
	if _, err := newWindowMemoryManager(files, w, nil); !errors.Is(err, errManagerSetup) {
		t.Errorf("nil source: %v", err)
	}
}

/* ---------------- tests: the real source ---------------- */

func TestFiletimeToUint64(t *testing.T) {
	if got := filetimeToUint64(windows.Filetime{HighDateTime: 0x1, LowDateTime: 0x2}); got != 0x1_0000_0002 {
		t.Errorf("got 0x%X", got)
	}
	if got := filetimeToUint64(windows.Filetime{HighDateTime: math.MaxUint32, LowDateTime: math.MaxUint32}); got != math.MaxUint64 {
		t.Errorf("got 0x%X", got)
	}
}

func TestForEachTopLevelWindow(t *testing.T) {
	n := 0
	if err := forEachTopLevelWindow(func(windows.Handle) bool { n++; return false }); err != nil {
		t.Fatal(err)
	}
	if n == 0 {
		t.Fatal("a desktop always has top-level windows")
	}
	stops := 0
	if err := forEachTopLevelWindow(func(windows.Handle) bool { stops++; return true }); err != nil || stops != 1 {
		t.Errorf("returning true must stop the walk: %d visits, err=%v", stops, err)
	}
}

func TestWin32WindowSourceTopLevelWindows(t *testing.T) {
	var src win32WindowSource
	if _, err := src.topLevelWindows(0); !errors.Is(err, errBadLimit) {
		t.Errorf("limit 0: %v", err)
	}
	got, err := src.topLevelWindows(3)
	if err != nil || len(got) > 3 {
		t.Fatalf("limit 3: %d windows, err=%v", len(got), err)
	}
	for _, h := range got {
		if !wincoe.IsWindowVisible(h) {
			t.Errorf("HWND=0x%X is not visible", h)
		}
	}
}

func TestWin32WindowSourceOnOwnWindow(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	hwnd := createTestWindow(t, "winbollocks source test", 10, 20, 300, 200)
	defer func() {
		if res := wincoe.DestroyWindow(hwnd); res.Failed() {
			t.Errorf("DestroyWindow: %v", res.Err)
		}
	}()

	var src win32WindowSource
	if !src.isAlive(hwnd) || !src.isOwn(hwnd) {
		t.Error("a window of this process must be alive and own")
	}
	if order, err := src.startOrder(hwnd); err != nil || order == 0 {
		t.Errorf("startOrder: %d err=%v", order, err)
	}
	if class, err := src.class(hwnd); err != nil || class != "Static" {
		t.Errorf("class: %q err=%v", class, err)
	}
	if title, err := src.title(hwnd); err != nil || title != "winbollocks source test" {
		t.Errorf("title: %q err=%v", title, err)
	}
	if _, _, err := src.layout(); err != nil && !errors.Is(err, errNoMonitors) {
		t.Errorf("layout: %v", err)
	}
}
