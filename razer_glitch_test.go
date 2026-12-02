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
func feedAll(b *mediaKeyBurst, base uint32, evs []razerTestEvent, sensitive bool) (reason string, idx int) {
	for i, e := range evs {
		b.feed(base+e.atMs, e.down)
		if r, ok := b.glitchReason(sensitive); ok {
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
	if reason, idx := feedAll(&b, 1000, holdEvents(514, 3000), true); idx >= 0 {
		t.Fatalf("a 3s hold must not count as the glitch (event %d): %s", idx, reason)
	}
}

func TestVeryLongHoldCountsAsStuckKey(t *testing.T) {
	var b mediaKeyBurst
	evs := holdEvents(514, 7000)
	reason, idx := feedAll(&b, 1000, evs, false)
	if idx < 0 {
		t.Fatal("a 7s key-up-less burst must count as the glitch")
	}
	if evs[idx].atMs < uint32(razerGlitchSustainedFor/time.Millisecond) {
		t.Fatalf("triggered too early, at +%dms: %s", evs[idx].atMs, reason)
	}
}

func TestSlowTappingIsNotAGlitch(t *testing.T) {
	var b mediaKeyBurst
	var evs []razerTestEvent
	for i := uint32(0); i < 40; i++ { // 40 taps, 250ms apart: 10s, 80 events, 40 ups
		evs = append(evs, razerTestEvent{atMs: i * 250, down: true}, razerTestEvent{atMs: i*250 + 100, down: false})
	}
	if reason, idx := feedAll(&b, 5000, evs, false); idx >= 0 {
		t.Fatalf("tapping must not count as the glitch (event %d): %s", idx, reason)
	}
}

func TestShortPressesAreAGlitch(t *testing.T) {
	var b mediaKeyBurst
	reason, idx := feedAll(&b, 0, alternating(0, 16, 500, 516), false)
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

	for _, sensitive := range []bool{false, true} {
		var b mediaKeyBurst
		if reason, idx := feedAll(&b, 1000, evs, sensitive); idx >= 0 {
			t.Fatalf("holding, releasing and holding again must not count as the glitch (sensitive=%v, event %d): %s", sensitive, idx, reason)
		}
		if b.shortPresses != 0 {
			t.Fatalf("a release after autorepeat downs must not be a short press, got %d (sensitive=%v)", b.shortPresses, sensitive)
		}
	}
}

func TestRapidRepressesAreAGlitch(t *testing.T) {
	var b mediaKeyBurst
	reason, idx := feedAll(&b, 0, alternating(0, 40, 70, 150, 180, 400), false)
	if idx < 0 || !strings.Contains(reason, "rapid re-presses") {
		t.Fatalf("repeated release+press within %v must count as the glitch, got idx=%d reason=%q", razerGlitchRepressMaxGap, idx, reason)
	}
}

func TestObservedGlitchEpisodes(t *testing.T) {
	for name, evs := range map[string][]razerTestEvent{"A": episodeA, "D": episodeD} {
		var b mediaKeyBurst
		if reason, idx := feedAll(&b, 123456, evs, false); idx < 0 {
			t.Errorf("episode %s must be detected even outside the sensitive window", name)
		} else {
			t.Logf("episode %s detected at event %d: %s", name, idx, reason)
		}
	}
}

func TestEpisodeBNeedsTheSensitiveWindow(t *testing.T) {
	var b mediaKeyBurst
	if reason, idx := feedAll(&b, 0, episodeB, false); idx >= 0 {
		t.Fatalf("episode B looks like human tapping, must not be detected outside the sensitive window (event %d): %s", idx, reason)
	}
	var s mediaKeyBurst
	if _, idx := feedAll(&s, 0, episodeB, true); idx != 5 {
		t.Fatalf("episode B must be detected at its 3rd release inside the sensitive window, got idx=%d", idx)
	}
}

// The user's own deliberate fast triple tap (re-press gaps of 63 and 94ms) must not count outside the sensitive window.
func TestDeliberateFastTappingIsNotAGlitch(t *testing.T) {
	var b mediaKeyBurst
	if reason, idx := feedAll(&b, 0, episodeC, false); idx >= 0 {
		t.Fatalf("fast triple tap must not count as the glitch (event %d): %s", idx, reason)
	}
}

// The single short pair seen right after resets must never be enough, not even in the sensitive window.
func TestPostResetPhantomPairIsHarmless(t *testing.T) {
	for _, evs := range [][]razerTestEvent{alternating(0, 15), alternating(0, 32), alternating(0, 47)} {
		var b mediaKeyBurst
		if reason, idx := feedAll(&b, 0, evs, true); idx >= 0 {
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

func TestRazerSensitiveWindow(t *testing.T) {
	razerSensitiveUntilUnixNano.Store(0)
	t.Cleanup(func() { razerSensitiveUntilUnixNano.Store(0) })

	if razerSensitiveNow() {
		t.Fatal("must not be sensitive before anything armed it")
	}
	armRazerSensitiveWindow(time.Hour, "test")
	if !razerSensitiveNow() {
		t.Fatal("must be sensitive right after arming")
	}
	armRazerSensitiveWindow(-time.Second, "test") // a window that already ended
	if razerSensitiveNow() {
		t.Fatal("an already-expired window must not count as sensitive")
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
