//go:build windows && amd64

package main

import (
	"bytes"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

var testPlace = windowPlacement{Rect: testRect(100, 100, 900, 700), State: windowStateNormal}

func testNotepadIdentity(title string) windowIdentity {
	return windowIdentity{Exe: "notepad.exe", Class: "Notepad", Title: title}
}

func mustParseRules(t *testing.T, text string) rulesFileResult {
	t.Helper()
	rr, err := parseRulesFile([]byte(text))
	if err != nil {
		t.Fatalf("parseRulesFile: %v", err)
	}
	return rr
}

/* ---- additions to the pattern language / rule validation ---- */

func TestTitlePatternControlCharEscapes(t *testing.T) {
	tests := []struct {
		pattern string
		title   string
		want    bool
	}{
		{`^a\nb$`, "a\nb", true},
		{`^a\nb$`, "anb", false},
		{`^a\rb$`, "a\rb", true},
		{`^a\tb$`, "a\tb", true},
		{`^caf\u00e9$`, "CAFÉ", true},
		{`^\u0041$`, "a", true},
		{`^a\u002ab$`, "a*b", true}, // \u002a is '*': a literal, never a wildcard
		{`^a\u002ab$`, "aXb", false},
		{`\u0024`, "cost$", true}, // '$' from an escape is literal, never an anchor
		{`\u0024`, "cost", false},
	}
	for _, tt := range tests {
		p, err := parseTitlePattern(tt.pattern)
		if err != nil {
			t.Errorf("parseTitlePattern(%q): %v", tt.pattern, err)
			continue
		}
		if got := p.matches(tt.title); got != tt.want {
			t.Errorf("pattern %q vs title %q: got %v, want %v", tt.pattern, tt.title, got, tt.want)
		}
	}
	for _, bad := range []string{`abc\u`, `\u12`, `\u12g4`, `\ud800`, `\u0000`, `\x41`} {
		if _, err := parseTitlePattern(bad); !errors.Is(err, errBadEscape) {
			t.Errorf("parseTitlePattern(%q): err=%v, want errBadEscape", bad, err)
		}
	}
}

func TestExactTitlePatternWithControlChars(t *testing.T) {
	titles := []string{"a\nb", "tab\there", "\r\n", "x\u0085y", "line\u2028sep", "bell\a", "\x7f"}
	for _, title := range titles {
		p, err := newExactTitlePattern(title)
		if err != nil {
			t.Errorf("newExactTitlePattern(%q): %v", title, err)
			continue
		}
		if strings.ContainsAny(p.String(), "\r\n\u2028\u2029\u0085") {
			t.Errorf("the pattern for %q still has a raw line break: %q", title, p.String())
		}
		if !p.matches(title) {
			t.Errorf("exact pattern %q must match its own title %q", p, title)
		}
	}
	worst := strings.Repeat("\x01", 512)
	if _, err := newExactTitlePattern(worst); err != nil {
		t.Errorf("the exact pattern of a maximal all-control-char title must compile: %v", err)
	}
}

func TestNewWindowRuleIdentValidation(t *testing.T) {
	for _, bad := range []struct{ exe, class string }{
		{"a\n.exe", "C"},
		{"a.exe", "C\tD"},
		{strings.Repeat("a", maxRuleIdentRunes+1), "C"},
		{"a.exe", strings.Repeat("c", maxRuleIdentRunes+1)},
	} {
		if _, err := newWindowRule(bad.exe, bad.class, "*"); !errors.Is(err, errInvalidRule) {
			t.Errorf("newWindowRule(%q,%q): err=%v, want errInvalidRule", bad.exe, bad.class, err)
		}
	}
	if _, err := newWindowRule(strings.Repeat("a", maxRuleIdentRunes), strings.Repeat("c", maxRuleIdentRunes), "*"); err != nil {
		t.Errorf("idents of exactly the maximum length must be accepted: %v", err)
	}
}

/* ---- the rules file ---- */

func TestRulesFileHeaderParsesToNothing(t *testing.T) {
	rr := mustParseRules(t, rulesFileHeader)
	if len(rr.Rules) != 0 || len(rr.Problems) != 0 || len(rr.ReservedIDs) != 0 {
		t.Errorf("the header must be pure comments, got %+v", rr)
	}
}

func TestParseRulesFile(t *testing.T) {
	const text = "\ufeff# comment\r\n" +
		"[rule r1]\r\n" +
		"exe = notepad.exe\r\n" +
		"class = Notepad\r\n" +
		"title = * - Notepad$\r\n" +
		"auto = true\r\n" +
		"\r\n" +
		"[Rule R2]\r\n" +
		"EXE=calc.exe\r\n" +
		"class = CalcFrame\r\n" +
		"title = ^Calculator$\r\n" +
		"[rule bad1]\r\n" +
		"exe = x.exe\r\n" +
		"class = C\r\n" +
		"title = a^b\r\n" +
		"[rule r1]\r\n" + // duplicate id
		"exe = y.exe\r\n" +
		"[rule r4]\r\n" +
		"exe = z.exe\r\n" + // missing class and title
		"bogus = 1\r\n" +
		"[nonsense]\r\n" +
		"exe = q\r\n"
	rr := mustParseRules(t, text)
	if len(rr.Rules) != 2 {
		t.Fatalf("rules = %d, want 2: %+v", len(rr.Rules), rr.Rules)
	}
	r1, r2 := rr.Rules[0], rr.Rules[1]
	if r1.ID != "r1" || !r1.Auto || !r1.matches("NOTEPAD.EXE", "notepad", "x.txt - Notepad") {
		t.Errorf("rule 1 wrong: %+v", r1)
	}
	if r2.ID != "r2" || r2.Auto || !r2.matches("calc.exe", "CalcFrame", "calculator") {
		t.Errorf("rule 2 wrong: %+v", r2)
	}
	if len(rr.ReservedIDs) != 2 || rr.ReservedIDs[0] != "bad1" || rr.ReservedIDs[1] != "r4" {
		t.Errorf("reserved ids = %v", rr.ReservedIDs)
	}
	if len(rr.Problems) != 5 {
		t.Errorf("problems = %d, want 5: %v", len(rr.Problems), rr.Problems)
	}
	var sawPattern, sawDup bool
	for _, p := range rr.Problems {
		sawPattern = sawPattern || errors.Is(p, errBadPatternAnchor)
		sawDup = sawDup || errors.Is(p, errDuplicateRuleID)
	}
	if !sawPattern || !sawDup {
		t.Errorf("problems must wrap the specific causes: %v", rr.Problems)
	}
}

func TestParseRulesFileEdgeCases(t *testing.T) {
	rr := mustParseRules(t, "exe = a\n[rule r1]\nexe = a.exe\nclass = C\ntitle = *\nauto = maybe\nexe = b.exe\nnoequals\n")
	if len(rr.Rules) != 1 || rr.Rules[0].Exe != "b.exe" || rr.Rules[0].Auto {
		t.Fatalf("rules: %+v", rr.Rules)
	}
	// key outside a section, bad auto value, duplicated key, line without '='
	if len(rr.Problems) != 4 {
		t.Errorf("problems = %d, want 4: %v", len(rr.Problems), rr.Problems)
	}
	if empty := mustParseRules(t, ""); len(empty.Rules) != 0 || len(empty.Problems) != 0 {
		t.Errorf("empty file: %+v", empty)
	}
	if _, err := parseRulesFile(make([]byte, maxRulesFileBytes+1)); !errors.Is(err, errFileTooBig) {
		t.Errorf("oversized rules file: %v", err)
	}
	// Values keep an inner '=' and are trimmed.
	rr = mustParseRules(t, "[rule r1]\nexe=a.exe\nclass=C\ntitle =   ^a=b$  \n")
	if len(rr.Rules) != 1 || rr.Rules[0].Title.String() != "^a=b$" {
		t.Errorf("rules: %+v problems: %v", rr.Rules, rr.Problems)
	}
}

func TestParseRulesFileRuleLimit(t *testing.T) {
	var b strings.Builder
	for i := 0; i < maxRules+3; i++ {
		fmt.Fprintf(&b, "[rule x%d]\nexe = a.exe\nclass = C\ntitle = *\n", i)
	}
	rr := mustParseRules(t, b.String())
	if len(rr.Rules) != maxRules || len(rr.ReservedIDs) != 3 || len(rr.Problems) != 3 {
		t.Errorf("rules=%d reserved=%d problems=%d", len(rr.Rules), len(rr.ReservedIDs), len(rr.Problems))
	}
	if len(rr.Problems) > 0 && !errors.Is(rr.Problems[0], errRuleLimit) {
		t.Errorf("problem must wrap errRuleLimit: %v", rr.Problems[0])
	}
}

func TestAppendAndRemoveRuleSection(t *testing.T) {
	rule1, err := newWindowRule("notepad.exe", "Notepad", "^Untitled - Notepad$")
	if err != nil {
		t.Fatal(err)
	}
	sr1 := &storedRule{ID: "r1", Auto: true, windowRule: *rule1}

	data, err := appendRuleSection([]byte(rulesFileHeader), sr1, "* - Notepad$")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(data), rulesFileHeader) {
		t.Fatal("the existing content must be kept exactly")
	}
	rr := mustParseRules(t, string(data))
	if len(rr.Rules) != 1 || len(rr.Problems) != 0 || !rr.Rules[0].Auto || !rr.Rules[0].matches("notepad.exe", "Notepad", "untitled - notepad") {
		t.Fatalf("after append: %+v problems %v", rr.Rules, rr.Problems)
	}
	if !strings.Contains(string(data), "use instead:  title = * - Notepad$") {
		t.Error("the suggestion comment line is missing")
	}

	// The user adds a second section by hand, with a comment inside it; then the first one is removed.
	data = append(data, []byte("\n[rule r2]\n# note inside r2\nexe = calc.exe\nclass = C\ntitle = ^Calc$\n")...)
	out, found := removeRuleSection(data, "R1")
	if !found {
		t.Fatal("rule r1 must be found (case-insensitively)")
	}
	s := string(out)
	if strings.Contains(s, "\n[rule r1]") || strings.Contains(s, "Untitled - Notepad") {
		t.Errorf("r1 must be gone: %q", s)
	}
	if !strings.Contains(s, "winbollocks: window rules") || !strings.Contains(s, "# note inside r2") {
		t.Errorf("everything else must survive: %q", s)
	}
	if afterRemoval := mustParseRules(t, s); len(afterRemoval.Rules) != 1 || afterRemoval.Rules[0].ID != "r2" {
		t.Errorf("after removal: %+v", afterRemoval.Rules)
	}

	if same, found := removeRuleSection(data, "nope"); found || !bytes.Equal(same, data) {
		t.Error("removing a missing rule must change nothing")
	}
	// The last section can be removed too, and the file still ends with a newline.
	if out2, found := removeRuleSection(out, "r2"); !found || !strings.HasSuffix(string(out2), "\n") || strings.Contains(string(out2), "\n[rule ") {
		t.Errorf("removing the last section: found=%v %q", found, out2)
	}
}

func TestRuleSectionEditsKeepLineEndingsAndBOM(t *testing.T) {
	rule, err := newWindowRule("a.exe", "C", "*")
	if err != nil {
		t.Fatal(err)
	}
	sr := &storedRule{ID: "r2", windowRule: *rule}
	crlf := []byte("\xef\xbb\xbf# hi\r\n[rule r1]\r\nexe = a.exe\r\nclass = C\r\ntitle = *\r\n")
	out, err := appendRuleSection(crlf, sr, "")
	if err != nil {
		t.Fatal(err)
	}
	if s := string(out); strings.Count(s, "\n") != strings.Count(s, "\r\n") {
		t.Errorf("a CRLF file must stay CRLF: %q", s)
	}
	removed, found := removeRuleSection(out, "r2")
	if !found || !strings.HasPrefix(string(removed), "\xef\xbb\xbf") {
		t.Errorf("the BOM must survive: found=%v %q", found, removed)
	}
	if empty, err := appendRuleSection(nil, sr, ""); err != nil || !strings.HasPrefix(string(empty), "[rule r2]") {
		t.Errorf("appending to nothing: %q err=%v", empty, err)
	}
	if _, err := appendRuleSection(nil, nil, ""); !errors.Is(err, errInvalidRule) {
		t.Errorf("nil rule: %v", err)
	}
	bad := &storedRule{ID: "bad id", windowRule: *rule}
	if _, err := appendRuleSection(nil, bad, ""); !errors.Is(err, errInvalidRule) {
		t.Errorf("bad id: %v", err)
	}
	if _, err := appendRuleSection(nil, sr, "a\nb"); !errors.Is(err, errBadRulesFile) {
		t.Errorf("line break in a value: %v", err)
	}
}

func TestSuggestTitlePattern(t *testing.T) {
	tests := []struct {
		title string
		want  string
		ok    bool
	}{
		{"Untitled - Notepad", "* - Notepad$", true},
		{"a - b - Google Chrome", "* - Google Chrome$", true},
		{"x - a*b", `* - a\*b$`, true},
		{"Settings", "", false},
		{"a - ", "", false},
		{"foo -   ", "", false},
		{"", "", false},
	}
	for _, tt := range tests {
		got, ok := suggestTitlePattern(tt.title)
		if got != tt.want || ok != tt.ok {
			t.Errorf("suggestTitlePattern(%q) = %q,%v want %q,%v", tt.title, got, ok, tt.want, tt.ok)
		}
	}
}

func TestValidRuleID(t *testing.T) {
	for _, id := range []string{"r1", "R-2_x", strings.Repeat("a", maxRuleIDLen)} {
		if !validRuleID(id) {
			t.Errorf("%q must be valid", id)
		}
	}
	for _, id := range []string{"", "a b", "a!", "é", strings.Repeat("a", maxRuleIDLen+1)} {
		if validRuleID(id) {
			t.Errorf("%q must be invalid", id)
		}
	}
}

/* ---- the state file ---- */

func TestStateFileRoundTrip(t *testing.T) {
	rule, err := newWindowRule("a.exe", "C", "*")
	if err != nil {
		t.Fatal(err)
	}
	sr := &storedRule{ID: "r1", windowRule: *rule}
	for i := int32(0); i < 2; i++ {
		var s windowSlot
		if setErr := s.set("L1", windowPlacement{Rect: testRect(i*10, 0, i*10+500, 400), State: windowStateNormal}); setErr != nil {
			t.Fatal(setErr)
		}
		if setErr := s.set("L2", windowPlacement{Rect: testRect(-1500, 5, -900, 405), State: windowStateMaximized}); setErr != nil {
			t.Fatal(setErr)
		}
		sr.Slots = append(sr.Slots, s)
	}
	empty := &storedRule{ID: "r2", windowRule: *rule}

	data, err := marshalStateFile([]*storedRule{sr, empty, nil})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"version": 1`) || strings.Contains(string(data), `"r2"`) {
		t.Errorf("unexpected file: %s", data)
	}
	res, err := parseStateFile(data)
	if err != nil || len(res.Problems) != 0 {
		t.Fatalf("parse: err=%v problems=%v", err, res.Problems)
	}
	if !reflect.DeepEqual(res.Slots["r1"], sr.Slots) || len(res.Slots) != 1 {
		t.Errorf("round trip changed the slots:\n got %+v\nwant %+v", res.Slots, sr.Slots)
	}
}

func TestParseStateFileProblems(t *testing.T) {
	const js = `{
 "version": 1,
 "rules": {
  "R1": {"slots": [
    {"layouts": [
      {"layout": "L", "left": 0, "top": 0, "right": 100, "bottom": 100, "state": "Maximized"},
      {"layout": "L2", "left": 0, "top": 0, "right": 0, "bottom": 100, "state": "normal"},
      {"layout": "", "left": 0, "top": 0, "right": 100, "bottom": 100, "state": "normal"},
      {"layout": "L3", "left": 0, "top": 0, "right": 100, "bottom": 100, "state": "weird"}
    ]},
    {"layouts": []}
  ]},
  "bad id!": {"slots": []}
 }
}`
	res, err := parseStateFile([]byte(js))
	if err != nil {
		t.Fatal(err)
	}
	slots := res.Slots["r1"]
	if len(slots) != 1 || len(slots[0].Entries) != 1 || slots[0].Entries[0].Layout != "L" || slots[0].Entries[0].Placement.State != windowStateMaximized {
		t.Errorf("good data must survive: %+v", res.Slots)
	}
	if len(res.Problems) != 5 {
		t.Errorf("problems = %d, want 5: %v", len(res.Problems), res.Problems)
	}

	if _, err := parseStateFile([]byte(`{"version": 2}`)); !errors.Is(err, errStateVersion) {
		t.Errorf("version 2: %v", err)
	}
	if _, err := parseStateFile([]byte(`not json`)); !errors.Is(err, errBadStateFile) {
		t.Errorf("garbage: %v", err)
	}
	if res, err := parseStateFile([]byte("  \n")); err != nil || len(res.Slots) != 0 {
		t.Errorf("blank file is a first run: %+v err=%v", res, err)
	}
	if res, err := parseStateFile(nil); err != nil || len(res.Slots) != 0 {
		t.Errorf("no file is a first run: %+v err=%v", res, err)
	}
	if _, err := parseStateFile(make([]byte, maxStateFileBytes+1)); !errors.Is(err, errFileTooBig) {
		t.Errorf("oversized state file: %v", err)
	}
}

func TestParseStateFileLimits(t *testing.T) {
	var b strings.Builder
	b.WriteString(`{"version":1,"rules":{"r1":{"slots":[`)
	for i := 0; i < maxSlotsPerRule+2; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(`{"layouts":[{"layout":"L","left":0,"top":0,"right":10,"bottom":10,"state":"normal"}]}`)
	}
	b.WriteString(`]}}}`)
	res, err := parseStateFile([]byte(b.String()))
	if err != nil || len(res.Slots["r1"]) != maxSlotsPerRule || len(res.Problems) != 1 || !errors.Is(res.Problems[0], errTooManySlots) {
		t.Errorf("err=%v slots=%d problems=%v", err, len(res.Slots["r1"]), res.Problems)
	}
}

/* ---- the store ---- */

func TestNewWindowMemoryStoreMergesState(t *testing.T) {
	rr := mustParseRules(t, "[rule r1]\nexe = a.exe\nclass = C\ntitle = *\n[rule r2]\nexe = b.exe\nclass = C\ntitle = *\n")
	var slot windowSlot
	if err := slot.set("L", testPlace); err != nil {
		t.Fatal(err)
	}
	st := stateFileResult{Slots: map[string][]windowSlot{"r1": {slot}, "ghost": {slot}}}
	store, problems := newWindowMemoryStore(rr, st)
	if r, s := store.counts(); r != 2 || s != 1 {
		t.Errorf("counts = %d rules, %d slots", r, s)
	}
	if len(problems) != 1 || !errors.Is(problems[0], errUnknownRule) {
		t.Errorf("a slot for a missing rule must be reported: %v", problems)
	}
	// The store owns its copy of the slots.
	if err := store.ruleByID("r1").Slots[0].set("L", windowPlacement{Rect: testRect(5, 5, 50, 50)}); err != nil {
		t.Fatal(err)
	}
	if st.Slots["r1"][0].Entries[0].Placement.Rect.Left != 100 {
		t.Error("the store must not share slot memory with the parse result")
	}
}

func TestToggleWindowLifecycle(t *testing.T) {
	st := &windowMemoryStore{}
	who := testNotepadIdentity("Untitled - Notepad")

	res, err := st.toggleWindow(who, nil, "L", testPlace, false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != toggleCreatedRule || !res.RuleCreated || res.RuleRemoved || res.Rule.ID != "r1" || !res.Rule.Auto || res.Slot != 0 || res.SlotCount != 1 {
		t.Fatalf("create: %+v", res)
	}
	if !res.Rule.matches(who.Exe, who.Class, who.Title) || res.Rule.matches(who.Exe, who.Class, who.Title+"2") {
		t.Error("the new rule must match exactly the window's title")
	}

	if _, dupErr := st.toggleWindow(who, nil, "L", testPlace, false); !errors.Is(dupErr, errDupTrackingOff) {
		t.Fatalf("a second identical window with dup tracking off: %v", dupErr)
	}
	if r, s := st.counts(); r != 1 || s != 1 {
		t.Fatalf("a failed toggle must not change the store: %d rules %d slots", r, s)
	}

	res, err = st.toggleWindow(who, nil, "L", testPlace, true)
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != toggleAddedSlot || res.RuleCreated || res.Slot != 1 || res.SlotCount != 2 {
		t.Fatalf("add: %+v", res)
	}

	res, err = st.toggleWindow(who, &slotRef{RuleID: "r1", Slot: 0}, "L", testPlace, true)
	if err != nil || res.Outcome != toggleRemovedSlot || res.RuleRemoved || res.SlotCount != 1 || res.Slot != 0 {
		t.Fatalf("remove first: %+v err=%v", res, err)
	}
	res, err = st.toggleWindow(who, &slotRef{RuleID: "r1", Slot: 0}, "L", testPlace, true)
	if err != nil || !res.RuleRemoved || res.SlotCount != 0 {
		t.Fatalf("remove last: %+v err=%v", res, err)
	}
	if r, _ := st.counts(); r != 0 {
		t.Errorf("the auto rule must be gone with its last slot, %d left", r)
	}
	if st.ruleByID("r1") != nil {
		t.Error("ruleByID must not find the removed rule")
	}
}

func TestToggleWindowHandWrittenRule(t *testing.T) {
	rr := mustParseRules(t, "[rule r1]\nexe = notepad.exe\nclass = Notepad\ntitle = * - Notepad$\n")
	st, _ := newWindowMemoryStore(rr, stateFileResult{})

	res, err := st.toggleWindow(testNotepadIdentity("a.txt - Notepad"), nil, "L", testPlace, false)
	if err != nil || res.Outcome != toggleAddedSlot || res.RuleCreated || res.Rule.ID != "r1" {
		t.Fatalf("a hand-written rule must get the slot, not a new rule: %+v err=%v", res, err)
	}
	if r, s := st.counts(); r != 1 || s != 1 {
		t.Errorf("counts %d/%d", r, s)
	}
	res, err = st.toggleWindow(testNotepadIdentity("a.txt - Notepad"), &slotRef{RuleID: "r1", Slot: 0}, "L", testPlace, false)
	if err != nil || res.RuleRemoved || st.ruleByID("r1") == nil {
		t.Errorf("a hand-written rule must survive losing its last slot: %+v err=%v", res, err)
	}
}

func TestToggleWindowErrors(t *testing.T) {
	var nilStore *windowMemoryStore
	if _, err := nilStore.toggleWindow(testNotepadIdentity("x"), nil, "L", testPlace, true); !errors.Is(err, errNilStore) {
		t.Errorf("nil store: %v", err)
	}
	st := &windowMemoryStore{}
	if _, err := st.toggleWindow(windowIdentity{Exe: "", Class: "C", Title: "x"}, nil, "L", testPlace, true); !errors.Is(err, errInvalidRule) {
		t.Errorf("empty exe: %v", err)
	}
	if _, err := st.toggleWindow(testNotepadIdentity("x"), nil, "", testPlace, true); !errors.Is(err, errEmptyLayout) {
		t.Errorf("empty layout: %v", err)
	}
	if _, err := st.toggleWindow(testNotepadIdentity("x"), nil, "L", windowPlacement{}, true); !errors.Is(err, errInvalidRect) {
		t.Errorf("empty placement: %v", err)
	}
	if r, _ := st.counts(); r != 0 {
		t.Errorf("failed registrations must not leave a rule behind, %d rules", r)
	}
	if _, err := st.toggleWindow(testNotepadIdentity("x"), &slotRef{RuleID: "zzz"}, "L", testPlace, true); !errors.Is(err, errUnknownRule) {
		t.Errorf("unknown rule: %v", err)
	}
	if _, err := st.toggleWindow(testNotepadIdentity("x"), nil, "L", testPlace, true); err != nil {
		t.Fatal(err)
	}
	if _, err := st.toggleWindow(testNotepadIdentity("x"), &slotRef{RuleID: "r1", Slot: 5}, "L", testPlace, true); !errors.Is(err, errBadSlotIndex) {
		t.Errorf("bad slot: %v", err)
	}
	if r, s := st.counts(); r != 1 || s != 1 {
		t.Errorf("failed removals must not change anything: %d/%d", r, s)
	}
}

func TestToggleWindowRuleLimit(t *testing.T) {
	st := &windowMemoryStore{}
	for i := 0; i < maxRules; i++ {
		who := windowIdentity{Exe: "a.exe", Class: "C" + strconv.Itoa(i), Title: "t"}
		if _, err := st.toggleWindow(who, nil, "L", testPlace, true); err != nil {
			t.Fatalf("rule %d: %v", i, err)
		}
	}
	if _, err := st.toggleWindow(windowIdentity{Exe: "a.exe", Class: "Other", Title: "t"}, nil, "L", testPlace, true); !errors.Is(err, errRuleLimit) {
		t.Errorf("over the rule limit: %v", err)
	}
	// An existing rule can still get slots.
	if _, err := st.toggleWindow(windowIdentity{Exe: "a.exe", Class: "C0", Title: "t"}, nil, "L", testPlace, true); err != nil {
		t.Errorf("adding a slot to an existing rule at the rule limit: %v", err)
	}
}

func TestMatchRuleFirstWins(t *testing.T) {
	rr := mustParseRules(t, "[rule b]\nexe = a.exe\nclass = C\ntitle = *\n[rule a]\nexe = a.exe\nclass = C\ntitle = ^x$\n")
	st, _ := newWindowMemoryStore(rr, stateFileResult{})
	if got := st.matchRule(windowIdentity{Exe: "a.exe", Class: "c", Title: "x"}); got == nil || got.ID != "b" {
		t.Errorf("file order decides, got %+v", got)
	}
	if st.matchRule(windowIdentity{Exe: "other.exe", Class: "C", Title: "x"}) != nil {
		t.Error("no rule covers another exe")
	}
	var nilStore *windowMemoryStore
	if nilStore.matchRule(windowIdentity{}) != nil || nilStore.ruleByID("a") != nil {
		t.Error("a nil store matches nothing")
	}
}

func TestNextRuleID(t *testing.T) {
	st := &windowMemoryStore{
		rules:       []*storedRule{{ID: "r1"}, {ID: "r7"}, {ID: "custom"}, {ID: "r99999999999999"}},
		reservedIDs: map[string]struct{}{"r9": {}},
	}
	got, err := st.nextRuleID()
	if err != nil || got != "r10" {
		t.Errorf("nextRuleID = %q err=%v, want r10", got, err)
	}
	if got, err := (&windowMemoryStore{}).nextRuleID(); err != nil || got != "r1" {
		t.Errorf("empty store: %q err=%v", got, err)
	}
}

func TestClassNamesAndClone(t *testing.T) {
	rr := mustParseRules(t, "[rule r1]\nexe = a.exe\nclass = NotePad\ntitle = *\n")
	st, _ := newWindowMemoryStore(rr, stateFileResult{})
	if _, ok := st.classNames()["notepad"]; !ok || len(st.classNames()) != 1 {
		t.Errorf("classNames = %v", st.classNames())
	}
	var nilStore *windowMemoryStore
	if len(nilStore.classNames()) != 0 {
		t.Error("nil store has no classes")
	}

	if _, err := st.toggleWindow(windowIdentity{Exe: "a.exe", Class: "NotePad", Title: "x"}, nil, "L", testPlace, true); err != nil {
		t.Fatal(err)
	}
	c := st.clone()
	if err := c.ruleByID("r1").Slots[0].set("L", windowPlacement{Rect: testRect(1, 1, 50, 50)}); err != nil {
		t.Fatal(err)
	}
	c.removeRuleByID("r1")
	if r, s := st.counts(); r != 1 || s != 1 || st.ruleByID("r1").Slots[0].Entries[0].Placement.Rect.Left != 100 {
		t.Error("changing the clone must not change the original")
	}
	if nilStore.clone() != nil {
		t.Error("clone of nil must be nil")
	}
	if _, err := nilStore.marshalState(); !errors.Is(err, errNilStore) {
		t.Errorf("marshalState of nil: %v", err)
	}
}

func TestControlCharTitleSurvivesTheRulesFile(t *testing.T) {
	st := &windowMemoryStore{}
	who := testNotepadIdentity("a\nb - Notepad")
	res, err := st.toggleWindow(who, nil, "L", testPlace, true)
	if err != nil {
		t.Fatal(err)
	}
	sugg, _ := suggestTitlePattern(who.Title)
	data, err := appendRuleSection([]byte(rulesFileHeader), res.Rule, sugg)
	if err != nil {
		t.Fatal(err)
	}
	rr := mustParseRules(t, string(data))
	if len(rr.Rules) != 1 || len(rr.Problems) != 0 || !rr.Rules[0].matches(who.Exe, who.Class, who.Title) {
		t.Errorf("a title with a newline must round-trip through the rules file: %+v problems %v", rr.Rules, rr.Problems)
	}
}

func TestToggleOutcomeString(t *testing.T) {
	if toggleCreatedRule.String() != "created rule" || toggleAddedSlot.String() != "added slot" || toggleRemovedSlot.String() != "removed slot" {
		t.Error("unexpected String() of a valid outcome")
	}
	if got := toggleOutcome(9).String(); got != "invalid(9)" {
		t.Errorf("got %q", got)
	}
}

func TestRejectedSectionKeepsItsSlots(t *testing.T) {
	var slot windowSlot
	if err := slot.set("L", testPlace); err != nil {
		t.Fatal(err)
	}
	broken := mustParseRules(t, "[rule r1]\nexe = a.exe\nclass = C\ntitle = a^b\n")
	if len(broken.Rules) != 0 || len(broken.ReservedIDs) != 1 {
		t.Fatalf("the section must be rejected and its id reserved: %+v", broken)
	}
	st, problems := newWindowMemoryStore(broken, stateFileResult{Slots: map[string][]windowSlot{"r1": {slot}}})
	if len(problems) != 0 {
		t.Errorf("slots of a rejected section are kept, not reported as dropped: %v", problems)
	}
	if r, s := st.counts(); r != 0 || s != 0 {
		t.Errorf("counts = %d/%d", r, s)
	}

	data, err := st.marshalState()
	if err != nil {
		t.Fatal(err)
	}
	res, err := parseStateFile(data)
	if err != nil || !reflect.DeepEqual(res.Slots["r1"], []windowSlot{slot}) {
		t.Errorf("the orphan must be written back: %+v err=%v", res.Slots, err)
	}
	if !reflect.DeepEqual(st.clone().slotsByID(), st.slotsByID()) || len(st.slotsByID()["r1"]) != 1 {
		t.Error("clone and slotsByID must both carry the orphans")
	}

	// Fixing the section hands the slots back to the rule.
	fixed := mustParseRules(t, "[rule r1]\nexe = a.exe\nclass = C\ntitle = *\n")
	st2, problems := newWindowMemoryStore(fixed, stateFileResult{Slots: st.slotsByID()})
	if len(problems) != 0 || st2.ruleByID("r1") == nil || len(st2.ruleByID("r1").Slots) != 1 {
		t.Errorf("fixed rule: problems=%v", problems)
	}
	if len(st2.orphanSlots) != 0 {
		t.Errorf("no orphans must remain once the rule is valid: %+v", st2.orphanSlots)
	}

	// A rule that is simply gone from the file is still dropped, with a report.
	_, problems = newWindowMemoryStore(rulesFileResult{}, stateFileResult{Slots: st.slotsByID()})
	if len(problems) != 1 || !errors.Is(problems[0], errUnknownRule) {
		t.Errorf("a deleted rule's slots must be reported as dropped: %v", problems)
	}
}
