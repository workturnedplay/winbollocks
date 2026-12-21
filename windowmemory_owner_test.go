//go:build windows && amd64

package main

import (
	"errors"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"golang.org/x/sys/windows"

	"github.com/workturnedplay/wincoe"
)

func (f *fakeSource) ownerOf(h windows.Handle) (ownerInfo, error) {
	w, err := f.get(h)
	if err != nil {
		return ownerInfo{}, wrapFake(err)
	}
	if w.owner == 0 {
		return ownerInfo{}, nil
	}
	if !f.isAlive(w.owner) {
		return ownerInfo{}, nil // a gone owner is no usable owner
	}
	ow := f.wins[w.owner] // present: isAlive just said so
	mon, monErr := f.monitorRect(w.owner)
	if monErr != nil {
		return ownerInfo{}, wrapFake(monErr)
	}
	return ownerInfo{Hwnd: w.owner, Rect: ow.snap.Rect, Monitor: mon}, nil
}

func dialogWindow(owner windows.Handle, rect windowSnapshot) fakeWindow {
	w := notepadWindow(rect)
	w.owner = owner
	return w
}

func TestOwnerOffsetBetweenAndValidation(t *testing.T) {
	got := ownerOffsetBetween(testRect(200, 150, 600, 400), testRect(100, 100, 900, 700), true)
	if want := (ownerOffset{Valid: true, DX: 100, DY: 50, SameMonitor: true}); got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
	if got := ownerOffsetBetween(testRect(0, 0, 10, 10), testRect(1<<25, 0, 1<<25+10, 10), false); got.Valid {
		t.Errorf("an absurd offset must not be remembered: %+v", got)
	}
	if err := validateOwnerOffset(ownerOffset{}); err != nil {
		t.Errorf("the zero value is fine: %v", err)
	}
	if err := validateOwnerOffset(ownerOffset{DX: 5}); !errors.Is(err, errInvalidOwnerOffset) {
		t.Errorf("data without Valid: %v", err)
	}
	if err := validateOwnerOffset(ownerOffset{Valid: true, DX: 1 << 30}); !errors.Is(err, errInvalidOwnerOffset) {
		t.Errorf("absurd offset: %v", err)
	}
	var s windowSlot
	if err := s.set("L", windowPlacement{Rect: testRect(0, 0, 100, 100), Owner: ownerOffset{Valid: true, DY: 1 << 30}}); !errors.Is(err, errInvalidOwnerOffset) {
		t.Errorf("slot.set must refuse it: %v", err)
	}
}

func TestOwnerRelativeTarget(t *testing.T) {
	stored := testRect(0, 0, 400, 250)
	o := ownerOffset{Valid: true, DX: 50, DY: 60}
	owner := ownerInfo{Hwnd: 1, Rect: testRect(1000, 100, 1800, 700), Monitor: testMonA.Rect}

	got, adjusted, err := ownerRelativeTarget(stored, o, owner, []monitorGeometry{testMonA})
	if err != nil || adjusted || got != testRect(1050, 160, 1450, 410) {
		t.Errorf("reachable: %+v adjusted=%v err=%v", got, adjusted, err)
	}

	far := ownerInfo{Hwnd: 1, Rect: testRect(5000, 5000, 5800, 5600), Monitor: testMonA.Rect}
	if got, adjusted, err = ownerRelativeTarget(stored, o, far, []monitorGeometry{testMonA}); err != nil || !adjusted || got.Right > testMonA.Work.Right {
		t.Errorf("unreachable must be fitted: %+v adjusted=%v err=%v", got, adjusted, err)
	}

	// Without the flag a window hanging half onto another monitor is left alone, with it it is kept on its owner's.
	onB := ownerInfo{Hwnd: 1, Rect: testRect(-1900, 100, -1100, 700), Monitor: testMonB.Rect}
	spill := ownerOffset{Valid: true, DX: 3700, DY: 60}
	mons := []monitorGeometry{testMonA, testMonB}
	if got, adjusted, err = ownerRelativeTarget(stored, spill, onB, mons); err != nil || adjusted || got.Left != 1800 {
		t.Errorf("without the flag: %+v adjusted=%v err=%v", got, adjusted, err)
	}
	spill.SameMonitor = true
	if got, adjusted, err = ownerRelativeTarget(stored, spill, onB, mons); err != nil || !adjusted || got.Right > 0 {
		t.Errorf("with the flag it must be clamped into its owner's monitor: %+v adjusted=%v err=%v", got, adjusted, err)
	}

	if _, _, err = ownerRelativeTarget(stored, ownerOffset{}, owner, mons); !errors.Is(err, errInvalidOwnerOffset) {
		t.Errorf("no offset: %v", err)
	}
}

func TestOwnerOffsetStateFileRoundTrip(t *testing.T) {
	rule, err := newWindowRule("a.exe", "C", "*")
	mustSucceed(t, err)
	sr := &storedRule{ID: "r1", windowRule: *rule}
	var s windowSlot
	mustSucceed(t, s.set("L", windowPlacement{Rect: testRect(100, 100, 500, 400), Owner: ownerOffset{Valid: true, DX: -20, DY: 35, SameMonitor: true}}))
	mustSucceed(t, s.set("M", windowPlacement{Rect: testRect(0, 0, 50, 50)}))
	sr.Slots = append(sr.Slots, s)

	data, err := marshalStateFile([]*storedRule{sr})
	mustSucceed(t, err)
	if strings.Count(string(data), `"owner"`) != 1 {
		t.Errorf("only the entry that has an owner offset writes one: %s", data)
	}
	res, err := parseStateFile(data)
	if err != nil || len(res.Problems) != 0 || !reflect.DeepEqual(res.Slots["r1"], sr.Slots) {
		t.Fatalf("round trip: err=%v problems=%v\n got %+v\nwant %+v", err, res.Problems, res.Slots["r1"], sr.Slots)
	}

	const bad = `{"version":1,"rules":{"r1":{"slots":[{"layouts":[{"layout":"L","left":0,"top":0,"right":100,"bottom":100,"state":"normal","owner":{"dx":2000000000,"dy":0,"same_monitor":false}}]}]}}}`
	res, err = parseStateFile([]byte(bad))
	if err != nil || len(res.Slots["r1"]) != 0 {
		t.Fatalf("an absurd owner offset drops the entry: err=%v slots=%+v", err, res.Slots)
	}
	found := false
	for _, p := range res.Problems {
		found = found || errors.Is(p, errInvalidOwnerOffset)
	}
	if !found {
		t.Errorf("the reason must be reported: %v", res.Problems)
	}
}

func TestRegisteringADialogRemembersItsOffsetFromItsOwner(t *testing.T) {
	src := newFakeSource()
	src.add(1, notepadWindow(snapAt(100, 100, 900, 700)))
	src.add(2, fakeWindow{class: "Dialog", exe: "notepad.exe", title: "Save As", snap: snapAt(200, 150, 600, 400), owner: 1})
	m := newTestManager(t, "", nil, src)

	_, err := m.toggleRegistration(2)
	mustSucceed(t, err)
	p, _ := storedPlacement(t, m, 0, "L")
	if want := (ownerOffset{Valid: true, DX: 100, DY: 50, SameMonitor: true}); p.Owner != want || p.Rect != testRect(200, 150, 600, 400) {
		t.Errorf("stored: %+v", p)
	}
	if cl := m.claims[2]; cl == nil || cl.sample.baseline.Owner != p.Owner {
		t.Errorf("the sampler's baseline must carry the offset too: %+v", m.claims[2])
	}
}

func TestRestorePutsADialogRelativeToItsOwner(t *testing.T) {
	src := newFakeSource()
	src.add(1, notepadWindow(snapAt(500, 300, 1300, 900)))
	dialog := src.add(2, dialogWindow(1, snapAt(0, 0, 400, 250)))
	stored := windowPlacement{Rect: testRect(200, 150, 600, 400), Owner: ownerOffset{Valid: true, DX: 100, DY: 50, SameMonitor: true}}
	m, clock := newRestoreTestManager(t, src, slotWithPlacement(t, stored))
	claimForRestore(t, m, 2, 0)

	*clock = clock.Add(restoreDetectDelay)
	mustRestoreDue(t, m)
	if dialog.snap.Rect != testRect(600, 350, 1000, 600) {
		t.Errorf("the dialog must come up at its owner plus the offset: %+v", dialog.snap.Rect)
	}
}

func TestRestoreFallsBackToTheAbsoluteRectWithoutAnOwner(t *testing.T) {
	src := newFakeSource()
	dialog := src.add(2, dialogWindow(77, snapAt(0, 0, 400, 250))) // its owner doesn't exist
	stored := windowPlacement{Rect: testRect(200, 150, 600, 400), Owner: ownerOffset{Valid: true, DX: 100, DY: 50}}
	m, clock := newRestoreTestManager(t, src, slotWithPlacement(t, stored))
	claimForRestore(t, m, 2, 0)

	*clock = clock.Add(restoreDetectDelay)
	mustRestoreDue(t, m)
	if dialog.snap.Rect != stored.Rect {
		t.Errorf("the absolute rect is the fallback: %+v", dialog.snap.Rect)
	}
}

func TestRestorePutsTheOwnerBackBeforeTheDialog(t *testing.T) {
	src := newFakeSource()
	owner := src.add(5, notepadWindow(snapAt(0, 0, 800, 600)))
	dialog := src.add(2, dialogWindow(5, snapAt(0, 0, 400, 250))) // the lower handle: a pass looks at it first
	ownerPlace := windowPlacement{Rect: testRect(500, 300, 1300, 900)}
	dialogPlace := windowPlacement{Rect: testRect(200, 150, 600, 400), Owner: ownerOffset{Valid: true, DX: 100, DY: 50, SameMonitor: true}}
	m, clock := newRestoreTestManager(t, src, slotWithPlacement(t, ownerPlace), slotWithPlacement(t, dialogPlace))
	claimForRestore(t, m, 5, 0)
	claimForRestore(t, m, 2, 1)

	*clock = clock.Add(restoreDetectDelay)
	mustRestoreDue(t, m)
	if dialog.snap.Rect != testRect(0, 0, 400, 250) {
		t.Fatalf("the dialog must wait while its owner is still being put back: %+v", dialog.snap.Rect)
	}
	for i := 0; i < 20 && m.hasPendingRestores(); i++ {
		*clock = clock.Add(restoreBusyRetryDelay)
		mustRestoreDue(t, m)
	}
	if m.hasPendingRestores() {
		t.Fatal("the restores must end")
	}
	if owner.snap.Rect != ownerPlace.Rect || dialog.snap.Rect != testRect(600, 350, 1000, 600) {
		t.Errorf("owner %+v dialog %+v", owner.snap.Rect, dialog.snap.Rect)
	}
}

func TestSampleRecordsTheNewOffsetWhenADialogIsMoved(t *testing.T) {
	src := newFakeSource()
	src.add(1, notepadWindow(snapAt(100, 100, 900, 700)))
	dialog := src.add(2, dialogWindow(1, snapAt(200, 150, 600, 400)))
	stored := windowPlacement{Rect: testRect(200, 150, 600, 400), Owner: ownerOffset{Valid: true, DX: 100, DY: 50, SameMonitor: true}}
	m, clock := newRestoreTestManager(t, src, slotWithPlacement(t, stored))
	claimForRestore(t, m, 2, 0)
	settleRestore(t, m, clock)

	moved := testRect(300, 200, 700, 450)
	dialog.snap.Rect = moved
	scanSample(t, m)
	if rep := scanSample(t, m); len(rep.Recorded) != 1 || len(rep.Problems) != 0 {
		t.Fatalf("the move must be recorded: %+v", rep)
	}
	p, _ := storedPlacement(t, m, 0, "L")
	if want := (ownerOffset{Valid: true, DX: 200, DY: 100, SameMonitor: true}); p.Rect != moved || p.Owner != want {
		t.Errorf("stored: %+v", p)
	}
}

func TestWin32WindowSourceOwnerOfUnownedWindow(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	hwnd := createTestWindow(t, "winbollocks owner test", 10, 20, 300, 200)
	defer func() {
		if res := wincoe.DestroyWindow(hwnd); res.Failed() {
			t.Errorf("DestroyWindow: %v", res.Err)
		}
	}()
	var src win32WindowSource
	if oi, err := src.ownerOf(hwnd); err != nil || oi != (ownerInfo{}) {
		t.Errorf("a window without an owner: %+v err=%v", oi, err)
	}
}
