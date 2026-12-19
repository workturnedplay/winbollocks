//go:build windows && amd64

package main

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"golang.org/x/sys/windows"
)

func readRulesFileText(t *testing.T, m *windowMemoryManager) string {
	t.Helper()
	data, err := os.ReadFile(m.files.rulesPath)
	mustSucceed(t, err)
	return string(data)
}

// parseRulesFileOf parses the rules file as it is on disk right now. Tests must look at the parsed rules, not search
// the text: rulesFileHeader documents the format with comment lines that contain "[rule r1]", "auto = true" etc.
func parseRulesFileOf(t *testing.T, m *windowMemoryManager) rulesFileResult {
	t.Helper()
	rr := mustParseRules(t, readRulesFileText(t, m))
	if len(rr.Problems) != 0 {
		t.Fatalf("the rules file has problems: %v", rr.Problems)
	}
	return rr
}

func TestRegisterAndUnregisterAWindow(t *testing.T) {
	src := newFakeSource()
	win := src.add(1, notepadWindow(snapAt(100, 100, 500, 400)))
	win.pid = 42
	m := newTestManager(t, "", nil, src)

	res, err := m.toggleRegistration(1)
	mustSucceed(t, err)
	if res.Toggle.Outcome != toggleCreatedRule || res.Toggle.Rule.ID != "r1" || res.Toggle.Slot != 0 || len(res.Problems) != 0 {
		t.Fatalf("register: %+v", res)
	}
	cl := m.claims[1]
	if cl == nil || cl.ref != (slotRef{RuleID: "r1", Slot: 0}) || cl.owner != (claimOwner{pid: 42, exe: "notepad.exe"}) {
		t.Fatalf("the window must hold the new slot: %+v", cl)
	}
	if cl.restore != nil {
		t.Error("a registered window must not be restored to where it was a moment ago")
	}
	if want := (windowPlacement{Rect: testRect(100, 100, 500, 400), State: windowStateNormal}); !cl.sample.seeded || cl.sample.baseline != want || cl.sample.layout != "L" {
		t.Errorf("the sampler's baseline must be the registered placement: %+v", cl.sample)
	}
	if rr := parseRulesFileOf(t, m); len(rr.Rules) != 1 || rr.Rules[0].ID != "r1" || !rr.Rules[0].Auto || len(rr.ReservedIDs) != 0 {
		t.Errorf("the rule must be in the rules file: %+v", rr.Rules)
	}
	if r, s := m.store.counts(); r != 1 || s != 1 {
		t.Errorf("counts %d/%d", r, s)
	}

	// Where the user lets go of it is remembered by the sampler.
	moved := testRect(300, 200, 700, 500)
	win.snap.Rect = moved
	scanSample(t, m)
	if rep := scanSample(t, m); len(rep.Recorded) != 1 || rep.Recorded[0].Placement.Rect != moved {
		t.Fatalf("the final place must be recorded: %+v", rep)
	}

	res, err = m.toggleRegistration(1)
	mustSucceed(t, err)
	if res.Toggle.Outcome != toggleRemovedSlot || !res.Toggle.RuleRemoved || len(m.claims) != 0 {
		t.Fatalf("un-register: %+v claims %+v", res, m.claims)
	}
	if r, s := m.store.counts(); r != 0 || s != 0 {
		t.Errorf("counts %d/%d", r, s)
	}
	if rr := parseRulesFileOf(t, m); len(rr.Rules) != 0 || len(rr.ReservedIDs) != 0 {
		t.Errorf("the rule must be gone from the rules file: %+v reserved %v", rr.Rules, rr.ReservedIDs)
	}
}

func TestToggleClaimsTheWindowFirstSoItIsUnregistered(t *testing.T) {
	src := newFakeSource()
	src.add(1, notepadWindow(snapAt(0, 0, 400, 300)))
	m := newTestManager(t, testNotepadRules, map[string][]windowSlot{"r1": {slotAtRect(t, "L", snapAt(0, 0, 400, 300))}}, src)

	res, err := m.toggleRegistration(1)
	mustSucceed(t, err)
	if res.Toggle.Outcome != toggleRemovedSlot || res.Toggle.RuleRemoved || len(m.claims) != 0 {
		t.Fatalf("a window a rule covers, not yet claimed by the scan, is un-registered: %+v", res)
	}
	if r, s := m.store.counts(); r != 1 || s != 0 {
		t.Errorf("the hand-written rule must stay: %d/%d", r, s)
	}
	if _, statErr := os.Stat(m.files.rulesPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("no file edit was needed: %v", statErr)
	}
}

func TestToggleIdenticalWindows(t *testing.T) {
	src := newFakeSource()
	src.add(1, notepadWindow(snapAt(0, 0, 400, 300)))
	src.add(2, notepadWindow(snapAt(500, 0, 900, 300)))
	m := newTestManager(t, "", nil, src)
	m.trackDuplicates = new(atomic.Bool)

	_, err := m.toggleRegistration(1)
	mustSucceed(t, err)
	if _, err = m.toggleRegistration(2); !errors.Is(err, errDupTrackingOff) {
		t.Fatalf("with duplicate tracking off: %v", err)
	}
	if r, s := m.store.counts(); r != 1 || s != 1 || len(m.claims) != 1 {
		t.Fatalf("a failed toggle must change nothing: %d/%d claims %d", r, s, len(m.claims))
	}

	m.trackDuplicates.Store(true)
	res, err := m.toggleRegistration(2)
	mustSucceed(t, err)
	if res.Toggle.Outcome != toggleAddedSlot || res.Toggle.Slot != 1 || res.Toggle.SlotCount != 2 {
		t.Fatalf("add: %+v", res.Toggle)
	}
	if ref, ok := claimOf(m, 2); !ok || ref != (slotRef{RuleID: "r1", Slot: 1}) {
		t.Errorf("window 2 must hold slot 1: %+v %v", ref, ok)
	}
}

func TestToggleRegistrationRefusals(t *testing.T) {
	src := newFakeSource()
	good := snapAt(0, 0, 400, 300)
	src.add(1, notepadWindow(good))
	src.add(2, fakeWindow{class: "Notepad", exe: "notepad.exe", title: "own", snap: good, own: true})
	src.add(3, notepadWindow(good)).dead = true
	src.add(4, notepadWindow(windowSnapshot{Rect: testRect(0, 0, 1920, 1080), Fullscreen: true}))
	src.add(5, notepadWindow(windowSnapshot{State: windowStateMaximized, Rect: testRect(0, 0, 400, 300)}))
	src.add(6, fakeWindow{class: "Notepad", exe: "notepad.exe", title: "t", snap: good, exeErr: errProcessNameUnreadable})
	m := newTestManager(t, "", nil, src)

	tests := []struct {
		name string
		hwnd windows.Handle
		want error
	}{
		{"zero", 0, errRegisterGone},
		{"unknown", 99, errRegisterGone},
		{"dead", 3, errRegisterGone},
		{"own", 2, errRegisterOwn},
		{"fullscreen", 4, errRegisterFullscreen},
		{"maximized", 5, errRegisterNotNormal},
		{"exe unreadable", 6, errProcessNameUnreadable},
	}
	for _, tt := range tests {
		if _, err := m.toggleRegistration(tt.hwnd); !errors.Is(err, tt.want) {
			t.Errorf("%s: %v, want %v", tt.name, err, tt.want)
		}
	}
	src.layoutErr = errNoMonitors
	if _, err := m.toggleRegistration(1); !errors.Is(err, errNoMonitors) {
		t.Errorf("no layout: %v", err)
	}
	if r, s := m.store.counts(); r != 0 || s != 0 || len(m.claims) != 0 {
		t.Errorf("a refusal must change nothing: %d/%d claims %d", r, s, len(m.claims))
	}

	notReady := newManagerOnFiles(t, newTestMemoryFiles(t), newFakeSource())
	if _, err := notReady.toggleRegistration(1); !errors.Is(err, errManagerNotReady) {
		t.Errorf("not ready: %v", err)
	}
}

func TestToggleWithAnUnreadableRulesFileChangesNothing(t *testing.T) {
	src := newFakeSource()
	src.add(1, notepadWindow(snapAt(0, 0, 400, 300)))
	m := newTestManager(t, "", nil, src)
	mustSucceed(t, os.Mkdir(m.files.rulesPath, 0o750)) // a directory where the rules file should be

	if _, err := m.toggleRegistration(1); !errors.Is(err, errNotRegularFile) {
		t.Fatalf("got %v", err)
	}
	if r, s := m.store.counts(); r != 0 || s != 0 || len(m.claims) != 0 {
		t.Errorf("counts %d/%d claims %d", r, s, len(m.claims))
	}
}

func TestRegisterNoticeTexts(t *testing.T) {
	rule := &storedRule{ID: "r1", Auto: true, windowRule: windowRule{Exe: "notepad.exe", Class: "Notepad", Title: mustPattern(t, "*Notepad")}}
	created := registerSuccessText(toggleResult{Outcome: toggleCreatedRule, Rule: rule, Slot: 0, SlotCount: 1, RuleCreated: true}, `C:\x\rules.ini`)
	for _, want := range []string{"Registered (slot 1 of 1)", "notepad.exe", "Notepad", "*Notepad", "rule r1", `C:\x\rules.ini`, "un-register"} {
		if !strings.Contains(created, want) {
			t.Errorf("created: %q is missing %q", created, want)
		}
	}
	added := registerSuccessText(toggleResult{Outcome: toggleAddedSlot, Rule: rule, Slot: 1, SlotCount: 2}, "p")
	if !strings.Contains(added, "slot 2 of 2 of rule r1") {
		t.Errorf("added: %q", added)
	}
	removedWithRule := registerSuccessText(toggleResult{Outcome: toggleRemovedSlot, Rule: rule, Slot: 0, RuleRemoved: true}, "p")
	if !strings.Contains(removedWithRule, "Un-registered") || !strings.Contains(removedWithRule, "removed from p") {
		t.Errorf("removed with rule: %q", removedWithRule)
	}
	removedKept := registerSuccessText(toggleResult{Outcome: toggleRemovedSlot, Rule: rule, Slot: 0, SlotCount: 2}, "p")
	if !strings.Contains(removedKept, "stays in p") || !strings.Contains(removedKept, "2 other window(s)") {
		t.Errorf("removed, rule kept: %q", removedKept)
	}
	if got := registerSuccessText(toggleResult{Outcome: toggleOutcome(9), Rule: rule}, "p"); !strings.Contains(got, "unexpected") {
		t.Errorf("invalid outcome: %q", got)
	}
}

func TestRegisterFailureTexts(t *testing.T) {
	tests := []struct {
		err  error
		want string
	}{
		{errManagerNotReady, "isn't running"},
		{errRegisterGone, "gone"},
		{errRegisterOwn, "winbollocks itself"},
		{errRegisterFullscreen, "fullscreen"},
		{errRegisterNotNormal, "minimized or maximized"},
		{errProcessNameUnreadable, "program"},
		{errDupTrackingOff, "identical windows"},
		{errTooManySlots, fmt.Sprint(maxSlotsPerRule)},
		{errRuleLimit, fmt.Sprint(maxRules)},
		{errNoMonitors, "monitor"},
		{errRulesUnreadable, "rules file"},
		{errNotRegularFile, "rules file"},
		{errDuplicateRuleID, "rules file"},
	}
	for _, tt := range tests {
		got := registerFailureText(fmt.Errorf("outer: %w", tt.err))
		if !strings.HasPrefix(got, "Not registered:") || !strings.Contains(got, tt.want) {
			t.Errorf("%v: %q, want it to contain %q", tt.err, got, tt.want)
		}
	}
	if got := registerFailureText(errors.New("boom")); !strings.Contains(got, "boom") {
		t.Errorf("unknown error: %q", got)
	}
}
