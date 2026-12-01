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

// alternating builds a strictly alternating down/up/down/up... sequence at the given offsets. The standalone tool
// didn't log which of the glitch's events were downs and which ups, so for the "observed episodes" below this
// alternation is a GUESS; the traces logged by the watcher itself will replace it.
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

func TestShortHoldIsNotAGlitch(t *testing.T) {
	var b mediaKeyBurst
	if reason, idx := feedAll(&b, 1000, holdEvents(514, 3000)); idx >= 0 {
		t.Fatalf("a 3s hold must not count as the glitch (event %d): %s", idx, reason)
	}
}

func TestVeryLongHoldCountsAsStuckKey(t *testing.T) {
	var b mediaKeyBurst
	evs := holdEvents(514, 7000)
	reason, idx := feedAll(&b, 1000, evs)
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
	if reason, idx := feedAll(&b, 5000, evs); idx >= 0 {
		t.Fatalf("tapping must not count as the glitch (event %d): %s", idx, reason)
	}
}

func TestRapidRepressesAreAGlitch(t *testing.T) {
	var b mediaKeyBurst
	reason, idx := feedAll(&b, 0, alternating(0, 40, 70, 150, 180, 400))
	if idx < 0 {
		t.Fatal("repeated release+press within 80ms must count as the glitch")
	}
	if !strings.Contains(reason, "rapid re-presses") {
		t.Fatalf("unexpected reason: %s", reason)
	}
}

// The glitch episodes seen in the standalone tool's logs (offsets in ms since the episode's first event), under the
// alternation guess described at alternating(). The 4th one (PREV_TRACK at 15:23:23.222: 0,480,592,632,648,672) is
// left out on purpose: under that guess it shows only one rapid re-press, so it would NOT be detected yet.
func TestObservedGlitchEpisodesAreDetected(t *testing.T) {
	episodes := map[string][]razerTestEvent{
		"PLAY_PAUSE 15:23:17": alternating(0, 32, 96, 456, 512, 592),
		"PREV_TRACK 15:14:19": alternating(0, 128, 152, 264, 304, 497),
		"PREV_TRACK 15:14:21": alternating(0, 17, 57, 556, 586, 617, 632),
	}
	for name, evs := range episodes {
		var b mediaKeyBurst
		if _, idx := feedAll(&b, 123456, evs); idx < 0 {
			t.Errorf("%s: expected to be detected", name)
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
