//go:build windows && amd64

package main

import (
	"testing"
	"time"

	"github.com/workturnedplay/wincoe"
)

// simulateMediaKeyHold feeds b autorepeat downs every `every` for `total`, returning when (if) it looked like the glitch.
func simulateMediaKeyHold(b *mediaKeyBurst, start time.Time, total, every time.Duration) (at time.Duration, triggered bool) {
	for el := time.Duration(0); el <= total; el += every {
		_, _ = b.feed(start.Add(el), true)
		if b.looksLikeGlitch() {
			return el, true
		}
	}
	return 0, false
}

func TestShortHoldIsNotAGlitch(t *testing.T) {
	var b mediaKeyBurst
	if at, triggered := simulateMediaKeyHold(&b, time.Now(), 3*time.Second, 33*time.Millisecond); triggered {
		t.Fatalf("a 3s hold must not count as the glitch, triggered at %v", at)
	}
}

func TestSustainedSpamIsAGlitch(t *testing.T) {
	var b mediaKeyBurst
	at, triggered := simulateMediaKeyHold(&b, time.Now(), 7*time.Second, 33*time.Millisecond)
	if !triggered {
		t.Fatal("7s of autorepeat-rate spam must count as the glitch")
	}
	if at < razerGlitchSustainedFor {
		t.Fatalf("triggered too early: %v < %v", at, razerGlitchSustainedFor)
	}
}

func TestFastAlternatingSpamIsAGlitchSooner(t *testing.T) {
	var b mediaKeyBurst
	start := time.Now()
	triggeredAt := time.Duration(-1)
	for i := 0; i < 200; i++ {
		el := time.Duration(i) * 40 * time.Millisecond
		_, _ = b.feed(start.Add(el), i%2 == 0)
		if b.looksLikeGlitch() {
			triggeredAt = el
			break
		}
	}
	if triggeredAt < 0 {
		t.Fatal("alternating down/up spam must count as the glitch")
	}
	if triggeredAt >= razerGlitchSustainedFor {
		t.Fatalf("alternating spam should be recognized via the fast path, but only at %v", triggeredAt)
	}
}

func TestHumanTappingIsNotAGlitch(t *testing.T) {
	var b mediaKeyBurst
	start := time.Now()
	for i := 0; i < 16; i++ { // 16 taps, 250ms apart, ~4s
		base := time.Duration(i) * 250 * time.Millisecond
		_, _ = b.feed(start.Add(base), true)
		_, _ = b.feed(start.Add(base+100*time.Millisecond), false)
		if b.looksLikeGlitch() {
			t.Fatalf("tapping must not count as the glitch (tap %d)", i)
		}
	}
}

func TestGapStartsANewBurst(t *testing.T) {
	var b mediaKeyBurst
	start := time.Now()
	if _, had := b.feed(start, true); had {
		t.Fatal("first event can't finish a previous burst")
	}
	finished, had := b.feed(start.Add(razerGlitchMaxEventGap+time.Millisecond), true)
	if !had || finished.events() != 1 {
		t.Fatalf("expected the 1-event burst to be reported as finished, got had=%v events=%d", had, finished.events())
	}
	if b.events() != 1 {
		t.Fatalf("the new burst must contain just the new event, has %d", b.events())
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