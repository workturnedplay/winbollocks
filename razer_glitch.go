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
	"errors"
	"fmt"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/sys/windows"

	"github.com/workturnedplay/wincoe"
)

// Razer keyboard "media key spam" glitch watcher/fixer, ported from the standalone razer-glitch-fixer.go.
//
// Some Razer keyboards (observed: VID_1532&PID_0109) occasionally start spamming a media key (eg. after resuming
// from Sleep or after the USB cable was fiddled with), as if it was held down, until the keyboard is re-enumerated.
// This watches for that, passively (nothing is ever swallowed), and restarts the device like `devcon restart` does,
// which needs Administrator rights.
//
// Telling the glitch from a legitimately held (or rapidly tapped) media key can't be done perfectly, since a held
// key's autorepeat looks like spam too; a false positive costs a needless ~second of dead keyboard. So instead of
// "N events in a short window" (fine for a program that exits after 10 seconds, not for non-stop monitoring: simply
// holding a key for 0.7s already produces that many events), it looks for things a held or tapped key doesn't do,
// see mediaKeyBurst.glitchReason. Observed so far: the glitch comes as short, irregular bursts of ~6 events within
// ~0.7s rather than as sustained spam, as strictly alternating down/up pairs (a held key sends only downs, except
// this keyboard's capacitive volume buttons, which when held or tapped fast ALSO send alternating down/up pairs
//  at ~5-8Hz, see TestLegitCapacitiveVolumeBursts), and it can
// come right back after a reset or a resume from sleep. The keyboard's media keys arrive here as INJECTED events
// (flags 0x11/0x91, presumably re-injected by Razer's software), so injected events must NOT be ignored. Tune the
// constants below from the logged burst traces.

const (
	// razerHookTick is the granularity of the hook's event timestamps (KBDLLHOOKSTRUCT.Time ticks in ~15.6ms steps, so
	// measured durations/gaps come out as 0, 15/16, 31/32, 47, 62, ...). The glitch's implausible presses/re-presses are
	// exactly 1 tick; this keyboard's own capacitive volume buttons, held or tapped, measured 2+ ticks (31ms and up).
	razerHookTick = 16 * time.Millisecond

	// razerVendorProductID is matched (case-insensitively) against device instance IDs.
	razerVendorProductID = "VID_1532&PID_0109"

	// razerGlitchMaxEventGap: events of the same media key further apart than this start a new burst. Must exceed the
	// ~500ms initial autorepeat delay (Windows allows up to 1s; such a hold's first down then just starts its own
	// burst) and the pauses of up to ~500ms seen INSIDE glitch episodes.
	razerGlitchMaxEventGap = 750 * time.Millisecond

	// razerGlitchRepressMaxGap/razerGlitchMinRapidRepresses: a key-down within razerGlitchRepressMaxGap of the key-up
	// right before it is a "rapid re-press" (the glitch's contact-bounce-like flicker); a human releasing and pressing
	// the same media key again that fast is very unlikely (deliberate fast tapping was measured at 63ms and up), and a
	// held key has no key-ups at all. This many of them within one burst count as the glitch.
	// UPDATE: this used to be 50ms, which wrongly flagged the capacitive volume buttons (a held one sends repeated down/up pairs,
	// with 31-62ms gaps measured), so now only a gap of a single hook tick counts, and only if such re-presses are at
	// least half of the burst's re-presses (see atLeastHalf).
	razerGlitchRepressMaxGap     = razerHookTick
	razerGlitchMinRapidRepresses = 2

	// razerGlitchShortPressMax/razerGlitchMinShortPresses: a key-up within razerGlitchShortPressMax of its own key-down
	// is a press too short for a finger. The hook's timestamps tick in ~15.6ms steps, so the 15-16ms presses in the
	// glitch's bursts really mean "under ~31ms", while the shortest human tap measured was 63ms. This many of them within
	// one burst count as the glitch.
	// UPDATE: this used to be 35ms, which also counted 2-tick (31ms) presses that the capacitive volume buttons produce
	// legitimately; now only 1-tick presses count, and only if they are at least half of the burst's completed presses.
	razerGlitchShortPressMax   = razerHookTick
	razerGlitchMinShortPresses = 2

	// razerGlitchSensitiveMinPairs: while "sensitive" (shortly after a keyboard reset or a resume from sleep, which is when
	// the glitch was observed to come, sometimes with ordinary-looking timing), this many press+release pairs within one
	// burst count as the glitch. A human can do that on purpose (skipping tracks), hence only in the sensitive window.
	// UPDATE: that ordinary-looking timing is indistinguishable from the user fast-tapping or holding a capacitive volume
	// button, and it made every false reset arm this window and cause more resets (a cascade, seen in the 2026-12-06 log),
	// so at least razerGlitchSensitiveMinShortPresses of those pairs must ALSO be too-short presses.
	razerGlitchSensitiveMinPairs        = 3
	razerGlitchSensitiveMinShortPresses = 1
	razerGlitchSensitiveAfterReset      = 5 * time.Second
	razerGlitchSensitiveAfterResume     = 30 * time.Second

	// razerGlitchSustainedFor/razerGlitchMinEvents: a burst without any key-up (what a held key looks like, and what a
	// "stuck down" key would look like) this long, with at least this many events, counts as the glitch too.
	// Nobody holds a media key this long on purpose. Key-up-less only: rapid tapping for this long must not count.
	razerGlitchSustainedFor = 5 * time.Second
	razerGlitchMinEvents    = 30

	// razerGlitchLogBurstMinEvents: finished bursts with at least this many events that did NOT count as the glitch
	// are logged (with their trace), to help tuning the thresholds.
	razerGlitchLogBurstMinEvents = 4

	// razerGlitchTraceMaxEvents caps how many events of one burst are remembered for the logs (the rest is only counted).
	razerGlitchTraceMaxEvents = 48

	// razerGlitchStormMaxResets/razerGlitchStormWindow: at most this many reset attempts per window, so a glitch
	// that a reset can't cure (or a false-positive loop) doesn't keep the keyboard permanently re-enumerating. There
	// is deliberately no cooldown beyond that: the glitch can come back right after a reset and then it should be reset again.
	razerGlitchStormMaxResets = 5
	razerGlitchStormWindow    = 60 * time.Second
)

// Static assertion: the reset limiter below needs at least one slot.
var _ = [razerGlitchStormMaxResets - 1]struct{}{}

// razerGlitchDetectEnabled gates the whole feature (watching the media keys, logging the glitch). Default false (zero value): the VID/PID above is specific to one
// keyboard model. Toggleable via systray; persisted like every other systray toggle (see persistedSettings), under the
// key "razerGlitchFixEnabled": that's its name from before the feature was split into detect and reset, kept so an existing settings file keeps its meaning.
var razerGlitchDetectEnabled atomic.Bool

// razerGlitchResetEnabled gates the reaction to a detected glitch: restarting the keyboard. Only consulted while razerGlitchDetectEnabled is on
// (the systray item is greyed out otherwise). Defaults to true (set in main.go's init()), which also preserves the old behavior for a settings
// file that predates this flag. Off means the glitch is only logged. Toggleable via systray; persisted like every other systray toggle.
var razerGlitchResetEnabled atomic.Bool

var (
	// razerGlitchResetInFlight is true while a recovery goroutine runs, so there is never more than one.
	razerGlitchResetInFlight atomic.Bool
)

// razerMediaKeyNames is indexed by (vk - wincoe.VK_VOLUME_DOWN); the media VKs are contiguous from VK_VOLUME_DOWN
// to VK_MEDIA_PLAY_PAUSE, in exactly this order. (VK_VOLUME_MUTE, 0xAD, is deliberately not watched, as in the original.)
var razerMediaKeyNames = [...]string{
	"VOLUME_DOWN",
	"VOLUME_UP",
	"MEDIA_NEXT_TRACK",
	"MEDIA_PREV_TRACK",
	"MEDIA_STOP",
	"MEDIA_PLAY_PAUSE",
}

// Static assertions: the names table must cover exactly VK_VOLUME_DOWN..VK_MEDIA_PLAY_PAUSE.
var (
	_ = [len(razerMediaKeyNames) - (wincoe.VK_MEDIA_PLAY_PAUSE - wincoe.VK_VOLUME_DOWN + 1)]struct{}{}
	_ = [(wincoe.VK_MEDIA_PLAY_PAUSE - wincoe.VK_VOLUME_DOWN + 1) - len(razerMediaKeyNames)]struct{}{}
)

// razerMediaBursts is the per-key burst state. Only ever touched by keyboardProc, ie. only by the hook thread, so
// it needs no synchronization.
var razerMediaBursts [len(razerMediaKeyNames)]mediaKeyBurst

// razerMediaKeyIndex maps a media VK to its index in razerMediaKeyNames/razerMediaBursts.
func razerMediaKeyIndex(vk uint32) (int, bool) {
	if vk < wincoe.VK_VOLUME_DOWN || vk >= uint32(wincoe.VK_VOLUME_DOWN+len(razerMediaKeyNames)) {
		return 0, false
	}
	return int(vk - wincoe.VK_VOLUME_DOWN), true
}

// razerTraceEvent is one remembered event of a burst, see mediaKeyBurst.trace.
type razerTraceEvent struct {
	offsetMs uint32 // since the burst's first event
	down     bool
}

// mediaKeyBurst tracks one media key's current run of events, where consecutive events are at most
// razerGlitchMaxEventGap apart.
//
// Times are the hook's own event timestamps (KBDLLHOOKSTRUCT.Time, in ms, wrapping after ~49 days, hence the uint32
// subtractions), not time.Now() at processing time: those would be skewed when the hook thread was stalled and then
// catches up with a backlog, which would make ordinary slow taps look like rapid re-presses.
type mediaKeyBurst struct {
	startedMs uint32
	lastMs    uint32
	lastDown  bool // whether the previous event was a key-down
	downs     int  // includes autorepeats
	ups       int

	// rapidRepresses counts key-downs that came within razerGlitchRepressMaxGap of the key-up right before them.
	rapidRepresses int

	// represses counts ALL key-downs that came right after a key-up (any gap), rapidRepresses' denominator, see atLeastHalf.
	represses int

	// pairs counts completed presses (a key-up right after a key-down); shortPresses those of them that lasted at most
	// razerGlitchShortPressMax, measured from the press's FIRST key-down (pressStartMs), not from the last autorepeat
	// down: releasing a held key comes ~0-16ms after its last autorepeat down, which is not a short press.
	pairs        int
	shortPresses int
	pressStartMs uint32

	trace  [razerGlitchTraceMaxEvents]razerTraceEvent
	traced int
}

func (b *mediaKeyBurst) events() int { return b.downs + b.ups }

// razerMsGap is the wrap-safe duration from earlierMs to laterMs; a laterMs that is actually earlier comes out as a
// huge gap, which is the safe answer (starts a new burst).
func razerMsGap(laterMs, earlierMs uint32) time.Duration {
	return time.Duration(laterMs-earlierMs) * time.Millisecond
}

// atLeastHalf reports whether part is at least half of whole. The glitch signatures (too-short presses, rapid
// re-presses) must dominate a burst, so that a long legit burst (eg. a held capacitive volume button) with a stray jitter
// or two in it isn't mistaken for the glitch.
func atLeastHalf(part, whole int) bool {
	return part*2 >= whole
}

func (b *mediaKeyBurst) duration() time.Duration { return razerMsGap(b.lastMs, b.startedMs) }

// endedBefore reports whether the burst is over by the time of an event at tMs (too long since its last event).
func (b *mediaKeyBurst) endedBefore(tMs uint32) bool {
	return b.events() > 0 && razerMsGap(tMs, b.lastMs) > razerGlitchMaxEventGap
}

// feed records one event at tMs. If the previous burst had already ended (gap too long) it is silently dropped
// and a fresh burst is started with this event; reporting finished bursts is sweepEndedRazerBursts's job.
func (b *mediaKeyBurst) feed(tMs uint32, isDown bool) {
	if b.endedBefore(tMs) {
		*b = mediaKeyBurst{}
	}
	if b.events() == 0 {
		b.startedMs = tMs
	} else if isDown {
		if !b.lastDown {
			b.represses++
			if razerMsGap(tMs, b.lastMs) <= razerGlitchRepressMaxGap {
				b.rapidRepresses++ // the previous event was a key-up, just a moment ago
			}
		}
	} else if b.lastDown {
		b.pairs++
		if razerMsGap(tMs, b.pressStartMs) <= razerGlitchShortPressMax {
			b.shortPresses++
		}
	}
	if isDown && (b.events() == 0 || !b.lastDown) {
		b.pressStartMs = tMs // a press starts at its first down; autorepeat downs (previous event also a down) don't restart it
	}
	if b.traced < len(b.trace) {
		b.trace[b.traced] = razerTraceEvent{offsetMs: tMs - b.startedMs, down: isDown}
		b.traced++
	}
	b.lastMs = tMs
	b.lastDown = isDown
	if isDown {
		b.downs++
	} else {
		b.ups++
	}
}

// glitchReason reports whether the burst is something a held or tapped key doesn't do, and why. sensitive is
// whether we're shortly after a keyboard reset/resume, see razerGlitchSensitiveMinPairs.
func (b *mediaKeyBurst) glitchReason(sensitive bool) (reason string, isGlitch bool) {
	if b.shortPresses >= razerGlitchMinShortPresses && atLeastHalf(b.shortPresses, b.pairs) {
		return fmt.Sprintf("%d implausibly short key presses (released within %v of being pressed)", b.shortPresses, razerGlitchShortPressMax), true
	}
	if b.rapidRepresses >= razerGlitchMinRapidRepresses && atLeastHalf(b.rapidRepresses, b.represses) {
		return fmt.Sprintf("%d rapid re-presses (pressed again within %v of being released)", b.rapidRepresses, razerGlitchRepressMaxGap), true
	}
	if sensitive && b.pairs >= razerGlitchSensitiveMinPairs && b.shortPresses >= razerGlitchSensitiveMinShortPresses {
		return fmt.Sprintf("%d press+release pairs (%d of them too short) in one burst shortly after a keyboard reset/resume", b.pairs, b.shortPresses), true
	}
	if b.ups == 0 && b.events() >= razerGlitchMinEvents && b.duration() >= razerGlitchSustainedFor {
		return fmt.Sprintf("a burst without any key-up lasting %.1fs (a held key would have been released by now)", b.duration().Seconds()), true
	}
	return "", false
}

// traceString renders the remembered events as eg. "D0 U32 D96": D=down, U=up, ms since the burst's first event.
func (b *mediaKeyBurst) traceString() string {
	var sb strings.Builder
	for i := 0; i < b.traced; i++ {
		if i > 0 {
			sb.WriteByte(' ')
		}
		kind := 'U'
		if b.trace[i].down {
			kind = 'D'
		}
		fmt.Fprintf(&sb, "%c%d", kind, b.trace[i].offsetMs)
	}
	if more := b.events() - b.traced; more > 0 {
		fmt.Fprintf(&sb, " ...(+%d more events not traced)", more)
	}
	return sb.String()
}

// describe renders the burst's numbers and trace for the logs, which is also how you learn what the real glitch looks like.
func (b *mediaKeyBurst) describe() string {
	dur := b.duration()
	rate := 0.0
	if secs := dur.Seconds(); secs > 0 {
		rate = float64(b.events()) / secs
	}
	return fmt.Sprintf("%d downs + %d ups = %d events over %.2fs (%.1f events/s), %d rapid re-press(es) of %d, %d short press(es) of %d pair(s); trace: %s",
		b.downs, b.ups, b.events(), dur.Seconds(), rate, b.rapidRepresses, b.represses, b.shortPresses, b.pairs, b.traceString())
}

// razerResetLimiter allows at most razerGlitchStormMaxResets reset attempts per razerGlitchStormWindow (sliding).
// Not synchronized: only used from the hook thread (see onRazerGlitchDetected).
type razerResetLimiter struct {
	times [razerGlitchStormMaxResets]time.Time
	next  int
}

// allow reports whether an attempt at now is allowed and, if so, records it.
func (l *razerResetLimiter) allow(now time.Time) bool {
	// The slot about to be overwritten holds the oldest of the last N attempts.
	if oldest := l.times[l.next]; !oldest.IsZero() && now.Sub(oldest) < razerGlitchStormWindow {
		return false
	}
	l.times[l.next] = now
	l.next = (l.next + 1) % len(l.times)
	return true
}

var (
	// razerGlitchEpoch is bumped by the recovery goroutine once a reset attempt is over, see syncRazerGlitchEpoch.
	razerGlitchEpoch atomic.Uint64

	// The rest is only touched from the hook thread.
	razerSeenEpoch             uint64
	razerResets                razerResetLimiter
	razerResetLimitNoticeShown bool

	// lastRazerGlitchSuppressedLogTime rate-limits the "glitch seen but ignored" log lines.
	lastRazerGlitchSuppressedLogTime atomic.Int64
)

// razerSensitiveUntilUnixNano is when the "sensitive" window (see razerGlitchSensitiveMinPairs) ends. Written from the
// recovery goroutine and the main thread, read by the hook thread.
var razerSensitiveUntilUnixNano atomic.Int64

// armRazerSensitiveWindow makes the detector more sensitive for the next d, because the glitch was observed to
// come back right after a keyboard reset and after a resume from sleep. why is only used in the log.
func armRazerSensitiveWindow(d time.Duration, why string) {
	razerSensitiveUntilUnixNano.Store(time.Now().Add(d).UnixNano())
	logf("Razer glitch watcher: more sensitive for the next %v (%s)", d, why)
}

// razerSensitiveNow reports whether the sensitive window is currently open.
func razerSensitiveNow() bool {
	return time.Now().UnixNano() < razerSensitiveUntilUnixNano.Load()
}

// WM_POWERBROADCAST and the two PBT_ values meaning "the machine just woke up", see onPowerBroadcast.
const (
	WM_POWERBROADCAST     = 0x0218
	pbtAPMResumeSuspend   = 0x0007
	pbtAPMResumeAutomatic = 0x0012
)

// onPowerBroadcast is wndProc's handler for WM_POWERBROADCAST (main thread): a resume from sleep opens the sensitive
// window, since that's when the glitch was seen to come (the keyboard re-enumerates, seconds after the resume).
func onPowerBroadcast(wParam uintptr) {
	switch wParam {
	case pbtAPMResumeSuspend, pbtAPMResumeAutomatic:
		if razerGlitchDetectEnabled.Load() {
			armRazerSensitiveWindow(razerGlitchSensitiveAfterResume, "resumed from sleep")
		}
	}
}

// syncRazerGlitchEpoch forgets all partial bursts if a reset happened since the last event: whatever was seen before
// it (including the trailing events of the very glitch that caused it) says nothing about the keyboard afterwards.
func syncRazerGlitchEpoch() {
	if cur := razerGlitchEpoch.Load(); cur != razerSeenEpoch {
		razerSeenEpoch = cur
		for i := range razerMediaBursts {
			razerMediaBursts[i] = mediaKeyBurst{}
		}
	}
}

// sweepEndedRazerBursts reports (log) and forgets the bursts that are over by the time of an event at nowMs. Called on
// every key event, not just media keys, so a finished burst is reported promptly instead of only when that same
// media key happens to be pressed again.
func sweepEndedRazerBursts(nowMs uint32) {
	for i := range razerMediaBursts {
		b := &razerMediaBursts[i]
		if !b.endedBefore(nowMs) {
			continue
		}
		if b.events() >= razerGlitchLogBurstMinEvents {
			logf("Razer glitch watcher: a %s burst ended without counting as the glitch: %s", razerMediaKeyNames[i], b.describe())
		}
		*b = mediaKeyBurst{}
	}
}

// observeRazerGlitchKey is keyboardProc's entry point into the glitch watcher. Purely passive: it never swallows
// or alters anything, and costs one atomic load for every key while the feature is off, and (on top of that) an epoch
// check and a sweep over a handful of small structs while it's on.
func observeRazerGlitchKey(vk uint32, wParam uintptr, eventTimeMs uint32) {
	if !razerGlitchDetectEnabled.Load() {
		return
	}
	// Injected events are deliberately NOT ignored: this keyboard's media keys arrive injected (flags 0x11/0x91).
	// Our own injections never get here, keyboardProc filters those out by ourInputExtraInfoMarker first.
	syncRazerGlitchEpoch()
	sweepEndedRazerBursts(eventTimeMs)

	idx, ok := razerMediaKeyIndex(vk)
	if !ok {
		return
	}
	var isDown bool
	switch wParam {
	case wincoe.WM_KEYDOWN, wincoe.WM_SYSKEYDOWN:
		isDown = true
	case wincoe.WM_KEYUP, wincoe.WM_SYSKEYUP:
		isDown = false
	default:
		return
	}

	b := &razerMediaBursts[idx]
	b.feed(eventTimeMs, isDown)
	reason, isGlitch := b.glitchReason(razerSensitiveNow())
	if !isGlitch {
		return
	}
	summary := fmt.Sprintf("%s: %s; %s", razerMediaKeyNames[idx], reason, b.describe())
	*b = mediaKeyBurst{} // so the same spam isn't reported again, and again, until it ends
	onRazerGlitchDetected(summary)
}

// onRazerGlitchDetected runs on the hook thread: it only decides whether to react and, if so, hands the actual (slow)
// work to a goroutine.
func onRazerGlitchDetected(summary string) {
	if !razerGlitchResetEnabled.Load() {
		// Detect-only mode: the burst was already cleared by observeRazerGlitchKey, so this is logged once per detected burst, not repeatedly.
		logf("Razer keyboard glitch detected (%s) but resetting the keyboard is turned off in the systray; not resetting", summary)
		return
	}
	if !razerGlitchResetInFlight.CompareAndSwap(false, true) {
		if rateLimitedLogDue(&lastRazerGlitchSuppressedLogTime, time.Second) {
			logf("Razer glitch watcher: glitch seen again (%s) while a reset is still in progress; ignoring (log rate-limited to 1/sec)", summary)
		}
		return
	}
	if !razerResets.allow(time.Now()) {
		razerGlitchResetInFlight.Store(false)
		if rateLimitedLogDue(&lastRazerGlitchSuppressedLogTime, time.Second) {
			logf("Razer glitch watcher: glitch seen again (%s) but %d reset attempts were already made within the last %v; not resetting again for now (log rate-limited to 1/sec)",
				summary, razerGlitchStormMaxResets, razerGlitchStormWindow)
		}
		if !razerResetLimitNoticeShown {
			razerResetLimitNoticeShown = true
			showTrayInfo(selfName, fmt.Sprintf("Razer keyboard glitch keeps coming back (%d resets within %v already); pausing resets for a while.", razerGlitchStormMaxResets, razerGlitchStormWindow))
		}
		return
	}
	razerResetLimitNoticeShown = false
	go runRazerGlitchRecovery(summary)
}

// runRazerGlitchRecovery logs, resets the keyboard (if elevated) and tells the user. Runs in its own goroutine,
// never on the hook or main thread: SetupDiCallClassInstaller can take seconds and broadcasts device-change messages.
func runRazerGlitchRecovery(summary string) {
	defer razerGlitchResetInFlight.Store(false)
	defer razerGlitchEpoch.Add(1) // runs before the in-flight flag is cleared (LIFO); makes the hook thread forget the pre-reset bursts, see syncRazerGlitchEpoch
	defer func() {
		if r := recover(); r != nil {
			logf("CRITICAL: panic in the Razer glitch recovery goroutine, recovered: %v\n%s", r, debug.Stack())
		}
	}()

	logf("Razer keyboard glitch detected (%s)", summary)
	if !isAdmin {
		logf("Razer keyboard glitch NOT reset: %s isn't running as Administrator, which restarting a device requires (use runasadmin.bat)", selfName)
		showTrayInfo(selfName, "Razer keyboard glitch detected but it can't be reset: not running as Administrator.")
		return
	}

	start := time.Now()
	if err := resetRazerKeyboard(); err != nil {
		logf("Razer keyboard reset failed after %v: %v", time.Since(start), err)
		showTrayInfo(selfName, "Razer keyboard glitch detected but the reset failed (see the log).")
		return
	}
	resetKeyboardStateAfterDeviceReset()
	armRazerSensitiveWindow(razerGlitchSensitiveAfterReset, "the glitch was seen to come back right after a reset")
	logf("Razer keyboard reset done in %v; the glitch should be cleared.", time.Since(start))
	showTrayInfo(selfName, "Razer keyboard glitch detected; the keyboard was reset.")
}

// resetKeyboardStateAfterDeviceReset clears the keyboard-derived gesture flags: the device vanished and came back, so
// a key-up we were still waiting for (eg. the Win key's, see winGestureUsed) may never arrive, and left stuck they
// would misfire against some later, unrelated key event.
func resetKeyboardStateAfterDeviceReset() {
	winGestureUsed.Store(false)
	escDownSwallowed.Store(false)
}

// isRazerKeyboardInstanceID reports whether a device instance ID belongs to the watched keyboard.
func isRazerKeyboardInstanceID(instanceID string) bool {
	return strings.Contains(strings.ToUpper(instanceID), razerVendorProductID)
}

// pickRazerResetTarget prefers the USB composite device (a real power-cycle of the whole keyboard) over its
// per-interface "MI_xx" children and the HID nodes; failing that, the first device. ok is false for an empty list.
func pickRazerResetTarget(devices []wincoe.DeviceInfo) (target wincoe.DeviceInfo, ok bool) {
	if len(devices) == 0 {
		return wincoe.DeviceInfo{}, false
	}
	for _, d := range devices {
		upper := strings.ToUpper(d.InstanceID)
		if strings.HasPrefix(upper, `USB\`+razerVendorProductID) && !strings.Contains(upper, "MI_") {
			return d, true
		}
	}
	return devices[0], true
}

// resetRazerKeyboard finds the keyboard and restarts it, like `devcon restart`.
func resetRazerKeyboard() error {
	devices, err := wincoe.FindPresentDevices(isRazerKeyboardInstanceID)
	if err != nil {
		return fmt.Errorf("failed to list Razer devices: %w", err)
	}
	target, ok := pickRazerResetTarget(devices)
	if !ok {
		return fmt.Errorf("no present device matching %s found: %w", razerVendorProductID, wincoe.ErrDeviceNotFound)
	}
	logf("Restarting Razer device %q (%s), out of %d matching device node(s)", target.Name, target.InstanceID, len(devices))

	if restartErr := wincoe.RestartDevice(target.InstanceID); restartErr != nil {
		if errors.Is(restartErr, windows.ERROR_ACCESS_DENIED) {
			return fmt.Errorf("class installer reset of %q denied, Administrator rights are required: %w", target.InstanceID, restartErr)
		}
		return fmt.Errorf("class installer reset of %q failed: %w", target.InstanceID, restartErr)
	}
	return nil
}

// logRazerGlitchFixState logs what the feature will do, and warns (log + tray) when it can only detect, not reset.
// when is only used in the messages.
func logRazerGlitchFixState(when string) {
	if !razerGlitchDetectEnabled.Load() {
		return
	}
	if !razerGlitchResetEnabled.Load() {
		logf("Razer keyboard glitch detection %s: watching media keys for the glitch's signature, but resetting the keyboard is turned off, so a glitch will only be logged", when)
		return
	}
	if isAdmin {
		logf("Razer keyboard glitch fix %s: watching media keys for the glitch's signature (too-short presses, rapid re-presses, several taps, some too short, right after a reset/resume, or a long burst without any key-up), will reset the keyboard if it happens", when)
		return
	}
	logf("Razer keyboard glitch fix %s but %s isn't running as Administrator: a glitch will be detected and logged but the keyboard can't be reset (use runasadmin.bat)", when, selfName)
	showTrayInfo(selfName, "Razer glitch fix is on but not running as Administrator: it can only detect the glitch, not reset the keyboard.")
}

// razerGlitchDetectMenuText is the detection systray item's text.
func razerGlitchDetectMenuText() string {
	return fmt.Sprintf("Watch for the Razer keyboard media-key spam glitch (%s) and log it when it's detected (%d+ presses under %v, or %d+ re-presses within %v of a release, in a burst where they're at least half of the presses; %d+ taps incl. %d+ under %v within %v of a reset or %v of a resume; or held without any release for %v+)",
		razerVendorProductID, razerGlitchMinShortPresses, razerGlitchShortPressMax, razerGlitchMinRapidRepresses, razerGlitchRepressMaxGap,
		razerGlitchSensitiveMinPairs, razerGlitchSensitiveMinShortPresses, razerGlitchShortPressMax, razerGlitchSensitiveAfterReset, razerGlitchSensitiveAfterResume, razerGlitchSustainedFor)
}

// razerGlitchResetMenuText is the reset systray item's text; the item is greyed out while detection is off.
func razerGlitchResetMenuText() string {
	text := "Also reset (restart) the Razer keyboard when the glitch is detected (off = only log it)"
	if !isAdmin {
		text += " (you're not elevated: it can only detect and log it, resetting needs Administrator rights)"
	}
	return text
}
