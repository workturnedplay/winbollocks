//go:build windows && amd64

// Copyright 2026 workturnedplay
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/workturnedplay/wincoe"
)

// Window position memory, part 2: the PURE persistence layer (no file IO, no Win32, no logf).
//
// Two files, so that the one a human edits is never rewritten behind their back:
//   - the RULES file (human-edited, INI-like): which windows are covered. We only ever append a new section
//     or cut an existing one out as TEXT (appendRuleSection/removeRuleSection), so everything else in it,
//     comments and the user's own edits included, survives untouched.
//   - the STATE file (machine-written, JSON): the remembered placements (slots), keyed by the rule id, so that
//     editing a rule's pattern never loses its remembered positions.

var (
	errFileTooBig      = errors.New("file is too big")
	errRuleLimit       = errors.New("too many window rules")
	errUnknownRule     = errors.New("no such window rule")
	errDuplicateRuleID = errors.New("duplicate rule id")
	errNilStore        = errors.New("nil window memory store")
	errNoRuleID        = errors.New("no free rule id")
	errStateVersion    = errors.New("unsupported state file version")
	errBadStateFile    = errors.New("unreadable state file")
	errBadRulesFile    = errors.New("bad rules file content")
)

const (
	maxRulesFileBytes = 1 << 20
	maxStateFileBytes = 4 << 20

	// maxRules bounds how many rules are loaded (and created).
	maxRules = 256

	maxRuleIDLen = 32

	stateFileVersion = 1
)

var utf8BOM = []byte{0xEF, 0xBB, 0xBF}

/* ---------------- Rule ids ---------------- */

// validRuleID: 1..maxRuleIDLen of letters, digits, '_' and '-'. Ids are compared lower-cased.
func validRuleID(id string) bool {
	if id == "" || len(id) > maxRuleIDLen {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '_', c == '-':
		default:
			return false
		}
	}
	return true
}

// storedRule is a rule as loaded from the rules file: a windowRule plus the id that links it to its remembered
// slots in the state file.
type storedRule struct {
	ID string
	// Auto: winbollocks created this rule when the user registered a window, and removes it again when its
	// last slot is un-registered. A hand-written rule (or one whose "auto" line the user deleted) is kept.
	Auto bool
	windowRule
}

func cloneStoredRule(r *storedRule) *storedRule {
	if r == nil {
		return nil
	}
	c := *r
	c.Slots = cloneSlots(r.Slots)
	return &c
}

/* ---------------- The rules file ---------------- */

// rulesFileHeader is written when the rules file is created. It is also the documentation of the file, since
// the user is not going to read a README.
const rulesFileHeader = `# winbollocks: window rules for remembering window position+size
#
# Windows you register (hold winkey+LMB on a window, then press RMB) get a section here. A section says which
# windows it covers; where they were put (position, size, maximized/minimized) is remembered by winbollocks in
# its own state file, not here. This file is re-read automatically whenever it changes, so just save it.
#
# [rule r1]              the id (r1) only links the section to the remembered positions: don't change it
# exe = notepad.exe      program file name of the window's process (not case sensitive)
# class = Notepad        the window's class name (not case sensitive)
# title = * - Notepad    pattern the whole window title must match (not case sensitive), written with:
#                          *    any characters, including none
#                          ?    exactly one character
#                          \    makes the next one of \ * ? ^ $ literal; \n \r \t and \uXXXX (4 hex digits)
#                               stand for a newline, a carriage return, a tab and that character
#                          Everything else stands for itself, and the pattern must match the title from its
#                          first to its last character: "Notepad" only matches a window titled exactly
#                          Notepad, "*Notepad*" matches any title containing it.
#                          A ^ at the very start and a $ at the very end are allowed and change nothing.
#                          Spaces around the whole value are ignored; to match a leading or trailing space,
#                          write the pattern between a ^ and a $.
# auto = true            winbollocks created this rule, and removes it again when its last remembered window is
#                        un-registered. Delete this line to keep the rule even then.
#
# Several remembered windows can share one rule (they are told apart by their slot number, shown when you
# register one). Lines starting with # or ; are comments; comments after a value on the same line are NOT
# supported. A broken section is ignored (and reported by winbollocks), the other sections keep working.
`

type ruleSection struct {
	id   string
	line int
	vals map[string]string // lower-cased key -> value
}

// rulesFileResult is what parseRulesFile found. Rules have no slots yet (see newWindowMemoryStore).
type rulesFileResult struct {
	Rules []*storedRule // the valid rules, in file order
	// ReservedIDs are the ids of sections that were present but rejected: never reused for new rules, so a
	// section the user is still fixing doesn't get its remembered positions handed to a different rule.
	ReservedIDs []string
	Problems    []error // everything that was ignored, each saying where and why
}

// parseRuleHeaderLine looks at an already trimmed line: isHeader if it starts a section at all, and
// wellFormed (with the lower-cased id) if it is a valid "[rule <id>]".
func parseRuleHeaderLine(line string) (id string, isHeader, wellFormed bool) {
	if !strings.HasPrefix(line, "[") {
		return "", false, false
	}
	inner, ok := strings.CutSuffix(line[1:], "]")
	if !ok {
		return "", true, false
	}
	kind, rest, found := strings.Cut(strings.TrimSpace(inner), " ")
	rest = strings.TrimSpace(rest)
	if !found || !strings.EqualFold(kind, "rule") || !validRuleID(rest) {
		return "", true, false
	}
	return strings.ToLower(rest), true, true
}

func ruleFromSection(s *ruleSection) (*storedRule, error) {
	var missing []string
	for _, k := range [...]string{"exe", "class", "title"} {
		if _, ok := s.vals[k]; !ok {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("missing %s: %w", strings.Join(missing, ", "), errInvalidRule)
	}
	r, err := newWindowRule(s.vals["exe"], s.vals["class"], s.vals["title"])
	if err != nil {
		return nil, fmt.Errorf("ruleFromSection: %w", err)
	}
	return &storedRule{ID: s.id, windowRule: *r}, nil
}

// parseRulesFile parses the rules file. Anything wrong in it is reported in Problems and skipped, never fatal;
// only a file over maxRulesFileBytes is refused outright.
func parseRulesFile(data []byte) (rulesFileResult, error) {
	var res rulesFileResult
	if len(data) > maxRulesFileBytes {
		return res, fmt.Errorf("parseRulesFile: %d bytes, the limit is %d: %w", len(data), maxRulesFileBytes, errFileTooBig)
	}

	addProblem := func(lineNum int, cause error) {
		res.Problems = append(res.Problems, fmt.Errorf("rules file, line %d: %w", lineNum, cause))
	}
	seen := make(map[string]bool)
	var cur *ruleSection
	skipping := false // inside a section that was rejected: its lines are ignored without more complaints

	flush := func() {
		sec := cur
		cur = nil
		if sec == nil {
			return
		}
		sr, buildErr := ruleFromSection(sec)
		if buildErr == nil && len(res.Rules) >= maxRules {
			buildErr = fmt.Errorf("the limit is %d rules: %w", maxRules, errRuleLimit)
		}
		if buildErr != nil {
			addProblem(sec.line, fmt.Errorf("rule %q ignored: %w", sec.id, buildErr))
			res.ReservedIDs = append(res.ReservedIDs, sec.id)
			return
		}
		if autoText, has := sec.vals["auto"]; has {
			auto, autoErr := strconv.ParseBool(autoText)
			if autoErr != nil {
				addProblem(sec.line, fmt.Errorf("rule %q: auto = %q is not true or false, treating it as false: %w: %w", sec.id, autoText, errBadRulesFile, autoErr))
			}
			sr.Auto = auto
		}
		res.Rules = append(res.Rules, sr)
	}

	for i, raw := range splitSettingsLines(data) {
		lineNum := i + 1
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if id, isHeader, wellFormed := parseRuleHeaderLine(line); isHeader {
			flush()
			switch {
			case !wellFormed:
				skipping = true
				addProblem(lineNum, fmt.Errorf("section header %q must look like [rule r1]: %w", line, errBadRulesFile))
			case seen[id]:
				skipping = true
				addProblem(lineNum, fmt.Errorf("[rule %s]: %w", id, errDuplicateRuleID))
			default:
				skipping = false
				seen[id] = true
				cur = &ruleSection{id: id, line: lineNum, vals: make(map[string]string, 4)}
			}
			continue
		}
		if cur == nil {
			if !skipping {
				addProblem(lineNum, fmt.Errorf("%q is outside any [rule ...] section: %w", line, errBadRulesFile))
			}
			continue
		}
		key, val, found := strings.Cut(line, "=")
		if !found {
			addProblem(lineNum, fmt.Errorf("%q has no '=': %w", line, errBadRulesFile))
			continue
		}
		key = strings.ToLower(strings.TrimSpace(key))
		val = strings.TrimSpace(val)
		switch key {
		case "exe", "class", "title", "auto":
			if _, dup := cur.vals[key]; dup {
				addProblem(lineNum, fmt.Errorf("%q is given twice in rule %q, the last one is used: %w", key, cur.id, errBadRulesFile))
			}
			cur.vals[key] = val
		default:
			addProblem(lineNum, fmt.Errorf("unknown setting %q in rule %q: %w", key, cur.id, errBadRulesFile))
		}
	}
	flush()
	return res, nil
}

// joinLines is the inverse of splitSettingsLines (lines still carry their '\r'): the file always ends with a newline.
func joinLines(lines []string, withBOM bool) []byte {
	var b bytes.Buffer
	if withBOM {
		b.Write(utf8BOM)
	}
	b.WriteString(strings.Join(lines, "\n"))
	out := b.Bytes()
	if len(out) > 0 && out[len(out)-1] != '\n' {
		out = append(out, '\n')
	}
	return out
}

// removeRuleSection cuts the section of rule id (header line up to, not including, the next section header, so
// comments inside the section go with it) out of the rules file text and leaves everything else byte-for-byte
// as it was. found is false (and data returned as is) if there's no such section.
func removeRuleSection(data []byte, id string) (out []byte, found bool) {
	id = strings.ToLower(id)
	lines := splitSettingsLines(data)
	withBOM := bytes.HasPrefix(data, utf8BOM)
	start := -1
	for i, raw := range lines {
		hid, isHeader, wellFormed := parseRuleHeaderLine(strings.TrimSpace(raw))
		if start < 0 {
			if isHeader && wellFormed && hid == id {
				start = i
			}
			continue
		}
		if isHeader {
			return joinLines(slices.Delete(slices.Clone(lines), start, i), withBOM), true
		}
	}
	if start < 0 {
		return data, false
	}
	return joinLines(lines[:start], withBOM), true
}

// appendRuleSection appends the section of sr to the rules file text (using the file's own line ending), leaving
// everything already there untouched. If titleSuggestion isn't empty it's added as a comment line, a hint for
// users who want to generalize the exact title the rule was created with.
func appendRuleSection(data []byte, sr *storedRule, titleSuggestion string) ([]byte, error) {
	if sr == nil || !validRuleID(sr.ID) {
		return nil, fmt.Errorf("appendRuleSection: %w", errInvalidRule)
	}
	for _, v := range [...]string{sr.Exe, sr.Class, sr.Title.String(), titleSuggestion} {
		if strings.ContainsAny(v, "\r\n") {
			return nil, fmt.Errorf("appendRuleSection: rule %q has a line break in a value: %w", sr.ID, errBadRulesFile)
		}
	}
	eol := "\n"
	if bytes.Contains(data, []byte("\r\n")) {
		eol = "\r\n"
	}
	var b strings.Builder
	b.Write(data)
	if len(data) > 0 {
		if !bytes.HasSuffix(data, []byte("\n")) {
			b.WriteString(eol)
		}
		b.WriteString(eol) // a blank line between sections
	}
	line := func(format string, args ...any) {
		fmt.Fprintf(&b, format, args...)
		b.WriteString(eol)
	}
	line("[rule %s]", sr.ID)
	line("exe = %s", sr.Exe)
	line("class = %s", sr.Class)
	line("title = %s", sr.Title.String())
	if titleSuggestion != "" {
		line("# to match any title ending the same way, use instead:  title = %s", titleSuggestion)
	}
	if sr.Auto {
		line("auto = true")
	}
	if b.Len() > maxRulesFileBytes {
		return nil, fmt.Errorf("appendRuleSection: the rules file would be %d bytes, the limit is %d: %w", b.Len(), maxRulesFileBytes, errFileTooBig)
	}
	return []byte(b.String()), nil
}

// suggestTitlePattern proposes a generalization for titles of the common "<document> - <app name>" form:
// "Untitled - Notepad" -> "* - Notepad". ok is false for titles without such a suffix.
func suggestTitlePattern(title string) (pattern string, ok bool) {
	idx := strings.LastIndex(title, " - ")
	if idx < 0 {
		return "", false
	}
	suffix := title[idx:]
	if strings.TrimSpace(suffix[len(" - "):]) == "" {
		return "", false
	}
	p := "*" + escapeTitleLiteral(suffix)
	if _, err := parseTitlePattern(p); err != nil {
		return "", false
	}
	return p, true
}

/* ---------------- The state file ---------------- */

type stateFileJSON struct {
	Version int                      `json:"version"`
	Rules   map[string]ruleStateJSON `json:"rules"`
}

type ruleStateJSON struct {
	Slots []slotStateJSON `json:"slots"`
}

type slotStateJSON struct {
	Layouts []layoutEntryJSON `json:"layouts"` // most recently updated first
}

type layoutEntryJSON struct {
	Layout string `json:"layout"`
	Left   int32  `json:"left"`
	Top    int32  `json:"top"`
	Right  int32  `json:"right"`
	Bottom int32  `json:"bottom"`
	State  string `json:"state"`

	// Owner is only there for a window that had a usable owner (a dialog), see ownerOffset.
	Owner *ownerStateJSON `json:"owner,omitempty"`
}

func parseWindowShowState(s string) (windowShowState, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "normal":
		return windowStateNormal, nil
	case "maximized":
		return windowStateMaximized, nil
	case "minimized":
		return windowStateMinimized, nil
	default:
		return windowStateNormal, fmt.Errorf("parseWindowShowState(%q): %w", s, errInvalidState)
	}
}

// stateFileResult is what parseStateFile found.
type stateFileResult struct {
	Slots    map[string][]windowSlot // by (lower-cased) rule id
	Problems []error                 // entries that were dropped, each saying why
}

// slotsFromJSON converts one rule's remembered slots, dropping (and reporting) whatever is invalid.
func slotsFromJSON(id string, rs ruleStateJSON) ([]windowSlot, []error) {
	var problems []error
	jslots := rs.Slots
	if len(jslots) > maxSlotsPerRule {
		problems = append(problems, fmt.Errorf("state file, rule %q: %d slots, keeping the first %d: %w", id, len(jslots), maxSlotsPerRule, errTooManySlots))
		jslots = jslots[:maxSlotsPerRule]
	}
	slots := make([]windowSlot, 0, len(jslots))
	for si, js := range jslots {
		entries := js.Layouts
		if len(entries) > maxLayoutsPerSlot {
			problems = append(problems, fmt.Errorf("state file, rule %q, slot %d: %d layouts, keeping the first %d: %w", id, si, len(entries), maxLayoutsPerSlot, errBadStateFile))
			entries = entries[:maxLayoutsPerSlot]
		}
		var slot windowSlot
		// The file lists the most recently updated entry first, and set() puts each new entry in front, so
		// feeding them last to first rebuilds the same order (and lets the more recent of two entries of one
		// layout win).
		for ei := len(entries) - 1; ei >= 0; ei-- {
			e := entries[ei]
			state, stateErr := parseWindowShowState(e.State)
			if stateErr != nil {
				problems = append(problems, fmt.Errorf("state file, rule %q, slot %d, layout %q: %w", id, si, e.Layout, stateErr))
				continue
			}
			p := windowPlacement{Rect: wincoe.RECT{Left: e.Left, Top: e.Top, Right: e.Right, Bottom: e.Bottom}, State: state, Owner: ownerFromJSON(e.Owner)}
			if setErr := slot.set(layoutKey(e.Layout), p); setErr != nil {
				problems = append(problems, fmt.Errorf("state file, rule %q, slot %d: %w", id, si, setErr))
			}
		}
		if len(slot.Entries) == 0 {
			problems = append(problems, fmt.Errorf("state file, rule %q, slot %d: no usable entry, slot dropped: %w", id, si, errNoPlacement))
			continue
		}
		slots = append(slots, slot)
	}
	return slots, problems
}

// parseStateFile parses the state file. Invalid entries are dropped and reported in Problems; a file that can't be
// read at all, or is of another version, is an error (the caller must then not overwrite it blindly). Empty data
// is a first run: no slots, no error.
func parseStateFile(data []byte) (stateFileResult, error) {
	res := stateFileResult{Slots: make(map[string][]windowSlot)}
	if len(data) > maxStateFileBytes {
		return res, fmt.Errorf("parseStateFile: %d bytes, the limit is %d: %w", len(data), maxStateFileBytes, errFileTooBig)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return res, nil
	}
	var f stateFileJSON
	if err := json.Unmarshal(data, &f); err != nil {
		return res, fmt.Errorf("parseStateFile: %w: %w", errBadStateFile, err)
	}
	if f.Version != stateFileVersion {
		return res, fmt.Errorf("parseStateFile: version %d, this build reads version %d: %w", f.Version, stateFileVersion, errStateVersion)
	}
	for _, rawID := range slices.Sorted(maps.Keys(f.Rules)) {
		id := strings.ToLower(rawID)
		if !validRuleID(id) {
			res.Problems = append(res.Problems, fmt.Errorf("state file: %q is not a valid rule id, its entries are dropped: %w", rawID, errBadStateFile))
			continue
		}
		if _, dup := res.Slots[id]; dup {
			res.Problems = append(res.Problems, fmt.Errorf("state file: rule id %q appears twice, the later one is dropped: %w", id, errDuplicateRuleID))
			continue
		}
		slots, problems := slotsFromJSON(id, f.Rules[rawID])
		res.Problems = append(res.Problems, problems...)
		if len(slots) > 0 {
			res.Slots[id] = slots
		}
	}
	return res, nil
}

// ruleStateFromSlots is the JSON form of one rule's slots.
func ruleStateFromSlots(slots []windowSlot) ruleStateJSON {
	rs := ruleStateJSON{Slots: make([]slotStateJSON, 0, len(slots))}
	for si := range slots {
		entries := slots[si].Entries
		js := slotStateJSON{Layouts: make([]layoutEntryJSON, 0, len(entries))}
		for _, e := range entries {
			js.Layouts = append(js.Layouts, layoutEntryJSON{
				Layout: string(e.Layout),
				Left:   e.Placement.Rect.Left,
				Top:    e.Placement.Rect.Top,
				Right:  e.Placement.Rect.Right,
				Bottom: e.Placement.Rect.Bottom,
				State:  e.Placement.State.String(),
				Owner:  ownerToJSON(e.Placement.Owner),
			})
		}
		rs.Slots = append(rs.Slots, js)
	}
	return rs
}

// marshalStateFile serializes the slots of rules (rules without slots are omitted).
func marshalStateFile(rules []*storedRule) ([]byte, error) {
	return marshalStateFileWithOrphans(rules, nil)
}

// marshalStateFileWithOrphans is marshalStateFile plus the slots of rules whose section is currently rejected
// (see windowMemoryStore.orphanSlots); an orphan id that is also a rule's is skipped, the rule wins.
func marshalStateFileWithOrphans(rules []*storedRule, orphans map[string][]windowSlot) ([]byte, error) {
	f := stateFileJSON{Version: stateFileVersion, Rules: make(map[string]ruleStateJSON, len(rules)+len(orphans))}
	for _, r := range rules {
		if r == nil || len(r.Slots) == 0 {
			continue
		}
		f.Rules[r.ID] = ruleStateFromSlots(r.Slots)
	}
	for id, slots := range orphans {
		if _, taken := f.Rules[id]; taken || len(slots) == 0 {
			continue
		}
		f.Rules[id] = ruleStateFromSlots(slots)
	}
	out, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshalStateFile: %w", err)
	}
	return append(out, '\n'), nil
}

/* ---------------- The store ---------------- */

// windowMemoryStore is the in-memory result of loading both files. Not synchronized: the main thread owns it,
// and hands clone()s to whatever writes files.
type windowMemoryStore struct {
	rules       []*storedRule // in rules-file order; for a window matching several rules, the first one wins
	reservedIDs map[string]struct{}

	// orphanSlots are the remembered slots of rules whose section is in the rules file but currently rejected
	// (the user is probably still fixing it): kept, and written back to the state file unchanged, so that fixing
	// the section gives the rule its positions back instead of the next state write erasing them. Never contains
	// an id that is also a rule's.
	orphanSlots map[string][]windowSlot
}

// newWindowMemoryStore attaches the remembered slots to their rules. Slots whose rule doesn't exist (anymore)
// are reported and left out, so they vanish when the state file is next written.
func newWindowMemoryStore(rr rulesFileResult, st stateFileResult) (*windowMemoryStore, []error) {
	s := &windowMemoryStore{
		rules:       slices.Clone(rr.Rules),
		reservedIDs: make(map[string]struct{}, len(rr.ReservedIDs)),
	}
	for _, id := range rr.ReservedIDs {
		s.reservedIDs[id] = struct{}{}
	}
	used := make(map[string]bool, len(st.Slots))
	for _, r := range s.rules {
		slots, ok := st.Slots[r.ID]
		if !ok {
			continue
		}
		used[r.ID] = true
		r.Slots = cloneSlots(slots)
	}
	var problems []error
	for _, id := range slices.Sorted(maps.Keys(st.Slots)) {
		if used[id] {
			continue
		}
		if _, rejected := s.reservedIDs[id]; rejected {
			if s.orphanSlots == nil {
				s.orphanSlots = make(map[string][]windowSlot)
			}
			s.orphanSlots[id] = cloneSlots(st.Slots[id])
			continue
		}
		problems = append(problems, fmt.Errorf("state file has remembered positions for rule %q, which the rules file doesn't have (they are dropped when the state file is next written): %w", id, errUnknownRule))
	}
	return s, problems
}

func (s *windowMemoryStore) ruleByID(id string) *storedRule {
	if s == nil {
		return nil
	}
	for _, r := range s.rules {
		if r.ID == id {
			return r
		}
	}
	return nil
}

// windowIdentity is what's known about a live window that rules are matched against.
type windowIdentity struct {
	Exe, Class, Title string
}

// matchRule returns the first rule covering who, or nil.
func (s *windowMemoryStore) matchRule(who windowIdentity) *storedRule {
	if s == nil {
		return nil
	}
	for _, r := range s.rules {
		if r.matches(who.Exe, who.Class, who.Title) {
			return r
		}
	}
	return nil
}

// classNames returns the lower-cased window classes any rule mentions, the cheap pre-filter for scanning windows.
func (s *windowMemoryStore) classNames() map[string]struct{} {
	out := make(map[string]struct{})
	if s == nil {
		return out
	}
	for _, r := range s.rules {
		out[strings.ToLower(r.Class)] = struct{}{}
	}
	return out
}

// counts returns how many rules and slots the store holds, for the status line.
func (s *windowMemoryStore) counts() (rules, slots int) {
	if s == nil {
		return 0, 0
	}
	for _, r := range s.rules {
		slots += len(r.Slots)
	}
	return len(s.rules), slots
}

// clone deep-copies the store, eg. to hand to the goroutine that writes the state file.
func (s *windowMemoryStore) clone() *windowMemoryStore {
	if s == nil {
		return nil
	}
	c := &windowMemoryStore{
		rules:       make([]*storedRule, len(s.rules)),
		reservedIDs: maps.Clone(s.reservedIDs),
		orphanSlots: cloneSlotMap(s.orphanSlots),
	}
	for i, r := range s.rules {
		c.rules[i] = cloneStoredRule(r)
	}
	return c
}

// cloneSlotMap deep-copies a slots-by-rule-id map (nil for an empty one).
func cloneSlotMap(m map[string][]windowSlot) map[string][]windowSlot {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string][]windowSlot, len(m))
	for id, slots := range m {
		out[id] = cloneSlots(slots)
	}
	return out
}

// slotsByID returns a deep copy of every remembered slot by rule id: the rules' own plus the orphans. It is the
// "state" a reload of the rules file must start from (the in-memory slots are newer than the state file, which is
// written debounced).
func (s *windowMemoryStore) slotsByID() map[string][]windowSlot {
	out := make(map[string][]windowSlot)
	if s == nil {
		return out
	}
	for id, slots := range s.orphanSlots {
		out[id] = cloneSlots(slots)
	}
	for _, r := range s.rules {
		if len(r.Slots) > 0 {
			out[r.ID] = cloneSlots(r.Slots)
		}
	}
	return out
}

func (s *windowMemoryStore) marshalState() ([]byte, error) {
	if s == nil {
		return nil, fmt.Errorf("marshalState: %w", errNilStore)
	}
	return marshalStateFileWithOrphans(s.rules, s.orphanSlots)
}

// nextRuleID returns "r<N>" with N one more than the highest such number in use (rules and rejected sections).
func (s *windowMemoryStore) nextRuleID() (string, error) {
	const maxCounted = 1 << 30
	used := make(map[string]struct{}, len(s.rules)+len(s.reservedIDs))
	maxN := 0
	note := func(id string) {
		used[id] = struct{}{}
		if rest, ok := strings.CutPrefix(id, "r"); ok {
			if n, convErr := strconv.Atoi(rest); convErr == nil && n > maxN && n <= maxCounted {
				maxN = n
			}
		}
	}
	for _, r := range s.rules {
		note(r.ID)
	}
	for id := range s.reservedIDs {
		note(id)
	}
	id := "r" + strconv.Itoa(maxN+1)
	if _, taken := used[id]; taken {
		return "", fmt.Errorf("nextRuleID: %q is taken: %w", id, errNoRuleID)
	}
	return id, nil
}

func (s *windowMemoryStore) removeRuleByID(id string) {
	s.rules = slices.DeleteFunc(s.rules, func(r *storedRule) bool { return r.ID == id })
}

/* ---------------- Registering / un-registering a window ---------------- */

// slotRef names the slot a live window currently holds.
type slotRef struct {
	RuleID string
	Slot   int
}

type toggleOutcome uint8

const (
	toggleCreatedRule toggleOutcome = iota + 1 // a new rule (and its first slot) was created for the window
	toggleAddedSlot                            // the window matched an existing rule: a slot was added for it
	toggleRemovedSlot                          // the window's slot was removed (and the rule too, if it was auto and that was its last)
)

func (o toggleOutcome) String() string {
	switch o {
	case toggleCreatedRule:
		return "created rule"
	case toggleAddedSlot:
		return "added slot"
	case toggleRemovedSlot:
		return "removed slot"
	default:
		return fmt.Sprintf("invalid(%d)", uint8(o))
	}
}

// toggleResult describes what toggleWindow did, so the caller can update its claims, the rules file text and
// show the notice.
type toggleResult struct {
	Outcome toggleOutcome
	// Rule is the rule acted on (for a removed rule: its final state, no longer in the store).
	Rule *storedRule
	// Slot is the slot the window holds afterwards (created/added) or held before (removed). After a removal the
	// slots that came after it are renumbered (each one lower): the caller must renumber its claims likewise.
	Slot        int
	SlotCount   int // slots the rule has afterwards
	RuleCreated bool
	RuleRemoved bool
}

// toggleWindow is what the register/unregister chord does to the store. held is the slot the window currently
// holds (nil if it holds none):
//   - held: that slot is removed; if it was the rule's last one and the rule is auto, the rule goes too;
//   - not held, but a rule already covers the window: a slot is added to it (which needs dupTracking, unless
//     the rule has no slot yet);
//   - not held and no rule covers it: a rule matching exactly this exe, class and title is created.
//
// layout/p are what's remembered in a new slot. On any error the store is unchanged.
func (s *windowMemoryStore) toggleWindow(who windowIdentity, held *slotRef, layout layoutKey, p windowPlacement, dupTracking bool) (toggleResult, error) {
	if s == nil {
		return toggleResult{}, fmt.Errorf("toggleWindow: %w", errNilStore)
	}
	if held != nil {
		return s.unregisterSlot(*held)
	}
	return s.registerWindow(who, layout, p, dupTracking)
}

func (s *windowMemoryStore) unregisterSlot(held slotRef) (toggleResult, error) {
	rule := s.ruleByID(held.RuleID)
	if rule == nil {
		return toggleResult{}, fmt.Errorf("toggleWindow: rule %q: %w", held.RuleID, errUnknownRule)
	}
	if err := rule.removeSlot(held.Slot); err != nil {
		return toggleResult{}, fmt.Errorf("toggleWindow: rule %q: %w", held.RuleID, err)
	}
	res := toggleResult{Outcome: toggleRemovedSlot, Rule: rule, Slot: held.Slot, SlotCount: len(rule.Slots)}
	if len(rule.Slots) == 0 && rule.Auto {
		s.removeRuleByID(rule.ID)
		res.RuleRemoved = true
	}
	return res, nil
}

func (s *windowMemoryStore) registerWindow(who windowIdentity, layout layoutKey, p windowPlacement, dupTracking bool) (toggleResult, error) {
	if rule := s.matchRule(who); rule != nil {
		idx, err := rule.addSlot(layout, p, dupTracking)
		if err != nil {
			return toggleResult{}, fmt.Errorf("toggleWindow: rule %q: %w", rule.ID, err)
		}
		return toggleResult{Outcome: toggleAddedSlot, Rule: rule, Slot: idx, SlotCount: len(rule.Slots)}, nil
	}

	if len(s.rules) >= maxRules {
		return toggleResult{}, fmt.Errorf("toggleWindow: already %d rules: %w", len(s.rules), errRuleLimit)
	}
	exact, err := newExactTitlePattern(who.Title)
	if err != nil {
		return toggleResult{}, fmt.Errorf("toggleWindow: %w", err)
	}
	r, err := newWindowRule(who.Exe, who.Class, exact.String())
	if err != nil {
		return toggleResult{}, fmt.Errorf("toggleWindow: %w", err)
	}
	id, err := s.nextRuleID()
	if err != nil {
		return toggleResult{}, fmt.Errorf("toggleWindow: %w", err)
	}
	sr := &storedRule{ID: id, Auto: true, windowRule: *r}
	idx, err := sr.addSlot(layout, p, dupTracking)
	if err != nil {
		return toggleResult{}, fmt.Errorf("toggleWindow: new rule %q: %w", id, err)
	}
	s.rules = append(s.rules, sr)
	return toggleResult{Outcome: toggleCreatedRule, Rule: sr, Slot: idx, SlotCount: len(sr.Slots), RuleCreated: true}, nil
}
