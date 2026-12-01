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
// "N events in a short window" (fine for a program that exits after 10 seconds, not for non-stop monitoring), it
// looks for a SUSTAINED burst, see mediaKeyBurst/looksLikeGlitch. Tune the constants below from the logged burst summaries.

const (
	// razerVendorProductID is matched (case-insensitively) against device instance IDs.
	razerVendorProductID = "VID_1532&PID_0109"

	// razerGlitchMaxEventGap: events of the same media key further apart than this start a new burst. Must exceed the
	// keyboard's slowest autorepeat interval (2.5 Hz = 400ms); the initial repeat delay (up to 1s) just starts a new burst.
	razerGlitchMaxEventGap = 500 * time.Millisecond

	// razerGlitchSustainedFor: a burst this long (with razerGlitchMinEvents) is the glitch. Nobody holds a media key this long on purpose.
	razerGlitchSustainedFor = 5 * time.Second

	// razerGlitchMinEvents: minimum key events (downs+ups) inside the burst; keeps slow repeat rates from qualifying.
	razerGlitchMinEvents = 30

	// razerGlitchFastMinReleases/razerGlitchFastSustainedFor: a held key never produces key-ups between its downs, so a
	// burst that contains this many releases is spam of a kind no held key can make, and needs less time to be believed.
	razerGlitchFastMinReleases  = 8
	razerGlitchFastSustainedFor = 2 * time.Second

	// razerGlitchLogBurstMinDuration: finished bursts at least this long that did NOT count as the glitch are logged,
	// to help tuning the thresholds.
	razerGlitchLogBurstMinDuration = 2 * time.Second

	// razerGlitchResetCooldown: minimum time between two reset attempts, so a persistent condition can't cause a reset loop.
	razerGlitchResetCooldown = 30 * time.Second
)

// razerGlitchFixEnabled gates the whole feature. Default false (zero value): the VID/PID above is specific to one
// keyboard model. Toggleable via systray; persisted like every other systray toggle (see persistedSettings).
var razerGlitchFixEnabled atomic.Bool

var (
	// lastRazerResetClaimUnixNano is the cooldown clock, claimed via rateLimitedLogDue (a generic "at most once per
	// duration, claimed atomically" gate, despite its name).
	lastRazerResetClaimUnixNano atomic.Int64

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

// mediaKeyBurst tracks one media key's current run of events, where consecutive events are at most
// razerGlitchMaxEventGap apart.
type mediaKeyBurst struct {
	started time.Time
	last    time.Time
	downs   uint64 // includes autorepeats
	ups     uint64
}

func (b *mediaKeyBurst) events() uint64 { return b.downs + b.ups }

func (b *mediaKeyBurst) duration() time.Duration { return b.last.Sub(b.started) }

// feed records one event at now. If the previous burst had already ended (gap too long) it is returned as finished
// (hadFinished=true) and a fresh burst is started with this event.
func (b *mediaKeyBurst) feed(now time.Time, isDown bool) (finished mediaKeyBurst, hadFinished bool) {
	if b.events() > 0 && now.Sub(b.last) > razerGlitchMaxEventGap {
		finished, hadFinished = *b, true
		*b = mediaKeyBurst{}
	}
	if b.events() == 0 {
		b.started = now
	}
	b.last = now
	if isDown {
		b.downs++
	} else {
		b.ups++
	}
	return finished, hadFinished
}

// looksLikeGlitch reports whether the burst is long and dense enough to be the glitch rather than a held/tapped key.
func (b *mediaKeyBurst) looksLikeGlitch() bool {
	if b.events() < razerGlitchMinEvents {
		return false
	}
	need := razerGlitchSustainedFor
	if b.ups >= razerGlitchFastMinReleases {
		need = razerGlitchFastSustainedFor
	}
	return b.duration() >= need
}

// describe renders the burst's numbers for the logs, which is also how you learn what the real glitch looks like.
func (b *mediaKeyBurst) describe() string {
	dur := b.duration()
	rate := 0.0
	if secs := dur.Seconds(); secs > 0 {
		rate = float64(b.events()) / secs
	}
	return fmt.Sprintf("%d downs + %d ups = %d events over %.2fs (%.1f events/s)", b.downs, b.ups, b.events(), dur.Seconds(), rate)
}

// observeRazerGlitchKey is keyboardProc's entry point into the glitch watcher. Purely passive: it never swallows
// or alters anything, and costs one atomic load plus a range check for every non-media key.
func observeRazerGlitchKey(vk uint32, wParam uintptr, flags uint32) {
	if !razerGlitchFixEnabled.Load() {
		return
	}
	idx, ok := razerMediaKeyIndex(vk)
	if !ok {
		return
	}
	if flags&wincoe.LLKHF_INJECTED != 0 {
		return // the glitch is the keyboard itself; injected media keys (remote tools, macros, ...) are never it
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
	finished, hadFinished := b.feed(time.Now(), isDown)
	if hadFinished && finished.duration() >= razerGlitchLogBurstMinDuration {
		logf("Razer glitch watcher: a %s burst ended without counting as the glitch: %s", razerMediaKeyNames[idx], finished.describe())
	}
	if !b.looksLikeGlitch() {
		return
	}
	summary := fmt.Sprintf("%s: %s", razerMediaKeyNames[idx], b.describe())
	*b = mediaKeyBurst{} // so the same spam isn't reported again, and again, until it ends
	onRazerGlitchDetected(summary)
}

// onRazerGlitchDetected runs on the hook thread: it only decides whether to react and, if so, hands the actual (slow)
// work to a goroutine.
func onRazerGlitchDetected(summary string) {
	if !rateLimitedLogDue(&lastRazerResetClaimUnixNano, razerGlitchResetCooldown) {
		logf("Razer glitch watcher: glitch seen again (%s) but a reset was already handled less than %v ago; ignoring", summary, razerGlitchResetCooldown)
		return
	}
	if !razerGlitchResetInFlight.CompareAndSwap(false, true) {
		logf("Razer glitch watcher: glitch seen again (%s) while a reset is still in progress; ignoring", summary)
		return
	}
	go runRazerGlitchRecovery(summary)
}

// runRazerGlitchRecovery logs, resets the keyboard (if elevated) and tells the user. Runs in its own goroutine,
// never on the hook or main thread: SetupDiCallClassInstaller can take seconds and broadcasts device-change messages.
func runRazerGlitchRecovery(summary string) {
	defer razerGlitchResetInFlight.Store(false)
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
	if !razerGlitchFixEnabled.Load() {
		return
	}
	if isAdmin {
		logf("Razer keyboard glitch fix %s: watching media keys for sustained spam, will reset the keyboard if it happens", when)
		return
	}
	logf("Razer keyboard glitch fix %s but %s isn't running as Administrator: a glitch will be detected and logged but the keyboard can't be reset (use runasadmin.bat)", when, selfName)
	showTrayInfo(selfName, "Razer glitch fix is on but not running as Administrator: it can only detect the glitch, not reset the keyboard.")
}

// razerGlitchFixMenuText is the systray item's text.
func razerGlitchFixMenuText() string {
	text := fmt.Sprintf("Watch for the Razer keyboard media-key spam glitch (%s) and reset the keyboard when it's detected (a media key spamming for %v+ counts)",
		razerVendorProductID, razerGlitchSustainedFor)
	if !isAdmin {
		text += " (you're not elevated: it can only detect and log it, resetting needs Administrator rights)"
	}
	return text
}