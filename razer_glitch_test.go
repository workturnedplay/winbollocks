//go:build windows && amd64

package main

import (
	"strings"
	"testing"
	"time"

	"github.com/workturnedplay/wincoe"
)

// razerTestEvent is one event at atMs (relative to the start of the sequence).
type razerTestEvent struct {
	atMs uint32
	down bool
}

// alternating builds a strictly alternating down/up/down/up... sequence at the given offsets, which is what the real
// glitch looks like (confirmed by the standalone tool's key-level logs).
func alternating(offsetsMs ...uint32) []razerTestEvent {
	evs := make([]razerTestEvent, len(offsetsMs))
	for i, at := range offsetsMs {
		evs[i] = razerTestEvent{atMs: at, down: i%2 == 0}
	}
	return evs
}

// feedAll feeds evs (offset by base) and returns the first verdict, with the index of the event that caused it (-1 if none).
func feedAll(b *mediaKeyBurst, base uint32, evs []razerTestEvent) (reason string, idx int) {
	for i, e := range evs {
		b.feed(base+e.atMs, e.down)
		if r, ok := b.glitchReason(); ok {
			return r, i
		}
	}
	return "", -1
}

// holdEvents simulates a held key: a down, the repeat delay, then autorepeat downs alternating 31/47ms apart (as in the
// logs), without any key-up, up to totalMs.
func holdEvents(repeatDelayMs, totalMs uint32) []razerTestEvent {
	evs := []razerTestEvent{{atMs: 0, down: true}}
	step := 0
	for t := repeatDelayMs; t <= totalMs; step++ {
		evs = append(evs, razerTestEvent{atMs: t, down: true})
		if step%2 == 0 {
			t += 31
		} else {
			t += 47
		}
	}
	return evs
}

// The real episodes from the standalone tool's key-level logs (offsets in hook ms since each episode's first event).
var (
	episodeA = alternating(0, 15, 46, 93, 171, 203, 218, 234) // PREV_TRACK 20:13:47: very short presses and rapid re-presses
	episodeB = alternating(0, 78, 625, 735, 1000, 1063)       // PREV_TRACK 20:13:49: human-looking, 0.4s after a reset
	episodeC = alternating(0, 109, 172, 281, 375, 453)        // PLAY_PAUSE 05:59:42: the user's own deliberate fast triple tap
	episodeD = alternating(0, 16, 125, 313, 516, 531)         // PREV_TRACK 05:59:45: two 15-16ms presses
)

func TestShortHoldIsNotAGlitch(t *testing.T) {
	var b mediaKeyBurst
	if reason, idx := feedAll(&b, 1000, holdEvents(514, 3000)); idx >= 0 {
		t.Fatalf("a 3s hold must not count as the glitch (event %d): %s", idx, reason)
	}
}

// A key held for a long time is not the glitch (the glitch comes as short alternating bursts, never as a sustained hold).
func TestLongHoldIsNotAGlitch(t *testing.T) {
	var b mediaKeyBurst
	if reason, idx := feedAll(&b, 1000, holdEvents(514, 7000)); idx >= 0 {
		t.Fatalf("a 7s hold must not count as the glitch (event %d): %s", idx, reason)
	}
}

func TestSlowTappingIsNotAGlitch(t *testing.T) {
	var b mediaKeyBurst
	var evs []razerTestEvent
	for i := uint32(0); i < 40; i++ { // 40 taps, 250ms apart: 10s, 80 events, 40 ups
		evs = append(evs, razerTestEvent{atMs: i * 250, down: true}, razerTestEvent{atMs: i*250 + 100, down: false})
	}
	if reason, idx := feedAll(&b, 5000, evs); idx >= 0 {
		t.Fatalf("tapping must not count as the glitch (event %d): %s", idx, reason)
	}
}

func TestShortPressesAreAGlitch(t *testing.T) {
	var b mediaKeyBurst
	reason, idx := feedAll(&b, 0, alternating(0, 16, 500, 516))
	if idx != 3 || !strings.Contains(reason, "short key presses") {
		t.Fatalf("two 16ms presses must count as the glitch at the second release, got idx=%d reason=%q", idx, reason)
	}
}

// Releasing a held key comes ~0-16ms after its last autorepeat down; that must not count as a short press. This is the
// user's real hold, release, wait <1s, hold, release sequence that wrongly triggered a reset.
func TestReleasingAHeldKeyIsNotAShortPress(t *testing.T) {
	evs := holdEvents(516, 1125)
	evs = append(evs, razerTestEvent{atMs: evs[len(evs)-1].atMs + 16, down: false})
	second := uint32(750) + evs[len(evs)-1].atMs
	for _, e := range holdEvents(500, 1250) {
		evs = append(evs, razerTestEvent{atMs: second + e.atMs, down: true})
	}
	evs = append(evs, razerTestEvent{atMs: evs[len(evs)-1].atMs, down: false}) // released in the same hook tick as the last repeat

	var b mediaKeyBurst
	if reason, idx := feedAll(&b, 1000, evs); idx >= 0 {
		t.Fatalf("holding, releasing and holding again must not count as the glitch (event %d): %s", idx, reason)
	}
	if b.shortPresses != 0 {
		t.Fatalf("a release after autorepeat downs must not be a short press, got %d", b.shortPresses)
	}
}

func TestRapidRepressesAreAGlitch(t *testing.T) {
	var b mediaKeyBurst
	reason, idx := feedAll(&b, 0, alternating(0, 40, 56, 150, 166, 400))
	if idx < 0 || !strings.Contains(reason, "rapid re-presses") {
		t.Fatalf("repeated release+press within %v must count as the glitch, got idx=%d reason=%q", razerGlitchRepressMaxGap, idx, reason)
	}
}

func TestObservedGlitchEpisodes(t *testing.T) {
	for name, evs := range map[string][]razerTestEvent{"A": episodeA, "D": episodeD} {
		var b mediaKeyBurst
		if reason, idx := feedAll(&b, 123456, evs); idx < 0 {
			t.Errorf("episode %s must be detected even outside the sensitive window", name)
		} else {
			t.Logf("episode %s detected at event %d: %s", name, idx, reason)
		}
	}
}

// Episode B looked exactly like a human tapping (and like the capacitive volume buttons' hold-repeat), so it can no longer be
// detected anywhere without resetting the keyboard on legit use.
func TestEpisodeBIsIndistinguishableFromTapping(t *testing.T) {
	var b mediaKeyBurst
	if reason, idx := feedAll(&b, 0, episodeB); idx >= 0 {
		t.Fatalf("episode B looks like human tapping, must not be detected (event %d): %s", idx, reason)
	}
}

// humanLookingSpam builds n strictly alternating events whose gaps cycle through values seen in the real 2026-12-11 episode
// (31-109ms: no 1-tick presses or re-presses, so only the sustained signature can catch it).
func humanLookingSpam(n int) []razerTestEvent {
	gaps := [...]uint32{109, 32, 78, 31, 62, 47}
	offsets := make([]uint32, 0, n)
	var at uint32
	for i := 0; i < n; i++ {
		offsets = append(offsets, at)
		at += gaps[i%len(gaps)]
	}
	return alternating(offsets...)
}

// The real 62s episode never tripped the per-press signatures; non-stop alternation for 10s+ must count.
func TestSustainedHumanLookingSpamIsAGlitch(t *testing.T) {
	evs := humanLookingSpam(400) // ~24s of events
	var b mediaKeyBurst
	reason, idx := feedAll(&b, 1000, evs)
	if idx < 0 || !strings.Contains(reason, "sustained") {
		t.Fatalf("non-stop alternation must count as the glitch via the sustained signature, got idx=%d reason=%q", idx, reason)
	}
	if time.Duration(evs[idx].atMs)*time.Millisecond < razerGlitchSustainedMinDuration {
		t.Fatalf("sustained signature fired too early, at %dms", evs[idx].atMs)
	}
}

// Same pattern for less than the minimum duration is still indistinguishable from heavy legit use.
func TestShortHumanLookingSpamIsNotAGlitch(t *testing.T) {
	var b mediaKeyBurst
	if reason, idx := feedAll(&b, 1000, humanLookingSpam(140)); idx >= 0 { // ~8s
		t.Fatalf("8s of human-looking alternation must not count (event %d): %s", idx, reason)
	}
}

// The real 62s episode wasn't strictly alternating either: 435 downs vs 295 ups (140 downs came right after another down),
// so the sustained signature must not require strict alternation.
func TestSustainedSpamWithExtraDownsIsAGlitch(t *testing.T) {
	gaps := [...]uint32{109, 32, 78, 31, 62, 47}
	var evs []razerTestEvent
	var at uint32
	for i := 0; i < 300; i++ {
		evs = append(evs, razerTestEvent{atMs: at, down: true})
		if i%2 == 0 { // every 2nd press gets an extra down right after the first: 450 downs vs 300 ups
			at += 31
			evs = append(evs, razerTestEvent{atMs: at, down: true})
		}
		at += gaps[i%len(gaps)]
		evs = append(evs, razerTestEvent{atMs: at, down: false})
		at += gaps[(i+1)%len(gaps)]
	}

	var b mediaKeyBurst
	reason, idx := feedAll(&b, 1000, evs)
	if idx < 0 || !strings.Contains(reason, "sustained") {
		t.Fatalf("sustained spam with extra downs must count via the sustained signature, got idx=%d reason=%q", idx, reason)
	}
	if time.Duration(evs[idx].atMs)*time.Millisecond < razerGlitchSustainedMinDuration {
		t.Fatalf("sustained signature fired too early, at %dms", evs[idx].atMs)
	}
}

// A very long hold has no key-ups, so it has no completed presses and must never count as sustained spam.
func TestVeryLongHoldIsNotAGlitch(t *testing.T) {
	var b mediaKeyBurst
	if reason, idx := feedAll(&b, 1000, holdEvents(514, 40000)); idx >= 0 {
		t.Fatalf("a 40s hold must not count as the glitch (event %d): %s", idx, reason)
	}
}

// stuckKeyCycles builds the 2026-12-13 glitch: a stuck-held key that is released and re-pressed over and over. Each cycle is
// a down, the ~516ms initial repeat delay, 31/32ms autorepeat downs until holdMs has passed, a release, and a re-press 63ms
// later (not a "rapid" one). holdMs must be at least 516.
func stuckKeyCycles(cycles int, holdMs uint32) []razerTestEvent {
	var evs []razerTestEvent
	var at uint32
	for i := 0; i < cycles; i++ {
		evs = append(evs, razerTestEvent{atMs: at, down: true})
		last := at
		step := 0
		for t := at + 516; t <= at+holdMs; step++ {
			evs = append(evs, razerTestEvent{atMs: t, down: true})
			last = t
			if step%2 == 0 {
				t += 31
			} else {
				t += 32
			}
		}
		at = last + 31
		evs = append(evs, razerTestEvent{atMs: at, down: false})
		at += 63
	}
	return evs
}

// The real 2026-12-13 episodes: ~90% of the events are autorepeat downs, so only the sustained signature can catch them.
func TestSustainedStuckKeyAutorepeatIsAGlitch(t *testing.T) {
	evs := stuckKeyCycles(40, 1000) // ~45s
	var b mediaKeyBurst
	reason, idx := feedAll(&b, 1000, evs)
	if idx < 0 || !strings.Contains(reason, "sustained") {
		t.Fatalf("a stuck key that keeps being released and re-pressed must count via the sustained signature, got idx=%d reason=%q", idx, reason)
	}
	if time.Duration(evs[idx].atMs)*time.Millisecond < razerGlitchSustainedMinDuration {
		t.Fatalf("sustained signature fired too early, at %dms", evs[idx].atMs)
	}
	if b.downs <= 2*b.pairs {
		t.Fatalf("test data is meant to be dominated by autorepeat downs (downs=%d pairs=%d)", b.downs, b.pairs)
	}
}

// A few long holds with releases in between, no pause over razerGlitchMaxEventGap, is just a user (or a few presses): too few releases.
func TestRepeatedLongHoldsWithFewReleasesAreNotAGlitch(t *testing.T) {
	var b mediaKeyBurst
	if reason, idx := feedAll(&b, 1000, stuckKeyCycles(3, 4000)); idx >= 0 { // ~12.5s, 3 completed presses
		t.Fatalf("3 long holds must not count as the glitch (event %d): %s", idx, reason)
	}
}

// Real bursts from the 2026-12-06 log, produced by holding/tapping the capacitive volume buttons: they send repeated
// down/up pairs, with gaps of 31-62ms and presses of 31ms and up. None may ever count as the glitch.
var legitCapacitiveEpisodes = map[string][]razerTestEvent{
	"VOLUME_UP 19:32:13":   alternating(0, 250, 375, 531, 656, 765, 859, 984, 1062, 1156, 1234, 1328, 1421, 1484),
	"VOLUME_DOWN 19:37:24": alternating(0, 266, 313, 485, 547, 657, 750, 844, 907, 1000, 1032),
	"VOLUME_DOWN 19:37:40": alternating(0, 31, 141, 203, 344, 391, 531, 625, 766, 813, 938, 1016, 1125, 1188),
	"VOLUME_UP 19:37:41":   alternating(0, 140, 203, 312, 390, 484, 562, 656, 750, 828, 921, 1015),
	"VOLUME_DOWN 19:37:43": alternating(0, 94, 172, 266, 344, 406, 531, 641),
	"VOLUME_UP 19:37:44":   alternating(0, 125, 156, 281, 343, 437, 531, 656, 703),
	"VOLUME_DOWN 19:37:46": alternating(0, 125, 218, 312, 406, 500),
}

func TestLegitCapacitiveVolumeBurstsAreNotAGlitch(t *testing.T) {
	for name, evs := range legitCapacitiveEpisodes {
		var b mediaKeyBurst
		if reason, idx := feedAll(&b, 123456, evs); idx >= 0 {
			t.Errorf("legit burst %q must not count as the glitch (event %d): %s", name, idx, reason)
		}
	}
}

// A long legit burst with a couple of stray 1-tick presses must not count: the short presses must be at least half of the pairs.
func TestStrayShortPressesInALongBurstAreNotAGlitch(t *testing.T) {
	var evs []razerTestEvent
	var at uint32
	for i := 0; i < 10; i++ {
		dur := uint32(94)
		if i == 4 || i == 6 {
			dur = 16
		}
		evs = append(evs, razerTestEvent{atMs: at, down: true}, razerTestEvent{atMs: at + dur, down: false})
		at += dur + 94
	}
	var b mediaKeyBurst
	if reason, idx := feedAll(&b, 1000, evs); idx >= 0 {
		t.Fatalf("2 stray short presses among 10 must not count (event %d): %s", idx, reason)
	}
}

// The user's own deliberate fast triple tap (re-press gaps of 63 and 94ms) must not count outside the sensitive window.
func TestDeliberateFastTappingIsNotAGlitch(t *testing.T) {
	var b mediaKeyBurst
	if reason, idx := feedAll(&b, 0, episodeC); idx >= 0 {
		t.Fatalf("fast triple tap must not count as the glitch (event %d): %s", idx, reason)
	}
}

// A single short pair (seen right after resets) must never be enough.
func TestSinglePhantomPairIsHarmless(t *testing.T) {
	for _, evs := range [][]razerTestEvent{alternating(0, 15), alternating(0, 32), alternating(0, 47)} {
		var b mediaKeyBurst
		if reason, idx := feedAll(&b, 0, evs); idx >= 0 {
			t.Fatalf("a single phantom pair must not count as the glitch (event %d): %s", idx, reason)
		}
	}
}

func TestGapStartsANewBurst(t *testing.T) {
	var b mediaKeyBurst
	b.feed(1000, true)
	b.feed(1000+uint32(razerGlitchMaxEventGap/time.Millisecond)+1, true)
	if b.events() != 1 {
		t.Fatalf("the new burst must contain just the new event, has %d", b.events())
	}
}

func TestBackwardsTimestampStartsANewBurst(t *testing.T) {
	var b mediaKeyBurst
	b.feed(1000, true)
	b.feed(900, true)
	if b.events() != 1 {
		t.Fatalf("an event older than the previous one must start a new burst, burst has %d events", b.events())
	}
}

func TestTimestampWrapKeepsTheBurst(t *testing.T) {
	var b mediaKeyBurst
	b.feed(0xFFFFFF00, true)
	b.feed(0x10, false) // 272ms later, across the uint32 wrap
	if b.events() != 2 || b.duration() != 272*time.Millisecond {
		t.Fatalf("expected one 2-event burst of 272ms, got %d events over %v", b.events(), b.duration())
	}
}

func TestTraceString(t *testing.T) {
	var b mediaKeyBurst
	b.feed(5000, true)
	b.feed(5032, false)
	b.feed(5096, true)
	if got, want := b.traceString(), "D0 U32 D96"; got != want {
		t.Fatalf("trace = %q, want %q", got, want)
	}

	var c mediaKeyBurst
	for i := uint32(0); i < razerGlitchTraceMaxEvents+5; i++ {
		c.feed(i*10, i%2 == 0)
	}
	if !strings.Contains(c.traceString(), "+5 more events not traced") {
		t.Fatalf("expected the overflow note, got %q", c.traceString())
	}
}

func TestRazerResetLimiter(t *testing.T) {
	var l razerResetLimiter
	base := time.Now()
	for i := 0; i < razerGlitchStormMaxResets; i++ {
		if !l.allow(base.Add(time.Duration(i) * time.Second)) {
			t.Fatalf("attempt %d must be allowed", i)
		}
	}
	if l.allow(base.Add(razerGlitchStormWindow - time.Second)) {
		t.Fatal("an attempt beyond the limit within the window must be denied")
	}
	if !l.allow(base.Add(razerGlitchStormWindow)) {
		t.Fatal("once the oldest attempt left the window, a new one must be allowed")
	}
	if l.allow(base.Add(razerGlitchStormWindow)) {
		t.Fatal("but only one: the next-oldest attempt is still inside the window")
	}
}

func TestRazerMediaKeyIndex(t *testing.T) {
	for vk := uint32(wincoe.VK_VOLUME_DOWN); vk <= wincoe.VK_MEDIA_PLAY_PAUSE; vk++ {
		idx, ok := razerMediaKeyIndex(vk)
		if !ok || idx != int(vk-wincoe.VK_VOLUME_DOWN) {
			t.Fatalf("vk 0x%X: got (%d,%v)", vk, idx, ok)
		}
	}
	for _, vk := range []uint32{wincoe.VK_VOLUME_MUTE, wincoe.VK_MEDIA_PLAY_PAUSE + 1, 0, wincoe.VK_ESCAPE} {
		if _, ok := razerMediaKeyIndex(vk); ok {
			t.Fatalf("vk 0x%X must not be a watched media key", vk)
		}
	}
	if got := razerMediaKeyNames[wincoe.VK_VOLUME_UP-wincoe.VK_VOLUME_DOWN]; got != "VOLUME_UP" {
		t.Fatalf("name table misaligned: VK_VOLUME_UP maps to %q", got)
	}
}

func TestPickRazerResetTarget(t *testing.T) {
	if _, ok := pickRazerResetTarget(nil); ok {
		t.Fatal("empty list must report !ok")
	}
	hid := wincoe.DeviceInfo{InstanceID: `HID\VID_1532&PID_0109&MI_00\7&1234`}
	child := wincoe.DeviceInfo{InstanceID: `USB\VID_1532&PID_0109&MI_00\6&abcd`}
	composite := wincoe.DeviceInfo{InstanceID: `usb\vid_1532&pid_0109\5&ffff`}

	if got, _ := pickRazerResetTarget([]wincoe.DeviceInfo{hid, child, composite}); got != composite {
		t.Fatalf("expected the USB composite device, got %+v", got)
	}
	if got, _ := pickRazerResetTarget([]wincoe.DeviceInfo{hid, child}); got != hid {
		t.Fatalf("expected the first device as the fallback, got %+v", got)
	}
}

func equalVKs(a, b []uint16) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestCollectHeldKeys(t *testing.T) {
	down := map[uintptr]bool{
		'A': true, wincoe.VK_VOLUME_UP: true,
		wincoe.VK_SHIFT: true, wincoe.VK_LSHIFT: true,
		wincoe.VK_CONTROL: true, wincoe.VK_RCONTROL: true,
		wincoe.VK_LWIN:    true,
		wincoe.VK_LBUTTON: true, wincoe.VK_RBUTTON: true, wincoe.VK_MBUTTON: true,
		vkPacket: true, vkProcessKey: true,
	}
	queried := make(map[uintptr]bool)
	got := collectHeldKeys(func(vk uintptr) bool {
		queried[vk] = true
		return down[vk]
	})
	if want := []uint16{0x41, wincoe.VK_VOLUME_UP}; !equalVKs(got.Plain, want) {
		t.Errorf("Plain = %v, want %v", got.Plain, want)
	}
	if want := []uint16{wincoe.VK_LSHIFT, wincoe.VK_RCONTROL}; !equalVKs(got.Modifiers, want) {
		t.Errorf("Modifiers = %v, want %v (the generic Shift/Ctrl must be skipped)", got.Modifiers, want)
	}
	if want := []uint16{wincoe.VK_LWIN}; !equalVKs(got.Wins, want) {
		t.Errorf("Wins = %v, want %v", got.Wins, want)
	}
	for _, mouse := range []uintptr{wincoe.VK_LBUTTON, wincoe.VK_RBUTTON, wincoe.VK_MBUTTON} {
		if queried[mouse] {
			t.Errorf("mouse button 0x%X must never even be queried", mouse)
		}
	}
	if got.count() != 5 {
		t.Errorf("count = %d, want 5", got.count())
	}
	if none := collectHeldKeys(func(uintptr) bool { return false }); none.count() != 0 {
		t.Errorf("nothing held, got %+v", none)
	}
}

func TestIsExtendedKeyVK(t *testing.T) {
	for _, vk := range []uint16{0x21, 0x25, 0x28, vkSnapshot, vkInsert, vkDelete, wincoe.VK_LWIN, wincoe.VK_RWIN, vkApps, vkDivide, vkNumLock, wincoe.VK_RCONTROL, wincoe.VK_RMENU, wincoe.VK_VOLUME_UP, vkBrowserBack, vkLaunchApp2} {
		if !isExtendedKeyVK(vk) {
			t.Errorf("0x%02X must be extended", vk)
		}
	}
	for _, vk := range []uint16{'A', wincoe.VK_LCONTROL, wincoe.VK_LMENU, wincoe.VK_LSHIFT, wincoe.VK_RSHIFT, 0x20, 0x29, 0x70, 0xB8} {
		if isExtendedKeyVK(vk) {
			t.Errorf("0x%02X must not be extended", vk)
		}
	}
}

func TestKeyUpInputs(t *testing.T) {
	in := keyUpInputs([]uint16{'A', wincoe.VK_RMENU})
	if len(in) != 2 {
		t.Fatalf("got %d inputs", len(in))
	}
	for i, wantExt := range []bool{false, true} {
		if in[i].Type != wincoe.INPUT_KEYBOARD || in[i].Ki.DwExtraInfo != ourInputExtraInfoMarker {
			t.Errorf("input %d: type/marker wrong: %+v", i, in[i])
		}
		wantFlags := uint32(wincoe.KEYEVENTF_KEYUP)
		if wantExt {
			wantFlags |= wincoe.KEYEVENTF_EXTENDED
		}
		if in[i].Ki.DwFlags != wantFlags {
			t.Errorf("input %d: flags 0x%X, want 0x%X", i, in[i].Ki.DwFlags, wantFlags)
		}
	}
	if in[0].Ki.WVk != 'A' || in[1].Ki.WVk != wincoe.VK_RMENU {
		t.Errorf("wrong keys: %+v", in)
	}
}
