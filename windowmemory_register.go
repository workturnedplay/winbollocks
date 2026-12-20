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
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"

	"github.com/workturnedplay/wincoe"
)

// Window position memory, part 9: REGISTERING and UN-REGISTERING a window by hand. The chord is: winkey+LMB drag (a
// ModeMove gesture), then press RMB while still dragging. mouseProc (hook thread) only posts WM_REGISTER_WINDOW with
// the dragged window, see postWindowRegisterChordIfMoving; everything else runs on the MAIN thread.
//
// What the chord does is windowMemoryStore.toggleWindow: a window that holds a slot loses it, any other gets one (and
// a rule of its own if no rule covers it). The store is edited on a CLONE, then the rules file, and only if that
// worked the clone becomes the store, so store and file never diverge.

var (
	errRegisterGone       = errors.New("the window is gone")
	errRegisterOwn        = errors.New("the window belongs to winbollocks itself")
	errRegisterFullscreen = errors.New("fullscreen windows are never registered")
	errRegisterNotNormal  = errors.New("the window is minimized or maximized, only a normal window can be registered")
	errBadToggleOutcome   = errors.New("unexpected toggle outcome")
)

// registerMaxAttempts bounds how often a registration is redone after the rules file got a section with the id it
// wanted (added by hand since the store was loaded).
const registerMaxAttempts = 3

// registerResult is what toggleRegistration did. Problems is valid even when toggleRegistration returned an error.
type registerResult struct {
	Toggle toggleResult
	// Problems are things that went wrong without undoing the registration (eg. the state writer refusing the
	// snapshot), or that were found on the way and aren't reported anywhere else.
	Problems []error
}

// registrationTarget is everything toggleRegistration reads about the window before it changes anything.
type registrationTarget struct {
	hwnd windows.Handle
	held *slotRef // the slot the window holds now; nil if none

	// The rest is only set for a window that holds no slot (the ones that are registered).
	who       windowIdentity
	owner     claimOwner
	layout    layoutKey
	placement windowPlacement
}

// readFullIdentity reads exe, class and title of hwnd, each failure wrapping its errXxxUnreadable.
func (m *windowMemoryManager) readFullIdentity(hwnd windows.Handle) (windowIdentity, error) {
	class, err := m.src.class(hwnd)
	if err != nil {
		return windowIdentity{}, fmt.Errorf("readFullIdentity: %w", err)
	}
	exe, err := m.src.exeName(hwnd)
	if err != nil {
		return windowIdentity{}, fmt.Errorf("readFullIdentity: %w", err)
	}
	title, err := m.src.title(hwnd)
	if err != nil {
		return windowIdentity{}, fmt.Errorf("readFullIdentity: %w", err)
	}
	return windowIdentity{Exe: exe, Class: class, Title: title}, nil
}

// readRegistrationTarget finds out whether hwnd holds a slot (claiming it first if the periodic scan hasn't got to it
// yet, or it would be registered a second time instead of un-registered) and, if it doesn't, reads what registering
// it needs.
func (m *windowMemoryManager) readRegistrationTarget(hwnd windows.Handle, problems *[]error) (registrationTarget, error) {
	t := registrationTarget{hwnd: hwnd}

	cl, held := m.claims[hwnd]
	if !held {
		var rep assignReport
		_, claimErr := m.claimWindows([]windows.Handle{hwnd}, m.store.classNames(), 0, &rep)
		*problems = append(*problems, rep.Problems...)
		if claimErr != nil {
			return t, fmt.Errorf("readRegistrationTarget: %w", claimErr)
		}
		cl, held = m.claims[hwnd]
	}
	if held {
		ref := cl.ref
		t.held = &ref
		return t, nil
	}

	who, idErr := m.readFullIdentity(hwnd)
	if idErr != nil {
		return t, fmt.Errorf("readRegistrationTarget: %w", idErr)
	}
	pid, pidErr := m.src.processID(hwnd)
	if pidErr != nil {
		return t, fmt.Errorf("readRegistrationTarget: %w", pidErr)
	}
	snap, snapErr := m.src.snapshot(hwnd)
	if snapErr != nil {
		return t, fmt.Errorf("readRegistrationTarget: %w", snapErr)
	}
	if snap.Fullscreen {
		return t, fmt.Errorf("readRegistrationTarget: HWND=0x%X: %w", hwnd, errRegisterFullscreen)
	}
	if snap.State != windowStateNormal {
		// The rect of such a window is in workspace coordinates and must never be remembered as a placement.
		return t, fmt.Errorf("readRegistrationTarget: HWND=0x%X is %v: %w", hwnd, snap.State, errRegisterNotNormal)
	}
	layout, _, layoutErr := m.src.layout()
	if layoutErr != nil {
		return t, fmt.Errorf("readRegistrationTarget: %w", layoutErr)
	}

	t.who = who
	t.owner = claimOwner{pid: pid, exe: who.Exe}
	t.layout = layout
	owner, ownerErr := m.ownerOffsetOf(hwnd, snap.Rect)
	if ownerErr != nil {
		*problems = append(*problems, fmt.Errorf("readRegistrationTarget: registering HWND=0x%X without an owner offset: %w", hwnd, ownerErr))
	}
	t.placement = windowPlacement{Rect: snap.Rect, State: snap.State, Owner: owner}
	return t, nil
}

// editRulesFileFor makes the rules file say what res did to the store: a created rule is appended, a rule that was
// removed with its last slot is cut out, anything else needs no edit. edited says whether the returned stamp is
// the one of the file as the edit left it.
func (m *windowMemoryManager) editRulesFileFor(res toggleResult, title string) (stamp fileStamp, edited bool, err error) {
	switch res.Outcome {
	case toggleCreatedRule:
		suggestion, _ := suggestTitlePattern(title)
		appendStamp, appendErr := m.files.appendRuleToFile(res.Rule, suggestion)
		if appendErr != nil {
			return fileStamp{}, false, fmt.Errorf("editRulesFileFor: %w", appendErr)
		}
		return appendStamp, true, nil
	case toggleRemovedSlot:
		if !res.RuleRemoved {
			return fileStamp{}, false, nil
		}
		removeStamp, removeErr := m.files.removeRuleFromFile(res.Rule.ID)
		if removeErr != nil {
			return fileStamp{}, false, fmt.Errorf("editRulesFileFor: %w", removeErr)
		}
		return removeStamp, true, nil
	case toggleAddedSlot:
		return fileStamp{}, false, nil // the rule is in the file already, the slot only lives in the state file
	}
	return fileStamp{}, false, fmt.Errorf("editRulesFileFor: outcome %v: %w", res.Outcome, errBadToggleOutcome)
}

// applyToggle toggles t's window on a clone of the store, edits the rules file accordingly and only then makes the
// clone the store. If the file already had a section with the id of the new rule (added by hand since the store was
// loaded) the rules are reloaded and the toggle redone with a fresh id.
func (m *windowMemoryManager) applyToggle(t registrationTarget) (toggleResult, error) {
	var lastErr error
	for attempt := 1; attempt <= registerMaxAttempts; attempt++ {
		clone := m.store.clone()
		res, toggleErr := clone.toggleWindow(t.who, t.held, t.layout, t.placement, m.trackDuplicates.Load())
		if toggleErr != nil {
			return toggleResult{}, fmt.Errorf("applyToggle: %w", toggleErr)
		}
		stamp, edited, editErr := m.editRulesFileFor(res, t.who.Title)
		if editErr == nil {
			m.store = clone
			if edited {
				// Whatever the user edited between reloadRulesIfChanged and this write is in the file now and not in
				// the store: that window is a few milliseconds wide, and the rules file is only ever hand-edited.
				m.rulesStamp = stamp
			}
			return res, nil
		}
		lastErr = editErr
		if !errors.Is(editErr, errDuplicateRuleID) {
			break
		}
		reloaded, reloadErr := m.reloadRulesIfChanged()
		if reloadErr != nil {
			return toggleResult{}, fmt.Errorf("applyToggle: %w (reloading the rules file afterwards failed too: %w)", editErr, reloadErr)
		}
		if !reloaded {
			break
		}
	}
	return toggleResult{}, fmt.Errorf("applyToggle: %w", lastErr)
}

// claimRegistered is claim for a window the user just registered: it must not be moved anywhere (restoring it to the
// rect it has right now would undo whatever the user is still doing to it), so no restore is scheduled and the
// sampler's baseline is the placement it was registered with; where the user lets go of it is recorded by the sample
// that follows the end of the gesture.
func (m *windowMemoryManager) claimRegistered(t registrationTarget, ref slotRef) error {
	if claimErr := m.claim(t.hwnd, ref, t.owner); claimErr != nil {
		return fmt.Errorf("claimRegistered: %w", claimErr)
	}
	cl := m.claims[t.hwnd]
	cl.restore = nil
	cl.sample.adoptBaseline(restoreGoal(t.placement), t.layout, m.src.gestureStarts())
	return nil
}

// adoptRegistration brings the claims and the state file in line with what res did to the store.
func (m *windowMemoryManager) adoptRegistration(t registrationTarget, res toggleResult, problems *[]error) {
	switch res.Outcome {
	case toggleRemovedSlot:
		if released := m.afterSlotRemoved(res.Rule.ID, res.Slot); released != t.hwnd {
			*problems = append(*problems, fmt.Errorf("adoptRegistration: rule %q slot %d was held by HWND=0x%X, not by the toggled HWND=0x%X: %w", res.Rule.ID, res.Slot, released, t.hwnd, errInvalidClaim))
		}
	case toggleCreatedRule, toggleAddedSlot:
		if claimErr := m.claimRegistered(t, slotRef{RuleID: res.Rule.ID, Slot: res.Slot}); claimErr != nil {
			*problems = append(*problems, fmt.Errorf("adoptRegistration: %w", claimErr))
		}
	}
	if persistErr := m.persistState(); persistErr != nil {
		*problems = append(*problems, fmt.Errorf("adoptRegistration: %w", persistErr))
	}
}

// toggleRegistration is what the register chord does to hwnd: un-register it if it holds a slot, register it
// otherwise. Any error means nothing was changed.
func (m *windowMemoryManager) toggleRegistration(hwnd windows.Handle) (registerResult, error) {
	var out registerResult
	if !m.ready {
		return out, fmt.Errorf("toggleRegistration: %w", errManagerNotReady)
	}
	if hwnd == 0 || !m.src.isAlive(hwnd) {
		return out, fmt.Errorf("toggleRegistration: HWND=0x%X: %w", hwnd, errRegisterGone)
	}
	if m.src.isOwn(hwnd) {
		return out, fmt.Errorf("toggleRegistration: HWND=0x%X: %w", hwnd, errRegisterOwn)
	}
	end, beginErr := m.beginScan()
	if beginErr != nil {
		return out, fmt.Errorf("toggleRegistration: %w", beginErr)
	}
	defer end()

	// The user may have edited the rules file since the last scan, and the edit below must start from what is in it.
	if _, reloadErr := m.reloadRulesIfChanged(); reloadErr != nil {
		return out, fmt.Errorf("toggleRegistration: %w", reloadErr)
	}
	if m.rulesReloadFailed {
		return out, fmt.Errorf("toggleRegistration: the rules file couldn't be read at the last attempt, not editing it blindly: %w", errRulesUnreadable)
	}

	t, targetErr := m.readRegistrationTarget(hwnd, &out.Problems)
	if targetErr != nil {
		return out, fmt.Errorf("toggleRegistration: %w", targetErr)
	}
	res, toggleErr := m.applyToggle(t)
	if toggleErr != nil {
		return out, fmt.Errorf("toggleRegistration: %w", toggleErr)
	}
	out.Toggle = res
	m.adoptRegistration(t, res, &out.Problems)
	return out, nil
}

/* ---------------- The notices ---------------- */

const registerUnregisterHint = "To un-register it, hold winkey+LMB on it and press RMB again."

// ruleDescriptionForNotice says in words how a rule recognizes windows.
func ruleDescriptionForNotice(r *storedRule) string {
	return fmt.Sprintf("program %s, window class %s, title pattern %s",
		clipNoticeField(r.Exe), clipNoticeField(r.Class), clipNoticeField(r.Title.String()))
}

// registerSuccessText is the notice for a toggle that worked.
func registerSuccessText(res toggleResult, rulesPath string) string {
	if res.Rule == nil {
		return "Window position memory: done."
	}
	switch res.Outcome {
	case toggleCreatedRule:
		return fmt.Sprintf("Registered (slot %d of %d): the position, size and maximized/minimized state of this window are now remembered and restored.\nIt is recognized by %s (rule %s in %s: edit it there to cover more windows).\n%s",
			res.Slot+1, res.SlotCount, ruleDescriptionForNotice(res.Rule), res.Rule.ID, rulesPath, registerUnregisterHint)
	case toggleAddedSlot:
		return fmt.Sprintf("Registered (slot %d of %d of rule %s): the position, size and maximized/minimized state of this window are now remembered and restored.\nIdentical windows are remembered separately, each in its own slot.\nThe rule recognizes %s (in %s).\n%s",
			res.Slot+1, res.SlotCount, res.Rule.ID, ruleDescriptionForNotice(res.Rule), rulesPath, registerUnregisterHint)
	case toggleRemovedSlot:
		text := fmt.Sprintf("Un-registered (slot %d of rule %s): the position of this window is no longer remembered.", res.Slot+1, res.Rule.ID)
		if res.RuleRemoved {
			return text + fmt.Sprintf("\nThe rule, which winbollocks had created automatically, was removed from %s too.", rulesPath)
		}
		text += fmt.Sprintf("\nThe rule %s stays in %s", res.Rule.ID, rulesPath)
		if res.SlotCount > 0 {
			text += fmt.Sprintf(", it still remembers %d other window(s)", res.SlotCount)
		}
		return text + "."
	}
	return fmt.Sprintf("Window position memory: unexpected outcome %v.", res.Outcome)
}

// registerFailureReasons maps what can go wrong to plain words, first match wins.
var registerFailureReasons = []struct {
	target error
	reason string
}{
	{errManagerNotReady, "window position memory isn't running (it is off, or its files couldn't be read at startup, see the log)"},
	{errRegisterGone, "the window is gone"},
	{errRegisterOwn, "it is a window of winbollocks itself"},
	{errRegisterFullscreen, "fullscreen windows are ignored"},
	{errRegisterNotNormal, "the window is minimized or maximized right now"},
	{errProcessNameUnreadable, "the program of this window can't be identified (a protected or system process?) and a rule needs it"},
	{errWindowClassUnreadable, "the window class of this window can't be read"},
	{errWindowTitleUnreadable, "the title of this window can't be read"},
	{errDupTrackingOff, "a rule already covers this window and remembering identical windows separately is turned off"},
	{errTooManySlots, fmt.Sprintf("one rule can remember at most %d identical windows", maxSlotsPerRule)},
	{errRuleLimit, fmt.Sprintf("there can be at most %d rules", maxRules)},
	{errNoMonitors, "the monitor layout can't be read right now, try again in a moment"},
	{errRulesUnreadable, "the rules file can't be read or edited right now (see the log)"},
	{errNotRegularFile, "the rules file can't be read or edited right now (see the log)"},
	{errDuplicateRuleID, "the rules file can't be read or edited right now (see the log)"},
	{errScanReentered, "another window position memory operation is running, try again"},
	{errInvalidRect, "the position or size of the window looks invalid"},
}

// registerFailureText is the notice for a toggle that failed with err.
func registerFailureText(err error) string {
	for _, f := range registerFailureReasons {
		if errors.Is(err, f.target) {
			return "Not registered: " + f.reason + "."
		}
	}
	return fmt.Sprintf("Not registered: %s (see the log).", truncateRunes(err.Error(), 200))
}

// displayPath is p made absolute for showing it to the user (p itself if that fails).
func displayPath(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	return abs
}

/* ---------------- Hook thread side & live instance ---------------- */

// postWindowRegisterChordIfMoving is mouseProc's entry point for RMB-down while winkey is held: if a winkey+LMB move
// is in progress this is the register chord, not a resize, so the dragged window is handed to the main thread and
// true is returned (the caller then swallows the RMB; that holds even if posting failed, the click must never start a
// resize or reach the window). false: no move gesture, the RMB is an ordinary resize request. Hook thread: only posts.
func postWindowRegisterChordIfMoving() bool {
	session := activeSession.Load()
	if session == nil || session.mode != ModeMove {
		return false
	}
	msgHwnd := loadMainMsgHwnd()
	if msgHwnd == 0 {
		logf("postWindowRegisterChordIfMoving: mainMsgHwnd is 0; the register chord on HWND=0x%X is ignored", session.targetWnd)
		return true
	}
	if res := wincoe.PostMessage(msgHwnd, WM_REGISTER_WINDOW, uintptr(session.targetWnd), 0); res.Failed() {
		logf("postWindowRegisterChordIfMoving: PostMessage WM_REGISTER_WINDOW for HWND=0x%X failed: %v", session.targetWnd, res.Err)
	}
	return true
}

// runWindowRegisterChord does the toggle on the live instance and says what to tell the user.
func runWindowRegisterChord(target windows.Handle) (overlayKind, string) {
	m := windowMemory
	if m == nil || !windowMemoryEnabled.Load() {
		return overlayKindNotRegistered, registerFailureText(errManagerNotReady)
	}
	out, err := m.toggleRegistration(target)
	m.reportProblems("register", out.Problems)
	if err != nil {
		logf("window position memory: register: %v", err)
		return overlayKindNotRegistered, registerFailureText(err)
	}
	kind := overlayKindRegistered
	if out.Toggle.Outcome == toggleRemovedSlot {
		kind = overlayKindUnregistered // blue, so that at a glance it can't be taken for a registration
	}
	return kind, registerSuccessText(out.Toggle, displayPath(m.files.rulesPath))
}

// handleWindowRegisterChord is wndProc's entry point for WM_REGISTER_WINDOW. Main thread only.
func handleWindowRegisterChord(target windows.Handle) {
	kind, text := runWindowRegisterChord(target)
	logf("window position memory: register chord on HWND=0x%X: %s", target, strings.ReplaceAll(text, "\n", " | "))
	showNoticeOverlay(target, kind, text)
	if isAnyGestureActive() {
		restartNoticeOverlayTimer(0) // softReset hides it when the gesture ends; a refusal's 1.5s timer must not do it early
	} else {
		// The gesture ended before this ran, so softReset found nothing to hide: don't leave the notice up forever.
		restartNoticeOverlayTimer(noticeOverlayAfterGestureMs)
	}
}
