//go:build windows && amd64

package main

import (
	"errors"
	"testing"

	"github.com/workturnedplay/wincoe"
)

func testRect(l, t, r, b int32) wincoe.RECT {
	return wincoe.RECT{Left: l, Top: t, Right: r, Bottom: b}
}

func mustPattern(t *testing.T, src string) titlePattern {
	t.Helper()
	p, err := parseTitlePattern(src)
	if err != nil {
		t.Fatalf("parseTitlePattern(%q): %v", src, err)
	}
	return p
}

func TestTitlePatternMatching(t *testing.T) {
	tests := []struct {
		pattern string
		title   string
		want    bool
	}{
		{"* - Notepad$", "foo.txt - Notepad", true},
		{"* - Notepad$", "Untitled - Notepad", true},
		{"* - Notepad$", " - Notepad", true},
		{"* - Notepad$", "foo.txt - Notepad extra", false},
		{"* - Notepad$", "Notepad", false},
		{"^calc", "Calculator", false}, // the whole title must match, the ^ only restates it
		{"^calc", "My Calculator", false},
		{"^calc", "calc", true},
		{"calc", "My Calculator", false}, // not "contains": *calc* is that
		{"*calc*", "My Calculator", true},
		{"calc*", "Calculator", true},
		{"*ator$", "Calculator", true},
		{"ator$", "Calculator", false},
		{"*ator$", "Calculator!", false},
		{"^abc$", "ABC", true}, // case-insensitive
		{"^abc$", "abcd", false},
		{"^a?c$", "abc", true},
		{"^a?c$", "ac", false}, // '?' is exactly one char, never zero
		{"^a?c$", "abbc", false},
		{"^a*c$", "ac", true}, // '*' may be empty
		{"^a*c$", "abbbc", true},
		{"^a*b*c$", "aXXbYYc", true},
		{"^a*b*c$", "aXXcYYb", false},
		{"^$", "", true},
		{"^$", "x", false},
		{"$", "anything", false}, // an anchor alone is an empty pattern, which only matches an empty title
		{"$", "", true},
		{"^", "anything", false},
		{"^", "", true},
		{"*", "", true},
		{"?", "", false},
		{"^é?$", "éé", true}, // by character, not by UTF-16 unit
		{"^?$", "😀", true},   // a surrogate pair is one character
		{"^Ä$", "ä", true},
		{`^a\*b$`, "a*b", true},
		{`^a\*b$`, "aXb", false},
		{`^a\?b$`, "a?b", true},
		{`^a\?b$`, "aXb", false},
		{`^C:\\Users$`, `C:\Users`, true},
		{`\^x`, "a^x", false},
		{`\^x`, "^x", true},
		{`x\$`, "x$y", false},
		{`x\$`, "x$", true},
		{`^dir\\$`, `dir\`, true}, // the '$' after an even number of backslashes is an anchor
	}
	for _, tt := range tests {
		p := mustPattern(t, tt.pattern)
		if got := p.matches(tt.title); got != tt.want {
			t.Errorf("pattern %q vs title %q: got %v, want %v", tt.pattern, tt.title, got, tt.want)
		}
	}
}

func TestTitlePatternMatchingIsNotExponential(t *testing.T) {
	p := mustPattern(t, "*a*a*a*a*a*a*a*a*a*b")
	title := ""
	for i := 0; i < 400; i++ {
		title += "a"
	}
	if p.matches(title) { // no 'b' in it; must answer (quickly) false
		t.Fatal("must not match")
	}
}

func TestTitlePatternParseErrors(t *testing.T) {
	long := make([]rune, maxPatternRunes+1)
	for i := range long {
		long[i] = 'a'
	}
	tests := []struct {
		pattern string
		want    error
	}{
		{"", errEmptyPattern},
		{string(long), errPatternTooLong},
		{"a^b", errBadPatternAnchor},
		{"a$b", errBadPatternAnchor},
		{"^^", errBadPatternAnchor},
		{"$$", errBadPatternAnchor},
		{`abc\`, errTrailingEscape},
		{`a\qb`, errBadEscape},
		{`C:\Users`, errBadEscape},
	}
	for _, tt := range tests {
		_, err := parseTitlePattern(tt.pattern)
		if !errors.Is(err, tt.want) {
			t.Errorf("parseTitlePattern(%q): err=%v, want it to wrap %v", tt.pattern, err, tt.want)
		}
	}
}

func TestExactTitlePattern(t *testing.T) {
	titles := []string{
		"Untitled - Notepad",
		`a*b?c^d$e\f`,
		`dir\`,
		"$",
		"^",
		"*",
		"",
		"日本語のタイトル",
	}
	for _, title := range titles {
		p, err := newExactTitlePattern(title)
		if err != nil {
			t.Fatalf("newExactTitlePattern(%q): %v", title, err)
		}
		if !p.matches(title) {
			t.Errorf("exact pattern %q must match its own title %q", p, title)
		}
		if p.matches(title+"x") || p.matches("x"+title) {
			t.Errorf("exact pattern %q must not match a title with extra chars around %q", p, title)
		}
	}
	p, err := newExactTitlePattern("a*b")
	if err != nil {
		t.Fatal(err)
	}
	if p.matches("aXb") || p.matches("ab") {
		t.Error("the '*' of the title must be literal in an exact pattern")
	}
}

func TestExactTitlePatternOfLongestTitle(t *testing.T) {
	// getWindowTextFast reads at most 512 UTF-16 units; all of them special chars is the worst case for escaping.
	title := make([]rune, 512)
	for i := range title {
		title[i] = '*'
	}
	if _, err := newExactTitlePattern(string(title)); err != nil {
		t.Fatalf("the exact pattern of a maximal all-special title must still compile: %v", err)
	}
}

func TestNewWindowRuleValidation(t *testing.T) {
	bad := []struct{ exe, class, pattern string }{
		{"", "Notepad", "*"},
		{"  ", "Notepad", "*"},
		{`C:\Windows\notepad.exe`, "Notepad", "*"},
		{"a/b.exe", "Notepad", "*"},
		{"notepad.exe", "", "*"},
	}
	for _, b := range bad {
		if _, err := newWindowRule(b.exe, b.class, b.pattern); !errors.Is(err, errInvalidRule) {
			t.Errorf("newWindowRule(%q,%q,%q): err=%v, want errInvalidRule", b.exe, b.class, b.pattern, err)
		}
	}
	if _, err := newWindowRule("notepad.exe", "Notepad", "a^b"); !errors.Is(err, errBadPatternAnchor) {
		t.Errorf("a bad pattern must surface its own error, got %v", err)
	}
}

func TestWindowRuleMatches(t *testing.T) {
	r, err := newWindowRule("Notepad.exe", "Notepad", "* - Notepad$")
	if err != nil {
		t.Fatal(err)
	}
	if !r.matches("notepad.EXE", "NOTEPAD", "a.txt - Notepad") {
		t.Error("exe and class are compared case-insensitively")
	}
	if r.matches("other.exe", "Notepad", "a.txt - Notepad") || r.matches("notepad.exe", "Other", "a.txt - Notepad") || r.matches("notepad.exe", "Notepad", "a.txt") {
		t.Error("every one of exe, class and title must match")
	}
	var nilRule *windowRule
	if nilRule.matches("a", "b", "c") {
		t.Error("a nil rule matches nothing")
	}
	if got := r.describe(); got != "exe=Notepad.exe class=Notepad title=* - Notepad$" {
		t.Errorf("describe() = %q", got)
	}
}

func TestSlotMemoryPerLayout(t *testing.T) {
	var s windowSlot
	pl := func(l int32) windowPlacement {
		return windowPlacement{Rect: testRect(l, 10, l+300, 210), State: windowStateNormal}
	}
	if _, _, ok := s.lookup("A"); ok {
		t.Fatal("an empty slot has nothing to look up")
	}
	for i, layout := range []layoutKey{"A", "B", "C", "D", "E"} {
		if err := s.set(layout, pl(int32(i)*10)); err != nil {
			t.Fatal(err)
		}
	}
	if len(s.Entries) != maxLayoutsPerSlot {
		t.Fatalf("entries=%d, want the cap %d", len(s.Entries), maxLayoutsPerSlot)
	}
	if _, _, ok := s.lookup("A"); ok {
		// "A" was the oldest and got evicted; lookup falls back to the most recent entry, which is exact==false
		if _, exact, _ := s.lookup("A"); exact {
			t.Error("the evicted layout must not be an exact hit")
		}
	}
	p, exact, ok := s.lookup("E")
	if !ok || !exact || p.Rect.Left != 40 {
		t.Errorf("lookup(E) = %+v exact=%v ok=%v", p, exact, ok)
	}
	// Updating an old layout moves it to the front and replaces it.
	if err := s.set("C", pl(999)); err != nil {
		t.Fatal(err)
	}
	if s.Entries[0].Layout != "C" || s.Entries[0].Placement.Rect.Left != 999 || len(s.Entries) != maxLayoutsPerSlot {
		t.Errorf("entries after update: %+v", s.Entries)
	}
	// Unknown layout falls back to the most recently updated entry.
	p, exact, ok = s.lookup("Z")
	if !ok || exact || p.Rect.Left != 999 {
		t.Errorf("lookup(Z) = %+v exact=%v ok=%v, want the most recent entry, inexact", p, exact, ok)
	}
}

func TestSlotSetRejectsGarbage(t *testing.T) {
	var s windowSlot
	good := windowPlacement{Rect: testRect(0, 0, 100, 100)}
	if err := s.set("", good); !errors.Is(err, errEmptyLayout) {
		t.Errorf("empty layout: %v", err)
	}
	if err := s.set("A", windowPlacement{Rect: testRect(10, 10, 10, 50)}); !errors.Is(err, errInvalidRect) {
		t.Errorf("zero-width rect: %v", err)
	}
	if err := s.set("A", windowPlacement{Rect: testRect(0, 0, 100, 100), State: 77}); !errors.Is(err, errInvalidState) {
		t.Errorf("bad state: %v", err)
	}
	if err := s.set("A", windowPlacement{Rect: testRect(0, 0, 1<<30, 100)}); !errors.Is(err, errInvalidRect) {
		t.Errorf("absurd rect: %v", err)
	}
	if len(s.Entries) != 0 {
		t.Errorf("rejected sets must leave the slot untouched, has %d entries", len(s.Entries))
	}
	var nilSlot *windowSlot
	if err := nilSlot.set("A", good); !errors.Is(err, errBadSlotIndex) {
		t.Errorf("nil slot: %v", err)
	}
}

func TestRuleSlots(t *testing.T) {
	r, err := newWindowRule("a.exe", "C", "*")
	if err != nil {
		t.Fatal(err)
	}
	p := windowPlacement{Rect: testRect(0, 0, 100, 100)}
	if idx, err := r.addSlot("L", p, false); err != nil || idx != 0 {
		t.Fatalf("first slot must always be allowed, even with dup tracking off: idx=%d err=%v", idx, err)
	}
	if _, err := r.addSlot("L", p, false); !errors.Is(err, errDupTrackingOff) {
		t.Fatalf("second slot with dup tracking off: %v", err)
	}
	for i := 1; i < maxSlotsPerRule; i++ {
		if idx, err := r.addSlot("L", p, true); err != nil || idx != i {
			t.Fatalf("slot %d: idx=%d err=%v", i, idx, err)
		}
	}
	if _, err := r.addSlot("L", p, true); !errors.Is(err, errTooManySlots) {
		t.Fatalf("over the limit: %v", err)
	}
	if err := r.removeSlot(-1); !errors.Is(err, errBadSlotIndex) {
		t.Errorf("removeSlot(-1): %v", err)
	}
	if err := r.removeSlot(maxSlotsPerRule); !errors.Is(err, errBadSlotIndex) {
		t.Errorf("removeSlot(len): %v", err)
	}
	if err := r.removeSlot(0); err != nil || len(r.Slots) != maxSlotsPerRule-1 {
		t.Errorf("removeSlot(0): err=%v slots=%d", err, len(r.Slots))
	}
	var nilRule *windowRule
	if err := nilRule.canAddSlot(true); !errors.Is(err, errInvalidRule) {
		t.Errorf("nil rule canAddSlot: %v", err)
	}
}

func TestRuleCloneIsDeep(t *testing.T) {
	r, err := newWindowRule("a.exe", "C", "*")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.addSlot("L", windowPlacement{Rect: testRect(0, 0, 100, 100)}, true); err != nil {
		t.Fatal(err)
	}
	c := r.clone()
	if err := c.Slots[0].set("L", windowPlacement{Rect: testRect(5, 5, 105, 105)}); err != nil {
		t.Fatal(err)
	}
	if got := r.Slots[0].Entries[0].Placement.Rect.Left; got != 0 {
		t.Errorf("modifying the clone changed the original (Left=%d)", got)
	}
	var nilRule *windowRule
	if nilRule.clone() != nil {
		t.Error("clone of nil must be nil")
	}
}

func TestComputeLayoutKey(t *testing.T) {
	a := monitorGeometry{Rect: testRect(0, 0, 1920, 1080), Work: testRect(0, 0, 1920, 1040), DPI: 96}
	b := monitorGeometry{Rect: testRect(-1920, 0, 0, 1080), Work: testRect(-1920, 0, 0, 1080), DPI: 144}

	k1, err := computeLayoutKey([]monitorGeometry{a, b})
	if err != nil {
		t.Fatal(err)
	}
	k2, err := computeLayoutKey([]monitorGeometry{b, a})
	if err != nil || k1 != k2 {
		t.Errorf("order must not matter: %q vs %q (err=%v)", k1, k2, err)
	}
	a2 := a
	a2.Work = testRect(0, 40, 1920, 1080) // taskbar moved to the top
	if k3, err := computeLayoutKey([]monitorGeometry{a2, b}); err != nil || k3 != k1 {
		t.Errorf("work area changes must not change the key: %q vs %q (err=%v)", k3, k1, err)
	}
	b2 := b
	b2.DPI = 96
	if k4, err := computeLayoutKey([]monitorGeometry{a, b2}); err != nil || k4 == k1 {
		t.Errorf("a DPI change must change the key (err=%v)", err)
	}
	if k5, err := computeLayoutKey([]monitorGeometry{a}); err != nil || k5 == k1 {
		t.Errorf("a different monitor count must change the key (err=%v)", err)
	}
	if _, err := computeLayoutKey(nil); !errors.Is(err, errNoMonitors) {
		t.Errorf("no monitors: %v", err)
	}
	if _, err := computeLayoutKey([]monitorGeometry{{Rect: testRect(0, 0, 0, 0)}}); !errors.Is(err, errInvalidRect) {
		t.Errorf("empty monitor rect: %v", err)
	}
	// computeLayoutKey must not reorder the caller's slice.
	in := []monitorGeometry{a, b}
	if _, err := computeLayoutKey(in); err != nil || in[0] != a || in[1] != b {
		t.Errorf("input slice was modified: %+v (err=%v)", in, err)
	}
}

var (
	testMonA = monitorGeometry{Rect: testRect(0, 0, 1920, 1080), Work: testRect(0, 0, 1920, 1040), DPI: 96}
	testMonB = monitorGeometry{Rect: testRect(-1920, 0, 0, 1080), Work: testRect(-1920, 0, 0, 1080), DPI: 96}
)

func TestFitRectToMonitors(t *testing.T) {
	tests := []struct {
		name         string
		in           wincoe.RECT
		mons         []monitorGeometry
		want         wincoe.RECT
		wantAdjusted bool
	}{
		{"fully inside", testRect(100, 100, 900, 700), []monitorGeometry{testMonA}, testRect(100, 100, 900, 700), false},
		{"hanging off the right but grabbable", testRect(1800, 100, 2600, 700), []monitorGeometry{testMonA}, testRect(1800, 100, 2600, 700), false},
		{"bigger than the screen but title reachable", testRect(0, 0, 3000, 2000), []monitorGeometry{testMonA}, testRect(0, 0, 3000, 2000), false},
		{"only 50px visible horizontally", testRect(1870, 100, 2670, 700), []monitorGeometry{testMonA}, testRect(1120, 100, 1920, 700), true},
		{"far off-screen", testRect(5000, 5000, 5800, 5600), []monitorGeometry{testMonA}, testRect(1120, 440, 1920, 1040), true},
		{"title bar above the top", testRect(100, -50, 900, 550), []monitorGeometry{testMonA}, testRect(100, 0, 900, 600), true},
		{"on the second monitor, still present", testRect(-1500, 100, -700, 700), []monitorGeometry{testMonA, testMonB}, testRect(-1500, 100, -700, 700), false},
		{"on the second monitor, now unplugged", testRect(-1500, 100, -700, 700), []monitorGeometry{testMonA}, testRect(0, 100, 800, 700), true},
		{"unreachable and bigger than the work area", testRect(5000, 5000, 8000, 8000), []monitorGeometry{testMonA}, testRect(0, 0, 1920, 1040), true},
		{"picks the nearest monitor", testRect(-5000, 100, -4200, 700), []monitorGeometry{testMonA, testMonB}, testRect(-1920, 100, -1120, 700), true},
	}
	for _, tt := range tests {
		got, adjusted, err := fitRectToMonitors(tt.in, tt.mons)
		if err != nil {
			t.Errorf("%s: unexpected error: %v", tt.name, err)
			continue
		}
		if got != tt.want || adjusted != tt.wantAdjusted {
			t.Errorf("%s: got %+v adjusted=%v, want %+v adjusted=%v", tt.name, got, adjusted, tt.want, tt.wantAdjusted)
		}
	}
}

func TestFitRectToMonitorsErrors(t *testing.T) {
	if _, _, err := fitRectToMonitors(testRect(0, 0, 100, 100), nil); !errors.Is(err, errNoMonitors) {
		t.Errorf("no monitors: %v", err)
	}
	broken := monitorGeometry{Rect: testRect(0, 0, 1920, 1080), Work: testRect(0, 0, 0, 0)}
	if _, _, err := fitRectToMonitors(testRect(0, 0, 100, 100), []monitorGeometry{broken}); !errors.Is(err, errNoMonitors) {
		t.Errorf("only monitors without a usable work area: %v", err)
	}
	if _, _, err := fitRectToMonitors(testRect(0, 0, 0, 100), []monitorGeometry{testMonA}); !errors.Is(err, errInvalidRect) {
		t.Errorf("invalid rect: %v", err)
	}
	// A broken monitor next to a good one is just ignored.
	if _, _, err := fitRectToMonitors(testRect(0, 0, 100, 100), []monitorGeometry{broken, testMonA}); err != nil {
		t.Errorf("a good monitor must be enough: %v", err)
	}
}

func TestRestoreTargetFor(t *testing.T) {
	var s windowSlot
	if _, err := restoreTargetFor(&s, "L", []monitorGeometry{testMonA}); !errors.Is(err, errNoPlacement) {
		t.Errorf("empty slot: %v", err)
	}
	if _, err := restoreTargetFor(nil, "L", []monitorGeometry{testMonA}); !errors.Is(err, errNoPlacement) {
		t.Errorf("nil slot: %v", err)
	}
	if err := s.set("docked", windowPlacement{Rect: testRect(-1500, 100, -700, 700), State: windowStateMaximized}); err != nil {
		t.Fatal(err)
	}
	got, err := restoreTargetFor(&s, "docked", []monitorGeometry{testMonA, testMonB})
	if err != nil || !got.ExactLayout || got.Adjusted || got.Placement.State != windowStateMaximized || got.Placement.Rect.Left != -1500 {
		t.Errorf("exact layout: %+v err=%v", got, err)
	}
	got, err = restoreTargetFor(&s, "undocked", []monitorGeometry{testMonA})
	if err != nil || got.ExactLayout || !got.Adjusted || got.Placement.Rect.Left != 0 || got.Placement.State != windowStateMaximized {
		t.Errorf("other layout must be fitted onto the monitors and keep its state: %+v err=%v", got, err)
	}
}

func TestSlotAnchorsFor(t *testing.T) {
	r, err := newWindowRule("a.exe", "C", "*")
	if err != nil {
		t.Fatal(err)
	}
	for i := int32(0); i < 3; i++ {
		if _, err := r.addSlot("L", windowPlacement{Rect: testRect(i*100, 0, i*100+50, 50)}, true); err != nil {
			t.Fatal(err)
		}
	}
	got := slotAnchorsFor(r, map[int]bool{1: true}, "L")
	if len(got) != 2 || got[0].Slot != 0 || got[1].Slot != 2 || got[1].Rect.Left != 200 {
		t.Errorf("got %+v", got)
	}
	if got := slotAnchorsFor(r, nil, "L"); len(got) != 3 {
		t.Errorf("a nil claimed map means nothing is claimed, got %+v", got)
	}
	if got := slotAnchorsFor(nil, nil, "L"); got != nil {
		t.Errorf("nil rule: %+v", got)
	}
}

func TestAssignSlotsByProximity(t *testing.T) {
	free := []slotAnchor{
		{Slot: 0, Rect: testRect(0, 0, 400, 300)},
		{Slot: 1, Rect: testRect(1000, 0, 1400, 300)},
	}
	cands := []slotCandidate{
		{ID: 1, Order: 1, Rect: testRect(2, 1, 401, 300)},    // near slot 0, but the OLDER window...
		{ID: 2, Order: 0, Rect: testRect(998, 0, 1400, 301)}, // near slot 1, and older
	}
	got := assignSlots(free, cands)
	want := []slotAssignment{{ID: 1, Slot: 0}, {ID: 2, Slot: 1}}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("each window must get the slot it sits at, regardless of age: got %+v, want %+v", got, want)
	}
}

func TestAssignSlotsTiesAndLeftovers(t *testing.T) {
	same := testRect(0, 0, 400, 300)
	free := []slotAnchor{{Slot: 3, Rect: same}, {Slot: 1, Rect: same}}
	cands := []slotCandidate{
		{ID: 30, Order: 5, Rect: same},
		{ID: 10, Order: 1, Rect: same},
		{ID: 20, Order: 2, Rect: same},
	}
	got := assignSlots(free, cands)
	// Equal distances: the older (lower Order) windows first, and the lower slot first.
	want := []slotAssignment{{ID: 10, Slot: 1}, {ID: 20, Slot: 3}}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("got %+v, want %+v", got, want)
	}
	if got := assignSlots(nil, cands); got != nil {
		t.Errorf("no free slots: %+v", got)
	}
	if got := assignSlots(free, nil); got != nil {
		t.Errorf("no candidates: %+v", got)
	}
}

func TestAssignSlotsNeverAssignsAnIDTwice(t *testing.T) {
	free := []slotAnchor{{Slot: 0, Rect: testRect(0, 0, 100, 100)}, {Slot: 1, Rect: testRect(0, 0, 100, 100)}}
	cands := []slotCandidate{
		{ID: 7, Order: 0, Rect: testRect(0, 0, 100, 100)},
		{ID: 7, Order: 1, Rect: testRect(0, 0, 100, 100)},
	}
	got := assignSlots(free, cands)
	if len(got) != 1 || got[0].ID != 7 {
		t.Errorf("a duplicated ID must only be assigned once: %+v", got)
	}
}

func TestAssignSlotsIsBoundedAndDoesNotModifyInput(t *testing.T) {
	free := []slotAnchor{{Slot: 0, Rect: testRect(0, 0, 100, 100)}}
	cands := make([]slotCandidate, 0, 1000)
	for i := 0; i < 1000; i++ {
		cands = append(cands, slotCandidate{ID: uintptr(1000 - i), Order: uint64(1000 - i), Rect: testRect(0, 0, 100, 100)})
	}
	first := cands[0]
	got := assignSlots(free, cands)
	if len(got) != 1 {
		t.Fatalf("got %+v", got)
	}
	if cands[0] != first {
		t.Error("assignSlots reordered the caller's slice")
	}
}

func TestDecideSample(t *testing.T) {
	stored := windowPlacement{Rect: testRect(100, 100, 900, 700), State: windowStateNormal}
	moved := testRect(300, 200, 1100, 800)
	base := sampleInput{
		Prev: windowStateNormal, Cur: windowStateNormal,
		CurRect: stored.Rect, Stored: stored, RectStable: true,
		TrackMaximized: true, TrackMinimized: true,
	}
	with := func(f func(in *sampleInput)) sampleInput {
		in := base
		f(&in)
		return in
	}
	tests := []struct {
		name string
		in   sampleInput
		want sampleDecision
	}{
		{"nothing changed", base, sampleDecision{}},
		{"within tolerance", with(func(in *sampleInput) { in.CurRect = testRect(101, 99, 901, 702) }), sampleDecision{}},
		{"user moved it", with(func(in *sampleInput) { in.CurRect = moved }), sampleDecision{RecordRect: true}},
		{"moved but still animating", with(func(in *sampleInput) { in.CurRect = moved; in.RectStable = false }), sampleDecision{}},
		{"gesture active", with(func(in *sampleInput) { in.CurRect = moved; in.GestureActive = true }), sampleDecision{}},
		{"normal to maximized", with(func(in *sampleInput) { in.Cur = windowStateMaximized; in.CurRect = testRect(0, 0, 1920, 1040) }), sampleDecision{RecordState: true}},
		{"still maximized", with(func(in *sampleInput) {
			in.Prev, in.Cur = windowStateMaximized, windowStateMaximized
			in.Stored.State = windowStateMaximized
			in.CurRect = testRect(0, 0, 1920, 1040)
		}), sampleDecision{}},
		{"maximized but not tracked", with(func(in *sampleInput) { in.Cur = windowStateMaximized; in.TrackMaximized = false }), sampleDecision{}},
		{"minimized but not tracked", with(func(in *sampleInput) { in.Cur = windowStateMinimized; in.TrackMinimized = false }), sampleDecision{}},
		{"normal to minimized", with(func(in *sampleInput) { in.Cur = windowStateMinimized }), sampleDecision{RecordState: true}},
		{"maximized back to normal somewhere else", with(func(in *sampleInput) {
			in.Prev = windowStateMaximized
			in.Stored.State = windowStateMaximized
			in.CurRect = moved
		}), sampleDecision{ApplyStoredRect: true, RecordState: true}},
		{"maximized back to normal at the right place", with(func(in *sampleInput) {
			in.Prev = windowStateMaximized
			in.Stored.State = windowStateMaximized
		}), sampleDecision{RecordState: true}},
		{"minimized back to normal somewhere else, minimized tracked", with(func(in *sampleInput) {
			in.Prev = windowStateMinimized
			in.CurRect = moved
		}), sampleDecision{ApplyStoredRect: true}},
		{"minimized back to normal, minimized NOT tracked: not restored", with(func(in *sampleInput) {
			in.Prev = windowStateMinimized
			in.TrackMinimized = false
			in.CurRect = moved
		}), sampleDecision{RecordRect: true}},
		{"stored maximized but the window is normal and moved (missed transition)", with(func(in *sampleInput) {
			in.Stored.State = windowStateMaximized
			in.CurRect = moved
		}), sampleDecision{RecordState: true, RecordRect: true}},
		{"invalid current state is ignored", with(func(in *sampleInput) { in.Cur = 9 }), sampleDecision{}},
	}
	for _, tt := range tests {
		if got := decideSample(tt.in); got != tt.want {
			t.Errorf("%s: got %+v, want %+v", tt.name, got, tt.want)
		}
	}
}

func TestWindowShowStateString(t *testing.T) {
	if windowStateNormal.String() != "normal" || windowStateMaximized.String() != "maximized" || windowStateMinimized.String() != "minimized" {
		t.Error("unexpected String() of a valid state")
	}
	if got := windowShowState(9).String(); got != "invalid(9)" {
		t.Errorf("got %q", got)
	}
}
