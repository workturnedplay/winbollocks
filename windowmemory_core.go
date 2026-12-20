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
	"cmp"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"unicode"

	"github.com/workturnedplay/wincoe"
)

// Window position memory: the PURE logic (no Win32 calls, no logf, no globals) behind the "remember the
// pos+size of windows the user explicitly registered" feature, kept separate so it can be unit tested
// exhaustively; the Win32/tray/overlay glue lives elsewhere and only feeds this code plain values.
//
// Vocabulary:
//   - rule: identifies a kind of window by exe base name + window class + a title pattern (see titlePattern).
//   - slot: one remembered spot of a rule. Identical-looking windows (same rule) each get their own slot, so
//     two Notepads registered separately come back where each of them was. Slots keep their number until a
//     slot with a lower number is removed (removal renumbers).
//   - layout: the monitor arrangement (see computeLayoutKey). Every slot remembers one placement per layout
//     (a few of the most recent ones), so undocking/docking doesn't overwrite what was remembered for the
//     other arrangement.

var (
	errEmptyPattern     = errors.New("empty title pattern (use * to match any title)")
	errPatternTooLong   = errors.New("title pattern is too long")
	errBadPatternAnchor = errors.New("'^' is only allowed at the very start and '$' only at the very end of a title pattern (write \\^ or \\$ for a literal one)")
	errTrailingEscape   = errors.New("title pattern ends with a lone backslash")
	errBadEscape        = errors.New("a backslash in a title pattern must be followed by one of \\ * ? ^ $ n r t (or u and 4 hex digits) (a literal backslash is written \\\\)")
	errInvalidRect      = errors.New("invalid window rectangle")
	errInvalidState     = errors.New("invalid window show state")
	errNoMonitors       = errors.New("no usable monitor")
	errEmptyLayout      = errors.New("empty monitor layout key")
	errInvalidRule      = errors.New("invalid window rule")
	errTooManySlots     = errors.New("too many remembered spots for this rule")
	errDupTrackingOff   = errors.New("remembering identical windows separately is turned off")
	errBadSlotIndex     = errors.New("no such remembered spot")
	errNoPlacement      = errors.New("no remembered placement")
)

/* ---------------- Rectangles ---------------- */

const (
	// maxSaneRectCoord/maxSaneRectDim bound what validateRect accepts, so that arithmetic on rects (done in
	// int64 anyway) can never overflow and garbage read from a corrupted file or a misbehaving app is rejected.
	maxSaneRectCoord = 1 << 20
	maxSaneRectDim   = 1 << 16

	// rectMatchTolerancePx is how far (per edge) two rects may differ and still count as "the same place":
	// DPI scaling and apps' own rounding routinely cause 1-2px differences.
	rectMatchTolerancePx int32 = 2
)

func rectW(r wincoe.RECT) int64 { return int64(r.Right) - int64(r.Left) }
func rectH(r wincoe.RECT) int64 { return int64(r.Bottom) - int64(r.Top) }

func absInt64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

// toInt32Clamped converts v to int32, saturating instead of wrapping.
func toInt32Clamped(v int64) int32 {
	if v > math.MaxInt32 {
		return math.MaxInt32
	}
	if v < math.MinInt32 {
		return math.MinInt32
	}
	return int32(v) // #nosec G115 -- range-checked just above
}

// validateRect rejects rects with a non-positive or absurd size, or absurd coordinates.
func validateRect(r wincoe.RECT) error {
	w, h := rectW(r), rectH(r)
	if w <= 0 || h <= 0 || w > maxSaneRectDim || h > maxSaneRectDim ||
		absInt64(int64(r.Left)) > maxSaneRectCoord || absInt64(int64(r.Top)) > maxSaneRectCoord ||
		absInt64(int64(r.Right)) > maxSaneRectCoord || absInt64(int64(r.Bottom)) > maxSaneRectCoord {
		return fmt.Errorf("rect (%d,%d)-(%d,%d) is %dx%d: %w", r.Left, r.Top, r.Right, r.Bottom, w, h, errInvalidRect)
	}
	return nil
}

// rectsClose reports whether every edge of a is within tol pixels of the same edge of b.
func rectsClose(a, b wincoe.RECT, tol int32) bool {
	t := int64(tol)
	return absInt64(int64(a.Left)-int64(b.Left)) <= t &&
		absInt64(int64(a.Top)-int64(b.Top)) <= t &&
		absInt64(int64(a.Right)-int64(b.Right)) <= t &&
		absInt64(int64(a.Bottom)-int64(b.Bottom)) <= t
}

// rectEdgeDistance is the sum of the absolute per-edge differences between a and b (0 == identical).
func rectEdgeDistance(a, b wincoe.RECT) int64 {
	return absInt64(int64(a.Left)-int64(b.Left)) +
		absInt64(int64(a.Top)-int64(b.Top)) +
		absInt64(int64(a.Right)-int64(b.Right)) +
		absInt64(int64(a.Bottom)-int64(b.Bottom))
}

// intersectRects returns the overlap of a and b, and false if they don't overlap by at least 1px each way.
func intersectRects(a, b wincoe.RECT) (wincoe.RECT, bool) {
	r := wincoe.RECT{
		Left:   max(a.Left, b.Left),
		Top:    max(a.Top, b.Top),
		Right:  min(a.Right, b.Right),
		Bottom: min(a.Bottom, b.Bottom),
	}
	if r.Right <= r.Left || r.Bottom <= r.Top {
		return wincoe.RECT{}, false
	}
	return r, true
}

/* ---------------- Show state & placement ---------------- */

// windowShowState is the part of a window's state that is remembered next to its normal-state rect.
// Fullscreen is deliberately not representable: fullscreen windows are ignored altogether.
type windowShowState uint8

const (
	windowStateNormal windowShowState = iota
	windowStateMaximized
	windowStateMinimized
)

func (s windowShowState) String() string {
	switch s {
	case windowStateNormal:
		return "normal"
	case windowStateMaximized:
		return "maximized"
	case windowStateMinimized:
		return "minimized"
	default:
		return fmt.Sprintf("invalid(%d)", uint8(s))
	}
}

// windowPlacement is what is remembered for one slot under one layout: the window's NORMAL-state rect (in
// virtual-screen coordinates) and the show state to re-apply after that rect was restored. For a window that
// is maximized or minimized, Rect stays whatever it was while the window was normal.
type windowPlacement struct {
	Rect  wincoe.RECT
	State windowShowState

	// Owner is where the window sat relative to its owner (a dialog's), see ownerOffset; the zero value for a window
	// without a usable owner. Rect stays the fallback for when the owner isn't there.
	Owner ownerOffset
}

func validatePlacement(p windowPlacement) error {
	if err := validateRect(p.Rect); err != nil {
		return fmt.Errorf("validatePlacement: %w", err)
	}
	if p.State > windowStateMinimized {
		return fmt.Errorf("validatePlacement: state %v: %w", p.State, errInvalidState)
	}
	if err := validateOwnerOffset(p.Owner); err != nil {
		return fmt.Errorf("validatePlacement: %w", err)
	}
	return nil
}

/* ---------------- Title patterns ---------------- */

// maxPatternRunes bounds a title pattern. It's generous on purpose: the longest exact pattern generated from
// a title (getWindowTextFast reads at most 512 UTF-16 units) is "^" + every char escaped + "$", and the worst
// case is every char being a control character, written as \uXXXX: 2 + 512*6 = 3074 chars.
const maxPatternRunes = 4096

type patternTokenKind uint8

const (
	patternLiteral patternTokenKind = iota // exactly this char (case-insensitively)
	patternAnyOne                          // '?': exactly one char
	patternAnyRun                          // '*': any run of chars, including none
)

type patternToken struct {
	kind patternTokenKind
	r    rune // only meaningful for patternLiteral
}

// titlePattern is a compiled "simple glob" for window titles. It always has to match the WHOLE title, the only
// syntax being:
//
//   - any run of characters, including none
//     ?   exactly one character
//     \   escapes one of  \ * ? ^ $  to mean that character literally; \n \r \t and \uXXXX (exactly 4 hex
//     digits) stand for a newline, a carriage return, a tab and that character, so a pattern never needs a raw
//     control character (which a line-based rules file couldn't hold)
//     ^   at the very start and $ at the very end are accepted and change nothing, they only restate that the whole
//     title must match (anywhere else a '^' or '$' has to be escaped)
//
// Everything else is literal and compared case-insensitively, by character (not by UTF-16 unit). So
// "* - Notepad" matches any title ending in " - Notepad", "Calc*" any title beginning with "calc", "*calc*" any
// title containing it, and plain "Notepad" only a title that is exactly "notepad". (An unanchored end used to be
// open, ie. "calc" meant "contains calc"; that was changed so that a plain title means exactly that title.)
// Immutable once compiled.
type titlePattern struct {
	source string
	tokens []patternToken // runs of '*' collapsed
}

// String returns the pattern exactly as the user wrote it.
func (p titlePattern) String() string { return p.source }

// foldRune is the case folding used for literal comparisons.
func foldRune(r rune) rune { return unicode.ToLower(unicode.ToUpper(r)) }

// isEscapedAt reports whether the rune at idx is preceded by an odd number of backslashes (ie. it is escaped).
func isEscapedAt(runes []rune, idx int) bool {
	n := 0
	for i := idx - 1; i >= 0 && runes[i] == '\\'; i-- {
		n++
	}
	return n%2 == 1
}

// appendRun appends a '*' unless the last token already is one.
func appendRun(tokens []patternToken) []patternToken {
	if n := len(tokens); n > 0 && tokens[n-1].kind == patternAnyRun {
		return tokens
	}
	return append(tokens, patternToken{kind: patternAnyRun})
}

// hexDigitValue returns the value of a hex digit.
func hexDigitValue(c rune) (rune, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	}
	return 0, false
}

// parseUnicodeEscape parses the 4 hex digits after a \u (rest is everything after the u) into the character they
// stand for, and reports how many runes it consumed. NUL and surrogates are refused.
func parseUnicodeEscape(rest []rune) (rune, int, error) {
	const digits = 4
	if len(rest) < digits {
		return 0, 0, fmt.Errorf("parseUnicodeEscape: need %d hex digits after \\u, only %d left: %w", digits, len(rest), errBadEscape)
	}
	var v rune
	for _, c := range rest[:digits] {
		d, ok := hexDigitValue(c)
		if !ok {
			return 0, 0, fmt.Errorf("parseUnicodeEscape: %q is not a hex digit: %w", c, errBadEscape)
		}
		v = v<<4 | d
	}
	if v == 0 || (v >= 0xD800 && v <= 0xDFFF) {
		return 0, 0, fmt.Errorf("parseUnicodeEscape: \\u%04x is not a usable character: %w", v, errBadEscape)
	}
	return v, digits, nil
}

// parseTitlePattern compiles src, see titlePattern for the syntax. All failures wrap one of the errXxxPattern/
// errBadEscape/errTrailingEscape sentinels, so callers can both show the reason and test for it with errors.Is.
func parseTitlePattern(src string) (titlePattern, error) {
	runes := []rune(src)
	if len(runes) == 0 {
		return titlePattern{}, fmt.Errorf("parseTitlePattern: %w", errEmptyPattern)
	}
	if len(runes) > maxPatternRunes {
		return titlePattern{}, fmt.Errorf("parseTitlePattern: %d characters, the limit is %d: %w", len(runes), maxPatternRunes, errPatternTooLong)
	}

	p := titlePattern{source: src}
	// The anchors are only stripped: the whole title has to match anyway, see titlePattern's doc comment.
	start, end := 0, len(runes)
	if runes[0] == '^' {
		start = 1
	}
	if end > start && runes[end-1] == '$' && !isEscapedAt(runes, end-1) {
		end--
	}

	tokens := make([]patternToken, 0, end-start)
	for i := start; i < end; i++ {
		switch r := runes[i]; r {
		case '\\':
			if i+1 >= end {
				return titlePattern{}, fmt.Errorf("parseTitlePattern(%q): %w", src, errTrailingEscape)
			}
			i++
			switch next := runes[i]; next {
			case '\\', '*', '?', '^', '$':
				tokens = append(tokens, patternToken{kind: patternLiteral, r: next})
			case 'n':
				tokens = append(tokens, patternToken{kind: patternLiteral, r: '\n'})
			case 'r':
				tokens = append(tokens, patternToken{kind: patternLiteral, r: '\r'})
			case 't':
				tokens = append(tokens, patternToken{kind: patternLiteral, r: '\t'})
			case 'u':
				lit, consumed, uErr := parseUnicodeEscape(runes[i+1 : end])
				if uErr != nil {
					return titlePattern{}, fmt.Errorf("parseTitlePattern(%q): \\u at position %d: %w", src, i, uErr)
				}
				tokens = append(tokens, patternToken{kind: patternLiteral, r: lit})
				i += consumed
			default:
				return titlePattern{}, fmt.Errorf("parseTitlePattern(%q): \\%c at position %d: %w", src, next, i, errBadEscape)
			}
		case '*':
			tokens = appendRun(tokens)
		case '?':
			tokens = append(tokens, patternToken{kind: patternAnyOne})
		case '^', '$':
			return titlePattern{}, fmt.Errorf("parseTitlePattern(%q): %c at position %d: %w", src, r, i, errBadPatternAnchor)
		default:
			tokens = append(tokens, patternToken{kind: patternLiteral, r: r})
		}
	}
	p.tokens = tokens
	return p, nil
}

// matches reports whether title matches the pattern. The classic iterative glob matcher with single-star
// backtracking: O(len(title)*len(tokens)) worst case, with both bounded (see maxPatternRunes).
func (p titlePattern) matches(title string) bool {
	t := []rune(title)
	toks := p.tokens
	ti, pi := 0, 0
	starPi, starTi := -1, 0
	for ti < len(t) {
		switch {
		case pi < len(toks) && toks[pi].kind == patternAnyRun:
			starPi, starTi = pi, ti
			pi++
		case pi < len(toks) && toks[pi].kind == patternAnyOne,
			pi < len(toks) && toks[pi].kind == patternLiteral && foldRune(toks[pi].r) == foldRune(t[ti]):
			pi++
			ti++
		case starPi >= 0:
			starTi++
			ti = starTi
			pi = starPi + 1
		default:
			return false
		}
	}
	for pi < len(toks) && toks[pi].kind == patternAnyRun {
		pi++
	}
	return pi == len(toks)
}

// escapeTitleLiteral escapes everything in s that a title pattern would otherwise treat specially.
// Control characters (and the Unicode line/paragraph separators) are written as \n, \r, \t or \uXXXX so the
// result never contains a raw line break.
func escapeTitleLiteral(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 8)
	for _, r := range s {
		switch {
		case r == '\\' || r == '*' || r == '?' || r == '^' || r == '$':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case unicode.IsControl(r) || r == 0x2028 || r == 0x2029:
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// newExactTitlePattern compiles the pattern matching exactly title (case-insensitively) and nothing else:
// the default rule created when a window is registered.
func newExactTitlePattern(title string) (titlePattern, error) {
	p, err := parseTitlePattern("^" + escapeTitleLiteral(title) + "$")
	if err != nil {
		return titlePattern{}, fmt.Errorf("newExactTitlePattern(%q): %w", title, err)
	}
	return p, nil
}

/* ---------------- Monitor layout ---------------- */

// monitorGeometry is what the layout logic needs to know about one monitor, in virtual-screen coordinates.
type monitorGeometry struct {
	Rect wincoe.RECT // the whole monitor
	Work wincoe.RECT // the part not covered by the taskbar etc.
	DPI  uint32      // 0 if unknown
}

// layoutKey identifies a monitor arrangement, see computeLayoutKey.
type layoutKey string

// computeLayoutKey builds the key of the monitor arrangement: every monitor's full rect and DPI, sorted so the
// order the OS enumerated them in doesn't matter. Work areas are deliberately NOT part of it: moving or
// auto-hiding the taskbar doesn't change which arrangement this is.
func computeLayoutKey(mons []monitorGeometry) (layoutKey, error) {
	if len(mons) == 0 {
		return "", fmt.Errorf("computeLayoutKey: %w", errNoMonitors)
	}
	sorted := slices.Clone(mons)
	for i := range sorted {
		if err := validateRect(sorted[i].Rect); err != nil {
			return "", fmt.Errorf("computeLayoutKey: monitor #%d: %w", i, err)
		}
	}
	slices.SortFunc(sorted, func(a, b monitorGeometry) int {
		return cmp.Or(
			cmp.Compare(a.Rect.Left, b.Rect.Left),
			cmp.Compare(a.Rect.Top, b.Rect.Top),
			cmp.Compare(a.Rect.Right, b.Rect.Right),
			cmp.Compare(a.Rect.Bottom, b.Rect.Bottom),
			cmp.Compare(a.DPI, b.DPI),
		)
	})
	var b strings.Builder
	for i, m := range sorted {
		if i > 0 {
			b.WriteByte(';')
		}
		fmt.Fprintf(&b, "%d,%d,%d,%d@%d", m.Rect.Left, m.Rect.Top, m.Rect.Right, m.Rect.Bottom, m.DPI)
	}
	return layoutKey(b.String()), nil
}

/* ---------------- Fitting a rect onto the current monitors ---------------- */

const (
	// fitMinVisibleWidth and fitTitleStripHeight define "reachable": the top strip of a window (where its title
	// bar is) must be fully visible vertically and at least this wide (or as wide as the window, if narrower)
	// inside some monitor's work area, so the user can always grab the window again.
	fitMinVisibleWidth  = 100
	fitTitleStripHeight = 32
)

// validWorkAreas returns the work areas of mons that are usable rects.
func validWorkAreas(mons []monitorGeometry) []wincoe.RECT {
	works := make([]wincoe.RECT, 0, len(mons))
	for _, m := range mons {
		if validateRect(m.Work) == nil {
			works = append(works, m.Work)
		}
	}
	return works
}

// pointRectDistSq is the squared distance from (x,y) to the rect (0 if inside).
func pointRectDistSq(x, y int64, r wincoe.RECT) int64 {
	dx := max(int64(r.Left)-x, 0, x-int64(r.Right))
	dy := max(int64(r.Top)-y, 0, y-int64(r.Bottom))
	return dx*dx + dy*dy
}

// nearestRectToCenterOf returns the one of candidates (which must not be empty) that r's center is on, or nearest
// to; the first one wins a tie.
func nearestRectToCenterOf(r wincoe.RECT, candidates []wincoe.RECT) wincoe.RECT {
	cx := (int64(r.Left) + int64(r.Right)) / 2
	cy := (int64(r.Top) + int64(r.Bottom)) / 2
	best := candidates[0]
	bestDist := pointRectDistSq(cx, cy, best)
	for _, c := range candidates[1:] {
		if d := pointRectDistSq(cx, cy, c); d < bestDist {
			best, bestDist = c, d
		}
	}
	return best
}

// fitRectToMonitors makes sure a remembered rect can actually be restored: a rect whose title strip is
// reachable on some monitor is returned unchanged (windows may legitimately hang partly off-screen, eg. their
// invisible borders, or be bigger than the screen). Otherwise it is moved (and, if bigger than the work area
// it ends up on, shrunk) into the work area of the monitor nearest to its center. adjusted says whether
// anything had to change.
func fitRectToMonitors(r wincoe.RECT, mons []monitorGeometry) (fitted wincoe.RECT, adjusted bool, err error) {
	if err = validateRect(r); err != nil {
		return wincoe.RECT{}, false, fmt.Errorf("fitRectToMonitors: %w", err)
	}
	works := validWorkAreas(mons)
	if len(works) == 0 {
		return wincoe.RECT{}, false, fmt.Errorf("fitRectToMonitors: none of the %d monitor(s) has a usable work area: %w", len(mons), errNoMonitors)
	}

	w, h := rectW(r), rectH(r)
	strip := wincoe.RECT{Left: r.Left, Top: r.Top, Right: r.Right, Bottom: r.Top + toInt32Clamped(min(h, fitTitleStripHeight))}
	needW, needH := min(w, fitMinVisibleWidth), rectH(strip)
	for _, work := range works {
		if inter, ok := intersectRects(strip, work); ok && rectW(inter) >= needW && rectH(inter) >= needH {
			return r, false, nil
		}
	}

	best := nearestRectToCenterOf(r, works)

	newW, newH := min(w, rectW(best)), min(h, rectH(best))
	left := min(max(int64(r.Left), int64(best.Left)), int64(best.Right)-newW)
	top := min(max(int64(r.Top), int64(best.Top)), int64(best.Bottom)-newH)
	fitted = wincoe.RECT{
		Left:   toInt32Clamped(left),
		Top:    toInt32Clamped(top),
		Right:  toInt32Clamped(left + newW),
		Bottom: toInt32Clamped(top + newH),
	}
	return fitted, true, nil
}

/* ---------------- Slots ---------------- */

const (
	// maxSlotsPerRule bounds how many identical windows one rule can remember separately.
	maxSlotsPerRule = 16

	// maxLayoutsPerSlot bounds how many monitor arrangements one slot remembers a placement for.
	maxLayoutsPerSlot = 4
)

type slotLayoutEntry struct {
	Layout    layoutKey
	Placement windowPlacement
}

// windowSlot is one remembered spot of a rule. Invariant (kept by set; the only way to create a slot is via
// windowRule.addSlot): a slot always has at least one entry. Entries are ordered most recently updated first.
type windowSlot struct {
	Entries []slotLayoutEntry
}

// set records p as the placement for layout (replacing that layout's older entry, if any), making it the most
// recent entry and dropping the oldest ones beyond maxLayoutsPerSlot.
func (s *windowSlot) set(layout layoutKey, p windowPlacement) error {
	if s == nil {
		return fmt.Errorf("windowSlot.set: nil slot: %w", errBadSlotIndex)
	}
	if layout == "" {
		return fmt.Errorf("windowSlot.set: %w", errEmptyLayout)
	}
	if err := validatePlacement(p); err != nil {
		return fmt.Errorf("windowSlot.set(layout %q): %w", layout, err)
	}
	if i := slices.IndexFunc(s.Entries, func(e slotLayoutEntry) bool { return e.Layout == layout }); i >= 0 {
		s.Entries = slices.Delete(s.Entries, i, i+1)
	}
	s.Entries = slices.Insert(s.Entries, 0, slotLayoutEntry{Layout: layout, Placement: p})
	if len(s.Entries) > maxLayoutsPerSlot {
		s.Entries = s.Entries[:maxLayoutsPerSlot]
	}
	return nil
}

// lookup returns the placement to use for layout: that layout's own entry (exact==true) or, failing that, the
// most recently updated entry of another layout (exact==false, the caller must fit it onto the monitors).
// ok is false only for a slot without entries.
func (s *windowSlot) lookup(layout layoutKey) (p windowPlacement, exact, ok bool) {
	if s == nil || len(s.Entries) == 0 {
		return windowPlacement{}, false, false
	}
	if i := slices.IndexFunc(s.Entries, func(e slotLayoutEntry) bool { return e.Layout == layout }); i >= 0 {
		return s.Entries[i].Placement, true, true
	}
	return s.Entries[0].Placement, false, true
}

func (s windowSlot) clone() windowSlot {
	return windowSlot{Entries: slices.Clone(s.Entries)}
}

// cloneSlots deep-copies slots (never returns nil, so a rule always ends up with a usable, non-aliased slice).
func cloneSlots(slots []windowSlot) []windowSlot {
	out := make([]windowSlot, len(slots))
	for i := range slots {
		out[i] = slots[i].clone()
	}
	return out
}

/* ---------------- Rules ---------------- */

// maxRuleIdentRunes bounds a rule's exe name and window class (MAX_PATH, and class names are at most 256).
const maxRuleIdentRunes = 260

// windowRule identifies a kind of window (exe base name + window class + title pattern) and holds the
// remembered spots of the windows registered under it.
type windowRule struct {
	Exe   string // exe base name, compared case-insensitively
	Class string // window class name, compared case-insensitively (the system treats class names that way)
	Title titlePattern
	Slots []windowSlot
}

// newWindowRule builds a rule without slots. exe must be a base name (no path); both exe and class are
// required: a window whose process name or class can't be read can't be registered.
func newWindowRule(exe, class, titlePatternSrc string) (*windowRule, error) {
	exe = strings.TrimSpace(exe)
	class = strings.TrimSpace(class)
	if exe == "" || strings.ContainsAny(exe, `\/`) {
		return nil, fmt.Errorf("newWindowRule: exe name %q must be a non-empty base name: %w", exe, errInvalidRule)
	}
	if class == "" {
		return nil, fmt.Errorf("newWindowRule: empty window class: %w", errInvalidRule)
	}
	if len([]rune(exe)) > maxRuleIdentRunes || len([]rune(class)) > maxRuleIdentRunes {
		return nil, fmt.Errorf("newWindowRule: exe name or window class longer than %d characters: %w", maxRuleIdentRunes, errInvalidRule)
	}
	if strings.IndexFunc(exe, unicode.IsControl) >= 0 || strings.IndexFunc(class, unicode.IsControl) >= 0 {
		return nil, fmt.Errorf("newWindowRule: exe name or window class contains a control character: %w", errInvalidRule)
	}
	title, err := parseTitlePattern(titlePatternSrc)
	if err != nil {
		return nil, fmt.Errorf("newWindowRule(exe %q, class %q): %w", exe, class, err)
	}
	return &windowRule{Exe: exe, Class: class, Title: title}, nil
}

// matches reports whether a window with this exe base name, class and title is covered by the rule.
func (r *windowRule) matches(exe, class, title string) bool {
	return r != nil &&
		strings.EqualFold(r.Exe, exe) &&
		strings.EqualFold(r.Class, class) &&
		r.Title.matches(title)
}

// describe is the one-line human description of what the rule matches, for the notices shown to the user.
func (r *windowRule) describe() string {
	if r == nil {
		return "<nil rule>"
	}
	return fmt.Sprintf("exe=%s class=%s title=%s", r.Exe, r.Class, r.Title)
}

// canAddSlot says whether another slot may be added: the first one always may; more only if remembering
// identical windows separately is on and the limit isn't reached.
func (r *windowRule) canAddSlot(dupTracking bool) error {
	if r == nil {
		return fmt.Errorf("canAddSlot: nil rule: %w", errInvalidRule)
	}
	n := len(r.Slots)
	if n == 0 {
		return nil
	}
	if !dupTracking {
		return fmt.Errorf("canAddSlot: the rule already has %d slot(s): %w", n, errDupTrackingOff)
	}
	if n >= maxSlotsPerRule {
		return fmt.Errorf("canAddSlot: the rule already has the maximum of %d slots: %w", maxSlotsPerRule, errTooManySlots)
	}
	return nil
}

// addSlot appends a slot holding p for layout and returns its index.
func (r *windowRule) addSlot(layout layoutKey, p windowPlacement, dupTracking bool) (int, error) {
	if err := r.canAddSlot(dupTracking); err != nil {
		return -1, fmt.Errorf("addSlot: %w", err)
	}
	var s windowSlot
	if err := s.set(layout, p); err != nil {
		return -1, fmt.Errorf("addSlot: %w", err)
	}
	r.Slots = append(r.Slots, s)
	return len(r.Slots) - 1, nil
}

// removeSlot removes slot index, renumbering the ones after it.
func (r *windowRule) removeSlot(index int) error {
	if r == nil {
		return fmt.Errorf("removeSlot: nil rule: %w", errInvalidRule)
	}
	if index < 0 || index >= len(r.Slots) {
		return fmt.Errorf("removeSlot: index %d, the rule has %d slot(s): %w", index, len(r.Slots), errBadSlotIndex)
	}
	r.Slots = slices.Delete(r.Slots, index, index+1)
	return nil
}

// clone deep-copies the rule (the compiled pattern is immutable and shared), eg. to hand a snapshot to the
// goroutine that writes the state file.
func (r *windowRule) clone() *windowRule {
	if r == nil {
		return nil
	}
	c := *r
	c.Slots = cloneSlots(r.Slots)
	return &c
}

/* ---------------- Restoring: where does a slot want its window? ---------------- */

// restoreTarget is the result of restoreTargetFor.
type restoreTarget struct {
	Placement   windowPlacement // Rect already fitted onto the current monitors
	ExactLayout bool            // false: the placement was remembered under another monitor arrangement
	Adjusted    bool            // true: Rect had to be moved/shrunk to be reachable on the current monitors
}

// restoreTargetFor decides where a window holding slot should be put under layout/mons.
func restoreTargetFor(slot *windowSlot, layout layoutKey, mons []monitorGeometry) (restoreTarget, error) {
	p, exact, ok := slot.lookup(layout)
	if !ok {
		return restoreTarget{}, fmt.Errorf("restoreTargetFor: %w", errNoPlacement)
	}
	fitted, adjusted, err := fitRectToMonitors(p.Rect, mons)
	if err != nil {
		return restoreTarget{}, fmt.Errorf("restoreTargetFor: %w", err)
	}
	p.Rect = fitted
	return restoreTarget{Placement: p, ExactLayout: exact, Adjusted: adjusted}, nil
}

/* ---------------- Assigning live windows to slots ---------------- */

// maxAssignCandidates bounds the work assignSlots does when a wildcard rule matches a crowd of windows (slots are
// capped at maxSlotsPerRule anyway, so the rest could never be assigned).
const maxAssignCandidates = 128

// slotAnchor is a free slot and where it remembers its window (under the current layout).
type slotAnchor struct {
	Slot int
	Rect wincoe.RECT
}

// slotCandidate is a live window waiting to claim a slot. ID is opaque to this code (the caller's HWND).
// Order breaks ties between equally good candidates: lower goes first (the caller supplies eg. the process
// creation time, so the older window wins).
type slotCandidate struct {
	ID    uintptr
	Order uint64
	Rect  wincoe.RECT
}

type slotAssignment struct {
	ID   uintptr
	Slot int
}

// slotAnchorsFor lists the slots of rule that aren't claimed yet, with the rect each remembers under layout.
func slotAnchorsFor(rule *windowRule, claimed map[int]bool, layout layoutKey) []slotAnchor {
	if rule == nil {
		return nil
	}
	out := make([]slotAnchor, 0, len(rule.Slots))
	for i := range rule.Slots {
		if claimed[i] {
			continue
		}
		p, _, ok := rule.Slots[i].lookup(layout)
		if !ok {
			continue
		}
		out = append(out, slotAnchor{Slot: i, Rect: p.Rect})
	}
	return out
}

// assignSlots pairs live windows with free slots by proximity: the (window, slot) pair whose rects are closest
// is paired first, and so on. After a quick restart of the program the windows still sit (almost) where their
// slots remember them, so each one gets its own slot back; windows that are far from every slot (brand new
// ones) just get what's left, deterministically (ties go to the lower Order, then the lower slot). Identical
// windows are interchangeable anyway, so a "wrong" pairing is harmless. Candidates without a free slot, and
// slots without a candidate, simply stay unassigned. The result is sorted by slot.
func assignSlots(free []slotAnchor, cands []slotCandidate) []slotAssignment {
	if len(free) == 0 || len(cands) == 0 {
		return nil
	}
	sorted := slices.Clone(cands)
	slices.SortStableFunc(sorted, func(a, b slotCandidate) int {
		return cmp.Or(cmp.Compare(a.Order, b.Order), cmp.Compare(a.ID, b.ID))
	})
	if len(sorted) > maxAssignCandidates {
		sorted = sorted[:maxAssignCandidates]
	}

	type pair struct {
		cand int // index into sorted
		slot int // the slot number
		dist int64
	}
	pairs := make([]pair, 0, len(sorted)*len(free))
	for ci := range sorted {
		for _, f := range free {
			pairs = append(pairs, pair{cand: ci, slot: f.Slot, dist: rectEdgeDistance(sorted[ci].Rect, f.Rect)})
		}
	}
	slices.SortStableFunc(pairs, func(a, b pair) int {
		return cmp.Or(cmp.Compare(a.dist, b.dist), cmp.Compare(a.cand, b.cand), cmp.Compare(a.slot, b.slot))
	})

	usedCand := make(map[int]bool, len(sorted))
	usedID := make(map[uintptr]bool, len(sorted))
	usedSlot := make(map[int]bool, len(free))
	out := make([]slotAssignment, 0, min(len(sorted), len(free)))
	for _, p := range pairs {
		id := sorted[p.cand].ID
		if usedCand[p.cand] || usedID[id] || usedSlot[p.slot] {
			continue
		}
		usedCand[p.cand], usedID[id], usedSlot[p.slot] = true, true, true
		out = append(out, slotAssignment{ID: id, Slot: p.slot})
	}
	slices.SortFunc(out, func(a, b slotAssignment) int { return cmp.Compare(a.Slot, b.Slot) })
	return out
}

/* ---------------- Sampling a claimed window ---------------- */

// sampleInput is everything decideSample needs about one claimed window at one sample.
type sampleInput struct {
	Prev, Cur windowShowState // the state seen at the previous sample (== Cur on the first one) and now
	CurRect   wincoe.RECT     // the window's current rect
	Stored    windowPlacement // what the slot remembers under the current layout
	// GestureActive: one of our own move/resize gestures is active on the window. Never touched meanwhile: eg.
	// starting a move on a maximized window un-maximizes it, and that must not be "fixed" while it's dragged.
	GestureActive bool
	// RectStable: CurRect equals the previous sample's, or the sample was triggered by an explicit "the user
	// finished moving it" signal (EVENT_SYSTEM_MOVESIZEEND, the end of our own gesture). Avoids remembering
	// the middle of an animation.
	RectStable                     bool
	TrackMaximized, TrackMinimized bool // the systray sub-settings: remember (and restore) these states at all?
}

// tracked reports whether state s is one the user wants remembered and restored.
func (in sampleInput) tracked(s windowShowState) bool {
	switch s {
	case windowStateNormal:
		return true
	case windowStateMaximized:
		return in.TrackMaximized
	case windowStateMinimized:
		return in.TrackMinimized
	default:
		return false
	}
}

// sampleDecision says what to do after a sample. All false means nothing.
type sampleDecision struct {
	// ApplyStoredRect: put the window back at the remembered rect (it just returned to normal from a remembered
	// min/max state, somewhere else than where it belongs).
	ApplyStoredRect bool
	// RecordState: remember the window's current show state.
	RecordState bool
	// RecordRect: remember the window's current rect (only ever for a normal-state window moved by the user).
	RecordRect bool
}

// decideSample is the monitoring rule for one claimed window:
//   - a window in a state the user doesn't want tracked is left alone, its stored data untouched;
//   - a window coming back to normal from a tracked min/max state is restored to the stored rect if it differs;
//   - otherwise a changed show state is recorded, and a normal window that sits stably somewhere else than
//     stored has been moved by the user, so its new rect is recorded (the stored position is the LAST one).
func decideSample(in sampleInput) sampleDecision {
	var d sampleDecision
	if in.GestureActive || !in.tracked(in.Cur) {
		return d
	}
	if in.Cur == windowStateNormal && in.Prev != windowStateNormal && in.tracked(in.Prev) &&
		!rectsClose(in.CurRect, in.Stored.Rect, rectMatchTolerancePx) {
		d.ApplyStoredRect = true
	}
	d.RecordState = in.Cur != in.Stored.State
	if in.Cur == windowStateNormal && !d.ApplyStoredRect && in.RectStable &&
		!rectsClose(in.CurRect, in.Stored.Rect, rectMatchTolerancePx) {
		d.RecordRect = true
	}
	return d
}
