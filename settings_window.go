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
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/workturnedplay/wincoe"
)

// The SETTINGS WINDOW: every boolean setting of persistedSettings as a word-wrapped checkbox, grouped in titled
// frames, in a resizable window with a vertical scrollbar (always shown), opened from the systray menu.
// Nothing changes until Apply. Cancel puts back what was there when the window was opened (even what was applied
// since) and closes it. Defaults only ticks the built-in defaults, Apply still has to be pressed. Closing it any other
// way (title bar X, Alt+F4, Esc) with unapplied changes asks first. Its position and size are not persisted: register
// it with the window position memory (winkey+LMB drag, then RMB) if that's wanted.
//
// Window tree: the window > [the viewport (owns the scrollbar) > the canvas (as tall as the content, moved to
// scroll) > the checkboxes] + the three buttons and the scroll hint between them. The group frames are painted by the
// canvas itself. Colors and dark mode are in settings_theme.go.
//
// Everything here runs on the MAIN thread only.

const (
	settingsWindowClassName = selfName + "SettingsClass"
	settingsPanelClassName  = selfName + "SettingsPanelClass"

	// settingsWindowTitle never changes (eg. no "unsaved" marker): window position memory rules match it.
	settingsWindowTitle = selfName + " settings"

	settingsIDApply         = 1001
	settingsIDCancel        = 1002
	settingsIDDefaults      = 1003
	settingsIDFirstCheckbox = 2000
)

// Sizes at 96 DPI, see (*settingsWindow).px.
const (
	settingsDefaultDPI uint32 = 96

	settingsInitialWidth  int32 = 760
	settingsMinWidth      int32 = 560 // leaves room for the scroll hint between the buttons
	settingsMinHeight     int32 = 240
	settingsMargin        int32 = 10 // around the group frames and the buttons
	settingsPadding       int32 = 10 // inside a group frame
	settingsItemSpacing   int32 = 6
	settingsGroupSpacing  int32 = 8
	settingsTitleGap      int32 = 4 // the break of the frame's top line on each side of its title
	settingsButtonWidth   int32 = 100
	settingsButtonHeight  int32 = 28
	settingsScrollLine    int32 = 40
	settingsCheckboxInset int32 = 24 // the check glyph and its gap: what a checkbox's text can't use, rounded up
	settingsMinItemHeight int32 = 20
	settingsItemSlack     int32 = 4
)

// Virtual keys and window messages wincoe doesn't define (more virtual keys are in razer_glitch.go).
const (
	vkTab   = 0x09
	vkSpace = 0x20
	vkNext  = 0x22 // PageDown
	vkEnd   = 0x23
	vkHome  = 0x24
	vkLeft  = 0x25 // vkLeft..vkDown (0x25-0x28) are the four arrows

	wmActivate = 0x0006
	waInactive = 0
)

// settingsTitleFlags is how group titles are laid out, both when painted and when measured.
const settingsTitleFlags = wincoe.DT_WORDBREAK | wincoe.DT_NOPREFIX

const (
	settingsGlyphGap   int32 = 4 // between a custom drawn check glyph and its text
	settingsHintTopGap int32 = 6

	// settingsSlowLayout is how long a relayout may take before it's logged.
	settingsSlowLayout = 8 * time.Millisecond
)

var lastSlowSettingsLayoutLogTime atomic.Int64

// settingsScrollKeys are the keys that scroll the content, with the scrollbar request each one stands for.
var settingsScrollKeys = map[uintptr]uintptr{
	vkPrior: wincoe.SB_PAGEUP,
	vkNext:  wincoe.SB_PAGEDOWN,
	vkHome:  wincoe.SB_TOP,
	vkEnd:   wincoe.SB_BOTTOM,
}

/* ---------------- What is shown ---------------- */

// settingEnabledFunc says whether a checkbox is enabled, given the (not necessarily applied) value of every setting.
type settingEnabledFunc func(value func(*atomic.Bool) bool) bool

// requiresSetting enables a checkbox only while v is ticked.
func requiresSetting(v *atomic.Bool) settingEnabledFunc {
	return func(value func(*atomic.Bool) bool) bool { return value(v) }
}

type settingsItem struct {
	v           *atomic.Bool
	label       string
	enabledWhen settingEnabledFunc // nil: always enabled
}

type settingsGroup struct {
	title string
	items []settingsItem
}

// settingsGroups lists what the settings window shows. Every entry of persistedSettings must appear exactly once
// (a test checks it). A function, not a variable, because some texts depend on what was detected at startup.
func settingsGroups() []settingsGroup {
	var missedGestureRecoveryText string
	if isAdmin {
		// Ordinary windows can no longer outrank us once elevated (High IL), so
		// this now only matters for the rarer System-integrity foreground
		// windows. Not greyed out: that edge case is uncommon but real, and the
		// IL comparison in winEventProc already makes this a no-op otherwise.
		missedGestureRecoveryText = "Recover winkey+LMB/RMB gestures missed while switching focus from a higher-integrity window (you're elevated, so this now only matters for rarer System-integrity windows)"
	} else {
		missedGestureRecoveryText = "Recover winkey+LMB/RMB gestures missed while switching focus from a higher-integrity window (e.g. Task Manager) (you're not elevated)"
	}

	var vmDetectText string
	if isVirtualized {
		vmDetectText = fmt.Sprintf("Detect virtualization and default Shift-mirror resize off accordingly (currently detected: %s)", virtualizationEvidence)
	} else {
		vmDetectText = "Detect virtualization and default Shift-mirror resize off accordingly (none currently detected)"
	}

	var shiftMirrorText string
	if isEffectivelyVirtualized() {
		shiftMirrorText = "Shift-held resize cursor-warp accelerator (defaulted OFF: virtualization detected; host may fight the warp and instantly shrink the window)"
	} else {
		shiftMirrorText = "Shift-held resize cursor-warp accelerator (warps cursor to the opposite edge/corner mid-resize; ignored in center zone)"
	}

	memoryOn := requiresSetting(&windowMemoryEnabled)

	return []settingsGroup{
		{title: "Moving windows (winkey+LMB)", items: []settingsItem{
			{v: &focusOnDrag, label: "Activate(aka focus) window when moved if not in focus."},
			// if !focusOnDrag.Load() { //XXX:actually don't, because if it's focused, we can bring it to front
			// 	bringToFrontOnDragFlags |= MF_DISABLED | MF_GRAYED
			// }
			{v: &bringToFrontOnDrag, label: "Bring already-focused(!) window to front of Z-order when starting a drag/move gesture (useful after winkey+MMB sent it to back)"},
			{v: &syncMoveEnabled, label: "Use synchronous SetWindowPos for window moves (off = async: never blocks us on a busy target, e.g. regedit's Find while searching; on = never lags behind but a busy target can stall our main thread)"},
			{v: &ratelimitOnMove, label: "Rate-limit window moves(by 5x, uses less CPU but looks choppier so ur subconscious will hate it)"},
			// Disable (grey) the "Log rate of moves" item when rate-limit is off
			{v: &shouldLogDragRate, label: "Log rate of moves(only if rate-limit above is enabled)", enabledWhen: requiresSetting(&ratelimitOnMove)},
		}},
		{title: "Resizing windows (winkey+RMB)", items: []settingsItem{
			{v: &focusOnResize, label: "Activate(aka focus) window when a resize gesture starts if not already in focus."},
			{v: &bringToFrontOnResize, label: "Bring already-focused(!) window to front of Z-order when starting a resize gesture (independent of the same option for drag/move above)"},
			{v: &asyncResize, label: "Use Async Window Positioning for Resizing(bugged for unresizable windows - it moves them)(don't use this)"},
			{v: &allowShiftHeldBeforeResizeGesture, label: "Allow Shift held before Win+RMB to start resize (shift+winkey+RMB; corners start mirrored from opposite edge)"},
			{v: &shiftMirrorResizeEnabled, label: shiftMirrorText},
			{v: &virtualizationDetectionEnabled, label: vmDetectText},
			{v: &radialCenterResizeEnabled, label: "Center-zone radial resize (distance grows; hold Shift to shrink; applies on Shift press/release even without mouse move)"},
			{v: &immediateOverlayRepaint, label: "Force immediate repaint of the resize overlay (avoids freezing if dragging at a certain constant rate), if off, it repaints when target window repaints"},
		}},
		{title: "Both moving and resizing", items: []settingsItem{
			{v: &asyncFlowControlEnabled, label: "Async moves/resizes: allow only one outstanding move/resize per window, newest position wins (stops slow-repainting windows, e.g. Windows Firewall console, from lagging seconds behind the cursor)",
				enabledWhen: func(value func(*atomic.Bool) bool) bool { return !value(&syncMoveEnabled) || value(&asyncResize) }},
			{v: &paintGateEnabled, label: "Wait for the target's own repaint (from the previous move/resize) to finish before the next one (stops repaint flashing/lag on slow-repainting windows; async moves/resizes need the option above too)"},
			{v: &requireWinDownHeldDuringGesture, label: "Require holding down WinKey while performing the gesture(move/resize) - if not you'll hit edge cases"}, //such as(not anymore this): if you do Winkey+L to lock, then release winkey and LMB(or RMB if resize) then you unlock, the gesture is still in effect(if this is false); actually not anymore now that I got lock/unlock hooks and I reset when winkey+L locks !
			{v: &coalesceMoveResizeEvents, label: "Coalesce Move/Resize (ignores queue history to keep drag responsive), if off it's rate-limited to 60fps"},
			{v: &snapToEdgesEnabled, label: fmt.Sprintf("Snap window edges to the monitor's work-area edges (within %dpx) while moving/resizing", snapToEdgesThresholdPx)},
		}},
		{title: "Focusing windows", items: []settingsItem{
			{v: &doLMBClick2FocusAsFallback, label: "Fallback: Use Left Mouse Click to focus (Warning: will click underlying UI elements).",
				enabledWhen: func(value func(*atomic.Bool) bool) bool { return value(&focusOnDrag) || value(&focusOnResize) }},
			{v: &useThreadAttachInputForFocus, label: "(dontuse)Use AttachThreadInput before attempting any window focus (else focus stealing prevention might happen)"},
		}},
		{title: "Send to back (winkey+MMB) and bring back (winkey+shift+MMB)", items: []settingsItem{
			//ie. the meaning of winkey+shift+MMB changes when this is true!
			{v: &unfocusSentToBackWindow, label: "Switch the focus from the sent-to-back window(but can bring it back with winkey+shift+MMB) to whichever window is now on top"},
			{v: &bringToFrontOnBackgroundClick, label: "Bring backgrounded-but-focused window(ie. winkey+MMB -ed one) to front on LMB/MMB/RMB click"},
			{v: &minimizeWhenCantSendToBack, label: "If winkey+MMB can't send a window to the very back by any method (eg. Task Manager OG), minimize it instead (winkey+shift+MMB un-minimizes it again while winkey is still held)"},
		}},
		{title: "Elevated and fullscreen windows", items: []settingsItem{
			{v: &missedGestureRecoveryEnabled, label: missedGestureRecoveryText},
			{v: &injectButtonUpOnMissedGestureRecovery, label: "(dontuse)On missed-gesture recovery, inject a button-release early (Warning: will click LMB or RMB eg. console-paste unexpectedly)",
				enabledWhen: requiresSetting(&missedGestureRecoveryEnabled)},
			{v: &bypassGesturesWhenFullscreen, label: bypassFullscreenMenuText},
			{v: &allowZOrderGesturesOnFullscreen, label: "Still allow winkey+MMB (send to back) and winkey+shift+MMB (bring back) on fullscreen windows (only matters while the option above is on; winkey+LMB move and winkey+RMB resize stay refused there)",
				enabledWhen: requiresSetting(&bypassGesturesWhenFullscreen)},
		}},
		{title: "Window position memory", items: []settingsItem{
			{v: &windowMemoryEnabled, label: "Remember the position, size and maximized/minimized state of the windows you registered (winkey+LMB drag, then RMB) and put them back when they appear (off = stops it as soon as applied)"},
			{v: &windowMemoryTrackMaximized, label: "Window memory: restore a remembered maximized state (off = such a window is restored as a normal one)", enabledWhen: memoryOn},
			{v: &windowMemoryTrackMinimized, label: "Window memory: restore a remembered minimized state (off by default: re-minimizing windows at startup would hide them)", enabledWhen: memoryOn},
			{v: &windowMemoryTrackDuplicates, label: "Window memory: remember identical windows (eg. two Notepads) separately, one spot each (off = a rule remembers one window only)", enabledWhen: memoryOn},
			{v: &windowMemoryRememberMoves, label: "Window memory: remember where you move/resize registered windows (off = only the place they had when registered is remembered and restored whenever they appear; to remember a new place, un-register and register the window again)", enabledWhen: memoryOn},
			{v: &windowMemoryRestoreAtStartup, label: "Window memory: also put the windows that are already open when winbollocks starts (or this feature is switched on) back at their remembered place (off = they are left where they are)", enabledWhen: memoryOn},
			{v: &windowMemoryRestoreRematched, label: "Window memory: also put a window back at its remembered place when it matches its rule again after its title changed away and back (off = it is left where it is; a window that appears new is always restored)", enabledWhen: memoryOn},
		}},
		{title: "Razer keyboard glitch", items: []settingsItem{
			{v: &razerGlitchDetectEnabled, label: razerGlitchDetectMenuText()},
			{v: &razerGlitchResetEnabled, label: razerGlitchResetMenuText(), enabledWhen: requiresSetting(&razerGlitchDetectEnabled)},
		}},
		{title: "Logging", items: []settingsItem{
			{v: &disableFileLogging, label: "Stop logging to file (console/devbuild output, if any, is unaffected)"},
		}},
	}
}

/* ---------------- Applying values ---------------- */

// settingValues is a set of wanted values, by setting.
type settingValues map[*atomic.Bool]bool

// settingsSnapshot is what Cancel puts back.
type settingsSnapshot struct {
	values settingValues
	// overrides are the one-run command line overrides in force at the time, see persistedSetting.skip.
	overrides map[*atomic.Bool]func() bool
}

func takeSettingsSnapshot() settingsSnapshot {
	snap := settingsSnapshot{
		values:    make(settingValues, len(persistedSettings)),
		overrides: make(map[*atomic.Bool]func() bool),
	}
	for i := range persistedSettings {
		s := &persistedSettings[i]
		snap.values[s.v] = s.v.Load()
		if s.skip != nil && s.skip() {
			snap.overrides[s.v] = s.skip
		}
	}
	return snap
}

// applySettingValues makes the live settings equal to wanted (settings not in it are left alone), persists them all
// in one write, so that a change survives an unclean exit (crash, kill, power loss) just as reliably as a clean one,
// and runs what a change needs done. restoreOverrides (may be nil) puts command line overrides back in force, for
// Cancel. Returns how many settings changed (an override that was only put back counts too).
func applySettingValues(wanted settingValues, restoreOverrides map[*atomic.Bool]func() bool) int {
	var names []string
	changed := make(map[*atomic.Bool]bool)
	for i := range persistedSettings {
		s := &persistedSettings[i]
		value, ok := wanted[s.v]
		if !ok {
			continue
		}
		override, had := restoreOverrides[s.v]
		// An override that an earlier Apply ended must come back even if the value is the wanted one already (toggled
		// off, applied, toggled on again, applied, then Cancel), else the file would keep the overriding value.
		reinstate := had && s.skip == nil
		differs := s.v.Load() != value
		if !differs && !reinstate {
			continue
		}
		if differs {
			s.v.Store(value)
			changed[s.v] = true
		}
		names = append(names, s.name)
		if had {
			s.skip = override
		} else if s.skip != nil && s.skip() {
			// The user just deliberately toggled a setting that an explicit
			// command-line flag was overriding for this run: that's now a real
			// choice and must be persisted like any other, so end the one-run
			// override (valueToPersist then returns the live value).
			s.skip = nil
		}
	}
	if len(names) == 0 {
		return 0
	}
	saveSettings("user changed " + strings.Join(names, ", "))
	runSettingSideEffects(changed)
	return len(names)
}

// runSettingSideEffects does what has to happen after the settings in changed got new values.
func runSettingSideEffects(changed map[*atomic.Bool]bool) {
	// If the user just turned logging ON, flush out old state
	// so the very first log statement starts fresh!
	turnedRateLoggingOn := changed[&shouldLogDragRate] && shouldLogDragRate.Load() // When turning ON
	turnedRateLimitOff := changed[&ratelimitOnMove] && !ratelimitOnMove.Load()
	if turnedRateLoggingOn || turnedRateLimitOff {
		resetDragRateState()
	}
	if changed[&razerGlitchDetectEnabled] || changed[&razerGlitchResetEnabled] {
		logRazerGlitchFixState("was changed via the settings window")
	}
	if changed[&windowMemoryEnabled] {
		applyWindowMemoryEnabled()
	}
}

/* ---------------- Layout (pure) ---------------- */

// settingsLayoutMetrics are the (already DPI scaled) distances layoutSettings uses.
type settingsLayoutMetrics struct {
	Margin       int32
	Padding      int32
	ItemSpacing  int32
	GroupSpacing int32
}

type settingsGroupSizes struct {
	TitleWidth, TitleHeight int32
	ItemHeights             []int32
	ItemWidths              []int32 // parallel to ItemHeights; an item without one gets the full width
}

type settingsGroupRects struct {
	Frame wincoe.RECT
	Title wincoe.RECT // sits on the frame's top line
}

type settingsLayout struct {
	Groups []settingsGroupRects
	Items  []wincoe.RECT // every group's items, in order
	Height int32
}

// settingsItemWidth is how wide a checkbox is in a canvas width pixels wide.
func settingsItemWidth(width int32, m settingsLayoutMetrics) int32 {
	return max(width-2*(m.Margin+m.Padding), 1)
}

// layoutSettings places the groups and their items top to bottom in a canvas width pixels wide.
func layoutSettings(width int32, m settingsLayoutMetrics, groups []settingsGroupSizes) settingsLayout {
	var out settingsLayout
	itemWidth := settingsItemWidth(width, m)
	left := m.Margin + m.Padding
	y := m.Margin
	for gi, g := range groups {
		if gi > 0 {
			y += m.GroupSpacing
		}
		title := wincoe.RECT{Left: left, Top: y, Right: left + min(g.TitleWidth, itemWidth), Bottom: y + g.TitleHeight}
		frameTop := y + g.TitleHeight/2
		y += g.TitleHeight
		for i, h := range g.ItemHeights {
			y += m.ItemSpacing
			right := left + itemWidth
			if i < len(g.ItemWidths) {
				right = left + max(min(g.ItemWidths[i], itemWidth), 1)
			}
			out.Items = append(out.Items, wincoe.RECT{Left: left, Top: y, Right: right, Bottom: y + h})
			y += h
		}
		y += m.Padding
		out.Groups = append(out.Groups, settingsGroupRects{
			Frame: wincoe.RECT{Left: m.Margin, Top: frameTop, Right: max(width-m.Margin, m.Margin+1), Bottom: y},
			Title: title,
		})
	}
	out.Height = y + m.Margin
	return out
}

// settingsWindowPlacement centers a wantW x wantH window in work, never bigger than work, so that all of it (the
// scrollbar and the title bar included) is on screen.
func settingsWindowPlacement(work wincoe.RECT, wantW, wantH int32) wincoe.RECT {
	workW, workH := toInt32Clamped(rectW(work)), toInt32Clamped(rectH(work))
	w, h := max(min(wantW, workW), 0), max(min(wantH, workH), 0)
	left, top := work.Left+(workW-w)/2, work.Top+(workH-h)/2
	return wincoe.RECT{Left: left, Top: top, Right: left + w, Bottom: top + h}
}

/* ---------------- The window ---------------- */

type settingsControl struct {
	item settingsItem
	hwnd windows.Handle

	extent wrappedExtent // of the label
	placed wincoe.RECT   // where the checkbox was last moved to
}

type settingsWindow struct {
	hwnd, viewport, canvas           windows.Handle
	applyBtn, cancelBtn, defaultsBtn windows.Handle

	hintLabel windows.Handle // says that there is more to scroll to
	hintText  string         // what hintLabel shows

	palette       settingsPalette
	brushes       settingsBrushes
	checkboxTheme windows.Handle  // theme data for the custom drawn checkboxes, 0 until needed
	titleExtents  []wrappedExtent // of the group titles
	lineHeight    int32           // of one line of text

	font windows.Handle // 0: the controls use the system font
	dpi  uint32         // 0 until known

	groups   []settingsGroup
	controls []settingsControl // the groups' items, in order

	layout         settingsLayout
	measuredWidth  int32 // the canvas width layout was made for, 0: it has to be redone
	viewportHeight int32
	scrollPos      int32
	wheelAccum     int32 // what is left of wheel movements too small to scroll a whole pixel

	snapshot   settingsSnapshot
	confirming bool // the "close without applying?" box is up
}

var (
	// settingsUI is the open settings window, nil if there is none. Main thread only.
	settingsUI *settingsWindow

	settingsWndProcCallback   uintptr // created once: callbacks are never freed
	registeredSettingsClasses = make(map[string]bool)
)

// isInternalOwnWindow reports whether hwnd is one of our own windows that the user doesn't think of as a window
// (tray, overlays, menus, message boxes): all of ours except the settings window.
func isInternalOwnWindow(hwnd windows.Handle) bool {
	if !isOwnWindow(hwnd) {
		return false
	}
	class, res := wincoe.GetClassName(hwnd)
	if res.Failed() {
		return true // can't tell: leave it alone
	}
	return class != settingsWindowClassName
}

func registerSettingsClasses() error {
	if settingsWndProcCallback == 0 {
		settingsWndProcCallback = windows.NewCallback(settingsWndProc)
	}
	cursor, cursorRes := wincoe.LoadCursor(0, wincoe.IDC_ARROW)
	if cursorRes.Failed() {
		logf("registerSettingsClasses: LoadCursor(IDC_ARROW) failed, continuing without a class cursor: %v", cursorRes.Err)
	}
	icon, iconRes := wincoe.LoadIconByID(selfHInstance, 1 /*#1 resource!*/)
	if iconRes.Failed() {
		logf("registerSettingsClasses: LoadIcon failed, continuing with the default icon: %v", iconRes.Err)
	}
	classes := [...]struct {
		name  string
		color windows.Handle
		icon  windows.Handle
	}{
		{settingsWindowClassName, wincoe.COLOR_BTNFACE, icon},
		{settingsPanelClassName, wincoe.COLOR_WINDOW, 0},
	}
	for _, c := range classes {
		if registeredSettingsClasses[c.name] {
			continue
		}
		wc := wincoe.WNDCLASSEX{
			LpfnWndProc:   settingsWndProcCallback,
			HInstance:     selfHInstance,
			HCursor:       cursor,
			HIcon:         c.icon,
			HbrBackground: c.color + 1, // the documented "system color + 1" form of a class brush
			LpszClassName: mustUTF16(c.name),
		}
		wc.CbSize = uint32(unsafe.Sizeof(wc))
		if res := wincoe.RegisterClassEx(&wc); res.Failed() {
			return fmt.Errorf("registerSettingsClasses: RegisterClassEx(%q) failed: %w", c.name, res.Err)
		}
		registeredSettingsClasses[c.name] = true
	}
	return nil
}

// createSettingsHWND creates one window of the settings window's tree, to be sized later.
func createSettingsHWND(exStyle uint32, class, text string, style uint32, x, y int32, parent windows.Handle, id int) (windows.Handle, error) {
	res := wincoe.CreateWindowEx(exStyle, mustUTF16(class), mustUTF16(text), style, x, y, 0, 0, parent,
		windows.Handle(uintptr(id)), // #nosec G115 -- the ids are small positive constants; for a child window hMenu is its id
		selfHInstance, nil)
	if res.Failed() {
		return 0, fmt.Errorf("createSettingsHWND: CreateWindowEx(class %q, id %d) failed: %w", class, id, res.Err)
	}
	return windows.Handle(res.R1), nil
}

func moveSettingsHWND(hwnd windows.Handle, r wincoe.RECT) {
	if res := wincoe.SetWindowPos(hwnd, 0, r.Left, r.Top, r.Right-r.Left, r.Bottom-r.Top,
		wincoe.SWP_NOZORDER|wincoe.SWP_NOACTIVATE); res.Failed() {
		logf("moveSettingsHWND: SetWindowPos(HWND=0x%X) failed: %v", hwnd, res.Err)
	}
}

func invalidateSettingsHWND(hwnd windows.Handle) {
	if res := wincoe.InvalidateRect(hwnd, nil, true); res.Failed() {
		logf("invalidateSettingsHWND: InvalidateRect(HWND=0x%X) failed: %v", hwnd, res.Err)
	}
}

func focusSettingsHWND(hwnd windows.Handle) {
	if hwnd == 0 {
		return
	}
	if res := wincoe.SetFocus(hwnd); res.Failed() {
		logf("focusSettingsHWND: SetFocus(HWND=0x%X) failed: %v", hwnd, res.Err)
	}
}

// workAreaAtCursor returns the work area of the monitor the cursor is on (or nearest to): where the window pops up.
func workAreaAtCursor() (wincoe.RECT, error) {
	var pt wincoe.POINT
	if res := wincoe.GetCursorPos(&pt); res.Failed() {
		return wincoe.RECT{}, fmt.Errorf("workAreaAtCursor: GetCursorPos failed: %w", res.Err)
	}
	mons, err := currentMonitorGeometries()
	if err != nil {
		return wincoe.RECT{}, fmt.Errorf("workAreaAtCursor: %w", err)
	}
	rect, ok := monitorRectForRect(wincoe.RECT{Left: pt.X, Top: pt.Y, Right: pt.X, Bottom: pt.Y}, mons)
	i := slices.IndexFunc(mons, func(m monitorGeometry) bool { return m.Rect == rect })
	if !ok || i < 0 {
		return wincoe.RECT{}, fmt.Errorf("workAreaAtCursor: no monitor at (%d,%d): %w", pt.X, pt.Y, errNoMonitors)
	}
	if err := validateRect(mons[i].Work); err != nil {
		return wincoe.RECT{}, fmt.Errorf("workAreaAtCursor: %w", err)
	}
	return mons[i].Work, nil
}

// showSettingsWindow opens the settings window, or brings the open one to the front. It reports whether the window
// is there now (if not, the caller still has to take care of the focus).
func showSettingsWindow() bool {
	if w := settingsUI; w != nil {
		w.bringToFront()
		return true
	}
	if err := openSettingsWindow(); err != nil {
		logf("showSettingsWindow: %v", err)
		showTrayInfo(selfName, truncateRunes(fmt.Sprintf("Can't open the settings window: %v", err), noticeMaxRunes))
		return false
	}
	return true
}

func openSettingsWindow() (retErr error) {
	if err := registerSettingsClasses(); err != nil {
		return fmt.Errorf("openSettingsWindow: %w", err)
	}
	work, err := workAreaAtCursor()
	if err != nil {
		fallback, ok := monitorWorkAreaFor(loadMainMsgHwnd())
		if !ok {
			return fmt.Errorf("openSettingsWindow: %w", err)
		}
		logf("openSettingsWindow: using the work area of the main window's monitor instead: %v", err)
		work = fallback
	}

	w := &settingsWindow{groups: settingsGroups(), snapshot: takeSettingsSnapshot()}
	settingsUI = w
	defer func() {
		if retErr != nil {
			w.destroy()
		}
	}()

	w.hwnd, err = createSettingsHWND(wincoe.WS_EX_CONTROLPARENT, settingsWindowClassName, settingsWindowTitle,
		wincoe.WS_OVERLAPPEDWINDOW|wincoe.WS_CLIPCHILDREN, work.Left, work.Top, 0, 0)
	if err != nil {
		return fmt.Errorf("openSettingsWindow: %w", err)
	}
	dpi, dpiRes := wincoe.GetDpiForWindow(w.hwnd)
	if dpiRes.Failed() {
		logf("openSettingsWindow: GetDpiForWindow failed, assuming %d: %v", settingsDefaultDPI, dpiRes.Err)
		dpi = settingsDefaultDPI
	}
	w.dpi = dpi
	if err = w.createChildren(); err != nil {
		return fmt.Errorf("openSettingsWindow: %w", err)
	}
	if err = w.rebuildFont(); err != nil {
		logf("openSettingsWindow: continuing with the system font: %v", err)
	}
	if err = w.applyTheme(currentSettingsPalette()); err != nil { // before it is shown, so it doesn't flash light
		logf("openSettingsWindow: continuing with the default look: %v", err)
	}
	w.loadValues(w.snapshot.values)
	if err = w.placeInitial(work); err != nil {
		return fmt.Errorf("openSettingsWindow: %w", err)
	}

	_ = wincoe.ShowWindow(w.hwnd, wincoe.SW_SHOWNORMAL) // return value is only the prior visibility state
	if !wincoe.IsWindowVisible(w.hwnd) || wincoe.IsIconic(w.hwnd) || isMaximized(w.hwnd) {
		// The very first ShowWindow call of a process takes the launcher's STARTUPINFO instead of its argument (eg. a
		// shortcut set to "Run: minimized", or a hidden launch). A second one is honoured.
		_ = wincoe.ShowWindow(w.hwnd, wincoe.SW_SHOWNORMAL)
	}
	setForegroundWindow(w.hwnd, "openSettingsWindow: SetForegroundWindow failed")
	if len(w.controls) > 0 {
		focusSettingsHWND(w.controls[0].hwnd)
	}
	// Our WinEvent hook skips our own process, so window position memory has to be told.
	w.reportWinEvent(wincoe.EVENT_OBJECT_SHOW)
	return nil
}

func (w *settingsWindow) createChildren() error {
	const panelStyle = wincoe.WS_CHILD | wincoe.WS_VISIBLE | wincoe.WS_CLIPCHILDREN
	var err error
	w.viewport, err = createSettingsHWND(wincoe.WS_EX_CONTROLPARENT, settingsPanelClassName, "", panelStyle|wincoe.WS_VSCROLL, 0, 0, w.hwnd, 0)
	if err != nil {
		return fmt.Errorf("createChildren: viewport: %w", err)
	}
	w.canvas, err = createSettingsHWND(wincoe.WS_EX_CONTROLPARENT, settingsPanelClassName, "", panelStyle, 0, 0, w.viewport, 0)
	if err != nil {
		return fmt.Errorf("createChildren: canvas: %w", err)
	}

	const controlStyle = wincoe.WS_CHILD | wincoe.WS_VISIBLE | wincoe.WS_TABSTOP
	for _, g := range w.groups {
		for _, item := range g.items {
			// No BS_NOTIFY: with it a double-click is reported as BN_DOUBLECLICKED, which may cost the second toggle.
			// Without it a double-click is just another click. Keyboard focus changes are followed in settingsDialogMessage.
			hwnd, createErr := createSettingsHWND(0, "BUTTON", menuEscape(item.label),
				controlStyle|wincoe.BS_AUTOCHECKBOX|wincoe.BS_MULTILINE|wincoe.BS_TOP,
				0, 0, w.canvas, settingsIDFirstCheckbox+len(w.controls))
			if createErr != nil {
				return fmt.Errorf("createChildren: checkbox %q: %w", item.label, createErr)
			}
			w.controls = append(w.controls, settingsControl{item: item, hwnd: hwnd})
		}
	}

	// Creation order is the Tab order: keep it the same as the visual order.
	buttons := [...]struct {
		hwnd *windows.Handle
		text string
		id   int
	}{
		{&w.defaultsBtn, "Defaults", settingsIDDefaults},
		{&w.applyBtn, "Apply", settingsIDApply},
		{&w.cancelBtn, "Cancel", settingsIDCancel},
	}
	for _, b := range buttons {
		*b.hwnd, err = createSettingsHWND(0, "BUTTON", b.text, controlStyle|wincoe.BS_PUSHBUTTON, 0, 0, w.hwnd, b.id)
		if err != nil {
			return fmt.Errorf("createChildren: button %q: %w", b.text, err)
		}
	}
	w.hintLabel, err = createSettingsHWND(0, "STATIC", "", wincoe.WS_CHILD|wincoe.WS_VISIBLE|wincoe.SS_CENTER|wincoe.SS_NOPREFIX,
		0, 0, w.hwnd, 0)
	if err != nil {
		return fmt.Errorf("createChildren: scroll hint: %w", err)
	}
	return nil
}

// px scales a 96 DPI size to the window's DPI.
func (w *settingsWindow) px(v int32) int32 {
	return toInt32Clamped(int64(v) * int64(w.dpi) / int64(settingsDefaultDPI))
}

func (w *settingsWindow) barHeight() int32 {
	return w.px(settingsButtonHeight) + 2*w.px(settingsMargin)
}

// rebuildFont (re)creates the message box font for the current DPI and gives it to every control.
func (w *settingsWindow) rebuildFont() error {
	ncm, res := wincoe.GetNonClientMetricsForDpi(w.dpi)
	if res.Failed() {
		return fmt.Errorf("rebuildFont: reading the non-client metrics for DPI %d failed: %w", w.dpi, res.Err)
	}
	font, fontRes := wincoe.CreateFontIndirect(&ncm.LfMessageFont)
	if fontRes.Failed() {
		return fmt.Errorf("rebuildFont: CreateFontIndirect failed: %w", fontRes.Err)
	}
	old := w.font
	w.font = font
	w.measuredWidth = 0
	w.titleExtents = nil // measured with the old font
	for i := range w.controls {
		w.controls[i].extent = wrappedExtent{}
	}
	w.closeCheckboxTheme() // its sizes are those of the old DPI
	for _, hwnd := range w.controlHWNDs() {
		_ = wincoe.SendMessage(hwnd, wincoe.WM_SETFONT, uintptr(font), 1)
	}
	deleteGDIObject(old)
	return nil
}

// controlHWNDs lists every control of the window: the buttons, the scroll hint and the checkboxes.
func (w *settingsWindow) controlHWNDs() []windows.Handle {
	// Preallocate exact backing-array capacity to avoid slice growth on append.
	out := make([]windows.Handle, 4, 4+len(w.controls))
	out[0] = w.defaultsBtn
	out[1] = w.applyBtn
	out[2] = w.cancelBtn
	out[3] = w.hintLabel
	for _, c := range w.controls {
		out = append(out, c.hwnd)
	}
	return out
}

// deleteGDIObject deletes a font or a brush, 0 is ignored.
func deleteGDIObject(object windows.Handle) {
	if object == 0 {
		return
	}
	if res := wincoe.GdiDeleteObject(object); res.Failed() {
		logf("deleteGDIObject: DeleteObject(0x%X) failed: %v", object, res.Err)
	}
}

// placeInitial sizes the window to fit its content (as far as work allows) and centers it in work.
func (w *settingsWindow) placeInitial(work wincoe.RECT) error {
	width := w.px(settingsInitialWidth)
	// First at full height, which lays the content out at its final width and thereby says how tall it is.
	moveSettingsHWND(w.hwnd, settingsWindowPlacement(work, width, toInt32Clamped(rectH(work))))
	w.layoutWindow()

	var outer, client wincoe.RECT
	if res := wincoe.GetWindowRect(w.hwnd, &outer); res.Failed() {
		return fmt.Errorf("placeInitial: GetWindowRect failed: %w", res.Err)
	}
	if res := wincoe.GetClientRect(w.hwnd, &client); res.Failed() {
		return fmt.Errorf("placeInitial: GetClientRect failed: %w", res.Err)
	}
	nonClientHeight := toInt32Clamped(rectH(outer) - rectH(client))
	moveSettingsHWND(w.hwnd, settingsWindowPlacement(work, width, w.layout.Height+w.barHeight()+nonClientHeight))
	w.layoutWindow()
	return nil
}

// layoutWindow places the viewport and the buttons in the window, then lays the content out.
func (w *settingsWindow) layoutWindow() {
	if w.viewport == 0 || w.canvas == 0 || w.cancelBtn == 0 {
		return // still being created
	}
	var client wincoe.RECT
	if res := wincoe.GetClientRect(w.hwnd, &client); res.Failed() {
		logf("settings window: layoutWindow: GetClientRect failed: %v", res.Err)
		return
	}
	cw, ch := client.Right, client.Bottom
	if cw <= 0 || ch <= 0 {
		return // minimized
	}
	m, bw, bh := w.px(settingsMargin), w.px(settingsButtonWidth), w.px(settingsButtonHeight)
	viewportBottom := max(ch-w.barHeight(), 0)
	moveSettingsHWND(w.viewport, wincoe.RECT{Right: cw, Bottom: viewportBottom})

	y := viewportBottom + m
	button := func(x int32) wincoe.RECT { return wincoe.RECT{Left: x, Top: y, Right: x + bw, Bottom: y + bh} }
	cancelX := max(cw-m-bw, m+2*(bw+m)) // never on top of the other two
	moveSettingsHWND(w.defaultsBtn, button(m))
	moveSettingsHWND(w.applyBtn, button(cancelX-m-bw))
	moveSettingsHWND(w.cancelBtn, button(cancelX))
	hintLeft := m + bw + m
	moveSettingsHWND(w.hintLabel, wincoe.RECT{Left: hintLeft, Top: viewportBottom + w.px(settingsHintTopGap), Right: max(cancelX-m-bw-m, hintLeft), Bottom: ch})
	for _, hwnd := range [...]windows.Handle{w.defaultsBtn, w.applyBtn, w.cancelBtn, w.hintLabel} {
		invalidateSettingsHWND(hwnd)
	}
	invalidateSettingsHWND(w.hwnd)
	w.layoutContent()
}

func (w *settingsWindow) layoutMetrics() settingsLayoutMetrics {
	return settingsLayoutMetrics{
		Margin:       w.px(settingsMargin),
		Padding:      w.px(settingsPadding),
		ItemSpacing:  w.px(settingsItemSpacing),
		GroupSpacing: w.px(settingsGroupSpacing),
	}
}

// wrappedExtent remembers one word-wrapped measurement. Wrapping is greedy, so every width between the widest line
// and the width measured at gives the same lines: within that range there is nothing to measure again.
type wrappedExtent struct {
	measuredAt, width, height int32
}

func (e wrappedExtent) validFor(maxWidth int32) bool {
	return e.height > 0 && maxWidth >= e.width && maxWidth <= e.measuredAt
}

// extentOf is the size text needs within maxWidth: from cache if that is still right, else measured on hdc (0: no DC
// could be had) and, if that isn't possible, estimated.
func extentOf(hdc windows.Handle, cache *wrappedExtent, text string, maxWidth int32, flags uint32) (width, height int32) {
	if cache.validFor(maxWidth) {
		return cache.width, cache.height
	}
	if hdc != 0 {
		measuredW, measuredH, err := measureTextOnDC(hdc, text, maxWidth, flags)
		if err == nil {
			*cache = wrappedExtent{measuredAt: maxWidth, width: measuredW, height: measuredH}
			return measuredW, measuredH
		}
		logf("settings window: couldn't measure a text, estimating its size instead: %v", err)
	}
	return estimateNoticeTextSize(text, maxWidth)
}

// measureGroups sizes every title and checkbox for a canvas width pixels wide, all with one DC.
func (w *settingsWindow) measureGroups(width int32, m settingsLayoutMetrics) []settingsGroupSizes {
	itemWidth := settingsItemWidth(width, m)
	textWidth := max(itemWidth-w.px(settingsCheckboxInset), 1)
	if len(w.titleExtents) != len(w.groups) {
		w.titleExtents = make([]wrappedExtent, len(w.groups))
	}
	var sizes []settingsGroupSizes
	measureAll := func(hdc windows.Handle) {
		sizes = make([]settingsGroupSizes, len(w.groups))
		if hdc != 0 {
			if _, lineHeight, err := measureTextOnDC(hdc, "Ag", itemWidth, wincoe.DT_SINGLELINE); err != nil {
				logf("settings window: couldn't measure the line height: %v", err)
			} else {
				w.lineHeight = lineHeight
			}
		}
		next := 0 // index into w.controls, which are in the order of the groups' items
		for gi, g := range w.groups {
			sizes[gi].TitleWidth, sizes[gi].TitleHeight = extentOf(hdc, &w.titleExtents[gi], g.title, itemWidth, settingsTitleFlags)
			for _, item := range g.items {
				if next >= len(w.controls) {
					logf("settings window: BUG: more items than the %d controls", len(w.controls))
					return
				}
				c := &w.controls[next]
				next++
				usedWidth, h := extentOf(hdc, &c.extent, menuEscape(item.label), textWidth, wincoe.DT_WORDBREAK)
				sizes[gi].ItemHeights = append(sizes[gi].ItemHeights, max(h+w.px(settingsItemSlack), w.px(settingsMinItemHeight)))
				// only as wide as its text needs: a checkbox whose wrapping didn't change then needn't be moved
				sizes[gi].ItemWidths = append(sizes[gi].ItemWidths, usedWidth+w.px(settingsCheckboxInset))
			}
		}
	}
	err := withWindowDC(w.canvas, w.font, func(hdc windows.Handle) error {
		measureAll(hdc)
		return nil
	})
	if err != nil {
		logf("settings window: measureGroups: %v", err)
		if sizes == nil {
			measureAll(0)
		}
	}
	return sizes
}

// placeControls moves the checkboxes whose place changed, without painting in between, and repaints once. It
// returns how many were moved.
func (w *settingsWindow) placeControls(previousFrames []settingsGroupRects) int {
	var moved []int
	for i := range w.controls {
		if i >= len(w.layout.Items) {
			logf("settings window: BUG: %d controls but only %d laid out", len(w.controls), len(w.layout.Items))
			break
		}
		if w.controls[i].placed != w.layout.Items[i] {
			moved = append(moved, i)
		}
	}
	if len(moved) == 0 {
		if !slices.Equal(previousFrames, w.layout.Groups) {
			invalidateSettingsHWND(w.canvas)
		}
		return 0
	}
	_ = wincoe.SendMessage(w.canvas, wincoe.WM_SETREDRAW, 0, 0)
	for _, i := range moved {
		moveSettingsHWND(w.controls[i].hwnd, w.layout.Items[i])
		w.controls[i].placed = w.layout.Items[i]
	}
	_ = wincoe.SendMessage(w.canvas, wincoe.WM_SETREDRAW, 1, 0)
	redrawSettingsHWND(w.canvas)
	return len(moved)
}

// layoutContent word-wraps everything for the viewport's width (only if that changed) and updates the scrolling.
func (w *settingsWindow) layoutContent() {
	var view wincoe.RECT
	if res := wincoe.GetClientRect(w.viewport, &view); res.Failed() {
		logf("settings window: layoutContent: GetClientRect failed: %v", res.Err)
		return
	}
	width := view.Right
	w.viewportHeight = view.Bottom
	if width <= 0 {
		return
	}
	remeasure := width != w.measuredWidth
	var started time.Time
	var measuring time.Duration
	var previousFrames []settingsGroupRects
	if remeasure {
		started = time.Now()
		m := w.layoutMetrics()
		sizes := w.measureGroups(width, m)
		measuring = time.Since(started)
		previousFrames = w.layout.Groups
		w.layout = layoutSettings(width, m, sizes)
		w.measuredWidth = width
	}
	w.scrollPos = min(max(w.scrollPos, 0), w.maxScroll())
	moveSettingsHWND(w.canvas, wincoe.RECT{Top: -w.scrollPos, Right: width, Bottom: -w.scrollPos + max(w.layout.Height, w.viewportHeight)})
	if remeasure {
		moved := w.placeControls(previousFrames)
		if total := time.Since(started); total > settingsSlowLayout && rateLimitedLogDue(&lastSlowSettingsLayoutLogTime, time.Second) {
			logf("settings window: slow relayout: %v, of which measuring the texts %v; %d of %d checkboxes had to be moved (log rate-limited to 1/sec)",
				total, measuring, moved, len(w.controls))
		}
	}
	w.updateScrollbar()
}

func (w *settingsWindow) maxScroll() int32 {
	return max(w.layout.Height-w.viewportHeight, 0)
}

// updateScrollbar keeps the scrollbar shown (disabled if everything fits), so it's always clear whether there's more.
func (w *settingsWindow) updateScrollbar() {
	si := wincoe.SCROLLINFO{
		FMask: wincoe.SIF_RANGE | wincoe.SIF_PAGE | wincoe.SIF_POS | wincoe.SIF_DISABLENOSCROLL,
		NMax:  max(w.layout.Height-1, 0),
		NPage: uint32(max(w.viewportHeight, 0)), // #nosec G115 -- not negative
		NPos:  w.scrollPos,
	}
	_ = wincoe.SetScrollInfo(w.viewport, wincoe.SB_VERT, &si, true)
	w.updateScrollHint()
}

// settingsScrollHint is what the scroll hint says when scrolled to pos out of maxScroll.
func settingsScrollHint(pos, maxScroll int32) string {
	switch {
	case maxScroll <= 0:
		return ""
	case pos <= 0:
		return "▼ More settings below\n(wheel, scrollbar, PgDn)"
	case pos >= maxScroll:
		return "▲ More settings above\n(wheel, scrollbar, PgUp)"
	default:
		return "▲▼ More above and below\n(wheel, scrollbar, PgUp/PgDn)"
	}
}

// updateScrollHint says between the buttons whether there is more to see, and how to get there.
func (w *settingsWindow) updateScrollHint() {
	hint := settingsScrollHint(w.scrollPos, w.maxScroll())
	if w.hintLabel == 0 || hint == w.hintText {
		return
	}
	if err := wincoe.SetWindowText(w.hintLabel, hint); err != nil {
		logf("settings window: updateScrollHint: %v", err)
		return
	}
	w.hintText = hint
}

func (w *settingsWindow) scrollTo(pos int32) {
	pos = min(max(pos, 0), w.maxScroll())
	if pos == w.scrollPos {
		return
	}
	w.scrollPos = pos
	if res := wincoe.SetWindowPos(w.canvas, 0, 0, -pos, 0, 0,
		wincoe.SWP_NOSIZE|wincoe.SWP_NOZORDER|wincoe.SWP_NOACTIVATE); res.Failed() {
		logf("settings window: scrollTo: SetWindowPos failed: %v", res.Err)
	}
	w.updateScrollbar()
}

func (w *settingsWindow) onVScroll(wParam uintptr) {
	line := w.px(settingsScrollLine)
	switch wParam & 0xFFFF {
	case wincoe.SB_LINEUP:
		w.scrollTo(w.scrollPos - line)
	case wincoe.SB_LINEDOWN:
		w.scrollTo(w.scrollPos + line)
	case wincoe.SB_PAGEUP:
		w.scrollTo(w.scrollPos - w.viewportHeight)
	case wincoe.SB_PAGEDOWN:
		w.scrollTo(w.scrollPos + w.viewportHeight)
	case wincoe.SB_TOP:
		w.scrollTo(0)
	case wincoe.SB_BOTTOM:
		w.scrollTo(w.maxScroll())
	case wincoe.SB_THUMBTRACK, wincoe.SB_THUMBPOSITION:
		// The position in wParam is only 16 bits, ask for the full one.
		si := wincoe.SCROLLINFO{FMask: wincoe.SIF_TRACKPOS}
		if res := wincoe.GetScrollInfo(w.viewport, wincoe.SB_VERT, &si); res.Failed() {
			logf("settings window: GetScrollInfo failed: %v", res.Err)
			return
		}
		w.scrollTo(si.NTrackPos)
	}
}

func (w *settingsWindow) onWheel(wParam uintptr) {
	// #nosec G115 -- the high word of wParam is the signed wheel movement
	delta := int32(int16((wParam >> 16) & 0xFFFF))
	w.wheelAccum += delta * w.px(settingsScrollLine) * 3
	pixels := w.wheelAccum / wincoe.WHEEL_DELTA
	w.wheelAccum -= pixels * wincoe.WHEEL_DELTA
	w.scrollTo(w.scrollPos - pixels)
}

// ensureVisible scrolls so that control i can be seen.
func (w *settingsWindow) ensureVisible(i int) {
	if i < 0 || i >= len(w.layout.Items) {
		return
	}
	r, m := w.layout.Items[i], w.px(settingsMargin)
	switch {
	case r.Top-m < w.scrollPos:
		w.scrollTo(r.Top - m)
	case r.Bottom+m > w.scrollPos+w.viewportHeight:
		w.scrollTo(min(r.Top-m, r.Bottom+m-w.viewportHeight))
	}
}

func (w *settingsWindow) minMaxInfo(lParam uintptr) {
	if w.dpi == 0 {
		return
	}
	mmi := *(**wincoe.MINMAXINFO)(unsafe.Pointer(&lParam))
	if mmi == nil {
		return
	}
	minW, minH := w.px(settingsMinWidth), w.px(settingsMinHeight)
	if work, ok := monitorWorkAreaFor(w.hwnd); ok {
		minW, minH = min(minW, toInt32Clamped(rectW(work))), min(minH, toInt32Clamped(rectH(work)))
	}
	mmi.PtMinTrackSize = wincoe.POINT{X: minW, Y: minH}
}

func (w *settingsWindow) onDPIChanged(wParam, lParam uintptr) {
	// #nosec G115 -- the low word of wParam is the new DPI
	w.dpi = uint32(wParam & 0xFFFF)
	if w.dpi == 0 {
		w.dpi = settingsDefaultDPI
	}
	if err := w.rebuildFont(); err != nil {
		logf("settings window: DPI change: keeping the old font: %v", err)
		w.measuredWidth = 0
	}
	if suggested := *(**wincoe.RECT)(unsafe.Pointer(&lParam)); suggested != nil {
		moveSettingsHWND(w.hwnd, *suggested)
	}
	w.layoutWindow()
}

// paintCanvas draws the group frames, each with its title interrupting the top line.
func (w *settingsWindow) paintCanvas() {
	var ps wincoe.PAINTSTRUCT
	hdc, res := wincoe.BeginPaint(w.canvas, &ps)
	if res.Failed() {
		logf("settings window: BeginPaint failed: %v", res.Err)
		return
	}
	defer wincoe.EndPaint(w.canvas, &ps)

	lineBrush, backBrush := w.brushes.frame, w.brushes.panel
	if lineBrush == 0 || backBrush == 0 {
		return // applyTheme failed, which was logged then
	}
	prepareSettingsDC(hdc, w.palette.text)

	fill := func(r wincoe.RECT, brush windows.Handle) {
		if fillRes := wincoe.FillRect(hdc, &r, brush); fillRes.Failed() {
			logf("settings window: FillRect failed: %v", fillRes.Err)
		}
	}
	line, gap := max(w.px(1), 1), w.px(settingsTitleGap)
	err := withSelectedFont(hdc, w.font, func() error {
		for i, g := range w.layout.Groups {
			if i >= len(w.groups) {
				break
			}
			f := g.Frame
			fill(wincoe.RECT{Left: f.Left, Top: f.Top, Right: f.Right, Bottom: f.Top + line}, lineBrush)
			fill(wincoe.RECT{Left: f.Left, Top: f.Bottom - line, Right: f.Right, Bottom: f.Bottom}, lineBrush)
			fill(wincoe.RECT{Left: f.Left, Top: f.Top, Right: f.Left + line, Bottom: f.Bottom}, lineBrush)
			fill(wincoe.RECT{Left: f.Right - line, Top: f.Top, Right: f.Right, Bottom: f.Bottom}, lineBrush)

			title := g.Title
			fill(wincoe.RECT{Left: title.Left - gap, Top: title.Top, Right: title.Right + gap, Bottom: title.Bottom}, backBrush)
			if drawRes := wincoe.DrawText(hdc, mustUTF16(w.groups[i].title), wincoe.DrawTextLengthNullTerminated, &title,
				settingsTitleFlags); drawRes.Failed() {
				return fmt.Errorf("drawing the title %q: %w", w.groups[i].title, drawRes.Err)
			}
		}
		return nil
	})
	if err != nil {
		logf("settings window: paint: %v", err)
	}
}

// prepareSettingsDC sets the text look used in the settings window.
func prepareSettingsDC(hdc windows.Handle, color uint32) {
	if res := wincoe.GdiSetBkMode(hdc, wincoe.SetBkMode_TRANSPARENT); res.Failed() {
		logf("settings window: SetBkMode failed: %v", res.Err)
	}
	if res := wincoe.GdiSetTextColor(hdc, color); res.Failed() {
		logf("settings window: SetTextColor failed: %v", res.Err)
	}
}

/* ---------------- Values in the window ---------------- */

func (w *settingsWindow) checked(hwnd windows.Handle) bool {
	return wincoe.SendMessage(hwnd, wincoe.BM_GETCHECK, 0, 0) == wincoe.BST_CHECKED
}

// pendingValue is what v is ticked to, applied or not.
func (w *settingsWindow) pendingValue(v *atomic.Bool) bool {
	i := slices.IndexFunc(w.controls, func(c settingsControl) bool { return c.item.v == v })
	if i < 0 {
		return v.Load()
	}
	return w.checked(w.controls[i].hwnd)
}

func (w *settingsWindow) pendingValues() settingValues {
	values := make(settingValues, len(w.controls))
	for _, c := range w.controls {
		values[c.item.v] = w.checked(c.hwnd)
	}
	return values
}

// loadValues ticks the checkboxes as values says, without applying anything.
func (w *settingsWindow) loadValues(values settingValues) {
	for _, c := range w.controls {
		value, ok := values[c.item.v]
		if !ok {
			continue
		}
		state := uintptr(wincoe.BST_UNCHECKED)
		if value {
			state = wincoe.BST_CHECKED
		}
		_ = wincoe.SendMessage(c.hwnd, wincoe.BM_SETCHECK, state, 0)
	}
	w.refreshState()
}

func (w *settingsWindow) hasUnappliedChanges() bool {
	return slices.ContainsFunc(w.controls, func(c settingsControl) bool { return w.checked(c.hwnd) != c.item.v.Load() })
}

// refreshState greys what depends on other ticks, and Apply if there is nothing to apply.
func (w *settingsWindow) refreshState() {
	for _, c := range w.controls {
		if c.item.enabledWhen != nil {
			_ = wincoe.EnableWindow(c.hwnd, c.item.enabledWhen(w.pendingValue))
		}
	}
	_ = wincoe.EnableWindow(w.applyBtn, w.hasUnappliedChanges())
}

/* ---------------- Buttons & closing ---------------- */

func (w *settingsWindow) apply() {
	n := applySettingValues(w.pendingValues(), nil)
	logf("settings window: applied %d changed setting(s)", n)
	if settingsUI != w {
		return
	}
	w.loadValues(takeSettingsSnapshot().values)
	focusSettingsHWND(w.cancelBtn) // Apply is disabled now, the keyboard focus must not stay on it
}

func (w *settingsWindow) cancel() {
	if n := applySettingValues(w.snapshot.values, w.snapshot.overrides); n > 0 {
		logf("settings window: Cancel put back %d setting(s) as they were when the window was opened", n)
	}
	w.destroy()
}

func (w *settingsWindow) loadDefaults() {
	values := make(settingValues, len(w.controls))
	for _, c := range w.controls {
		s := findPersistedSetting(c.item.v)
		if s == nil || s.def == nil {
			logf("settings window: BUG: no default known for %q", c.item.label)
			continue
		}
		values[c.item.v] = s.def()
	}
	w.loadValues(values)
}

// requestClose closes the window, asking first if something would be lost.
func (w *settingsWindow) requestClose() {
	if w.confirming {
		return
	}
	if w.hasUnappliedChanges() {
		w.confirming = true
		choice, err := wincoe.MessageBox(w.hwnd, "Close the settings without applying your changes?\n\nThey will be lost.",
			settingsWindowTitle, wincoe.MB_YESNOCANCEL|wincoe.MB_ICONWARNING|wincoe.MB_DEFBUTTON2)
		w.confirming = false
		if settingsUI != w {
			return // destroyed while the box was up
		}
		if err != nil {
			logf("settings window: couldn't ask whether to close, staying open: %v", err)
			return
		}
		if choice != wincoe.IDYES {
			return // No and Cancel both keep the window open
		}
	}
	w.destroy()
}

func (w *settingsWindow) bringToFront() {
	switch {
	case wincoe.IsIconic(w.hwnd):
		_ = wincoe.ShowWindow(w.hwnd, wincoe.SW_RESTORE) // return value is only the prior visibility state
	case !isMaximized(w.hwnd):
		w.keepOnScreen()
	}
	target := w.hwnd
	popup, err := wincoe.GetRelatedWindow(w.hwnd, wincoe.GW_ENABLEDPOPUP)
	if err != nil {
		logf("settings window: couldn't look for its message box: %v", err)
	} else if popup != 0 {
		target = popup
	}
	setForegroundWindow(target, "settings window: SetForegroundWindow failed")
}

// keepOnScreen moves a window that was left unreachable back onto the monitors.
func (w *settingsWindow) keepOnScreen() {
	var r wincoe.RECT
	if res := wincoe.GetWindowRect(w.hwnd, &r); res.Failed() {
		logf("settings window: keepOnScreen: GetWindowRect failed: %v", res.Err)
		return
	}
	mons, err := currentMonitorGeometries()
	if err != nil {
		logf("settings window: keepOnScreen: %v", err)
		return
	}
	fitted, adjusted, err := fitRectToMonitors(r, mons)
	if err != nil {
		logf("settings window: keepOnScreen: %v", err)
		return
	}
	if adjusted {
		moveSettingsHWND(w.hwnd, fitted)
	}
}

func (w *settingsWindow) destroy() {
	if w.hwnd != 0 {
		res := wincoe.DestroyWindow(w.hwnd)
		if res.Succeeded() {
			return // WM_NCDESTROY released it
		}
		logf("settings window: DestroyWindow failed: %v", res.Err)
	}
	w.release()
}

func (w *settingsWindow) release() {
	deleteGDIObject(w.font)
	w.font = 0
	w.brushes.delete()
	w.closeCheckboxTheme()
	if settingsUI == w {
		settingsUI = nil
	}
}

// deinitSettingsWindow destroys the window (unapplied changes are lost) and unregisters its classes.
func deinitSettingsWindow() {
	if w := settingsUI; w != nil {
		w.destroy()
	}
	for name := range registeredSettingsClasses {
		unregisterWindowClass("deinitSettingsWindow", name)
		delete(registeredSettingsClasses, name)
	}
}

// settingsDialogMessage is the main message loop's pre-translation: keyboard navigation inside the settings window.
func settingsDialogMessage(msg *wincoe.MSG) bool {
	w := settingsUI
	if w == nil || w.hwnd == 0 {
		return false
	}
	// Read before IsDialogMessage, which dispatches the message.
	isKeyDown, key := msg.Message == wincoe.WM_KEYDOWN, msg.WParam
	if isKeyDown {
		if request, scrolls := settingsScrollKeys[key]; scrolls && w.contains(msg.HWnd) {
			w.onVScroll(request)
			return true
		}
	}
	if !wincoe.IsDialogMessage(w.hwnd, msg) {
		return false
	}
	// Esc can close the window from within IsDialogMessage, then there's nothing to scroll.
	if isKeyDown && settingsUI == w && movesSettingsFocus(key) {
		w.ensureFocusVisible()
	}
	return true
}

// movesSettingsFocus reports whether pressing key can move the keyboard focus, or acts on the focused control (which
// then had better be visible). Other keys (eg. Win for a gesture) must not make the content jump.
func movesSettingsFocus(key uintptr) bool {
	return key == vkTab || key == vkSpace || (key >= vkLeft && key <= vkDown)
}

// contains reports whether hwnd is this window or one of its descendants.
func (w *settingsWindow) contains(hwnd windows.Handle) bool {
	root, err := wincoe.GetAncestorChecked(hwnd, wincoe.GA_ROOT)
	if err != nil {
		logf("settings window: can't tell what HWND=0x%X belongs to: %v", hwnd, err)
		return false
	}
	return root == w.hwnd
}

// ensureFocusVisible scrolls to the checkbox that has the keyboard focus, if one does. Only for keyboard focus
// changes: scrolling under a pressed mouse button would cancel the click.
func (w *settingsWindow) ensureFocusVisible() {
	var gti wincoe.GUITHREADINFO
	if res := wincoe.GetGUIThreadInfo(mainThreadID, &gti); res.Failed() {
		logf("settings window: GetGUIThreadInfo failed, not scrolling to the focused checkbox: %v", res.Err)
		return
	}
	w.ensureVisible(slices.IndexFunc(w.controls, func(c settingsControl) bool { return c.hwnd == gti.HwndFocus }))
}

// reportWinEvent hands winEventProc an event about this window, as if the WinEvent hook had delivered it: the hook
// skips our own process, yet for window position memory, the tray menu's focus restore and missed-gesture recovery
// this window is like any other.
func (w *settingsWindow) reportWinEvent(event uint32) {
	_ = winEventProc(0, event, w.hwnd, wincoe.OBJID_WINDOW, 0, 0, 0) // WinEvent callbacks return 0 (no chaining)
}

/* ---------------- Window procedure ---------------- */

// settingsWndProc serves the window, the viewport and the canvas.
func settingsWndProc(hwnd windows.Handle, msg uint32, wParam, lParam uintptr) uintptr {
	if w := settingsUI; w != nil && hwnd != 0 {
		if result, handled := w.onColorMessage(hwnd, msg, wParam); handled {
			return result
		}
		// Separate ifs and not a switch: HWNDs aren't an enum, which the exhaustive linter takes a switch on them for.
		if hwnd == w.hwnd && w.onWindowMessage(msg, wParam, lParam) {
			return 0
		}
		if hwnd == w.viewport && msg == wincoe.WM_VSCROLL && lParam == 0 {
			w.onVScroll(wParam)
			return 0
		}
		if hwnd == w.canvas {
			if handled, result := w.onCanvasMessage(msg, wParam, lParam); handled {
				return result
			}
		}
	}
	return wincoe.DefWindowProc(hwnd, msg, wParam, lParam).R1
}

// onWindowMessage handles the top-level window's messages; false means DefWindowProc should (also) see it.
func (w *settingsWindow) onWindowMessage(msg uint32, wParam, lParam uintptr) (handled bool) {
	switch msg {
	case wincoe.WM_COMMAND:
		switch wParam & 0xFFFF {
		case settingsIDApply:
			w.apply()
		case settingsIDCancel:
			w.cancel()
		case settingsIDDefaults:
			w.loadDefaults()
		case wincoe.IDCANCEL: // Esc, via IsDialogMessage
			w.requestClose()
		}
		return true
	case wincoe.WM_CLOSE:
		w.requestClose()
		return true
	case wincoe.WM_SIZE:
		w.layoutWindow()
		return true
	case wincoe.WM_GETMINMAXINFO:
		w.minMaxInfo(lParam)
		return true
	case wincoe.WM_MOUSEWHEEL: // bubbles up from whatever child got it
		w.onWheel(wParam)
		return true
	case wincoe.WM_SETTINGCHANGE, wincoe.WM_SYSCOLORCHANGE: // eg. the app mode was switched between light and dark
		w.refreshTheme()
	case wincoe.WM_THEMECHANGED:
		w.closeCheckboxTheme()
	case wincoe.WM_DPICHANGED:
		w.onDPIChanged(wParam, lParam)
		return true
	case wincoe.WM_EXITSIZEMOVE:
		// Our WinEvent hook skips our own process, so window position memory has to be told.
		w.reportWinEvent(wincoe.EVENT_SYSTEM_MOVESIZEEND)
	case wmActivate:
		if wParam&0xFFFF != waInactive {
			w.reportWinEvent(wincoe.EVENT_SYSTEM_FOREGROUND)
		}
		// not "handled": DefWindowProc gives the window the keyboard focus
	case wincoe.WM_NCDESTROY:
		w.release()
	}
	return false
}

func (w *settingsWindow) onCanvasMessage(msg uint32, wParam, lParam uintptr) (handled bool, result uintptr) {
	switch msg {
	case wincoe.WM_COMMAND:
		if (wParam>>16)&0xFFFF == wincoe.BN_CLICKED {
			w.refreshState()
		}
		return true, 0
	case wincoe.WM_NOTIFY:
		hdr := *(**wincoe.NMHDR)(unsafe.Pointer(&lParam))
		if hdr != nil && hdr.Code == wincoe.NM_CUSTOMDRAW {
			return true, w.onCustomDraw(*(**wincoe.NMCUSTOMDRAW)(unsafe.Pointer(&lParam)))
		}
	case wincoe.WM_PAINT:
		w.paintCanvas()
		return true, 0
	}
	return false, 0
}
