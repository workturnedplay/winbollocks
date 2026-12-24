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
	"strings"
	"unicode/utf8"

	"golang.org/x/sys/windows"

	"github.com/workturnedplay/wincoe"
)

// Notice overlays: the shared overlay window (see initOverlay) is also used to show word-wrapped notices to the user
// (a refused gesture, the result of registering a window for the window position memory), sized from their text
// and colored by what they say. Main thread only, like everything that touches the overlay.

var errNoOverlayWindow = errors.New("the overlay window doesn't exist")

// overlayKind says what the overlay shows and thereby how it is painted, see overlayWndProc.
type overlayKind uint8

const (
	overlayKindResize        overlayKind = iota // green single line: the live size while resizing
	overlayKindRefusal                          // red notice: a gesture was refused
	overlayKindRegistered                       // green notice: a window was registered
	overlayKindNotRegistered                    // amber notice: it couldn't be (un)registered
	overlayKindUnregistered                     // blue notice: a window was un-registered (not green, so it can't be taken for a registration)
)

// isNotice reports whether k is a word-wrapped notice (as opposed to the resize text).
func (k overlayKind) isNotice() bool { return k != overlayKindResize }

// textColor is the COLORREF the text of k is painted in.
func (k overlayKind) textColor() uint32 {
	switch k {
	case overlayKindRefusal:
		return colorRefusalRed
	case overlayKindNotRegistered:
		return colorNoticeAmber
	case overlayKindUnregistered:
		return colorNoticeUnregistered
	case overlayKindResize, overlayKindRegistered:
		return wincoe.ColorGreen
	}
	return wincoe.ColorGreen
}

const (
	// colorNoticeAmber is a COLORREF (0x00bbggrr).
	colorNoticeAmber uint32 = 0x0000BFFF

	// colorNoticeUnregistered is light blue, a COLORREF (0x00bbggrr).
	colorNoticeUnregistered uint32 = 0x00FFC800

	// noticeDrawTextFlags is how notices are laid out, both when painted and when measured.
	noticeDrawTextFlags = wincoe.DT_CENTER | wincoe.DT_WORDBREAK

	noticeOverlayPaddingPx             int32 = 8
	noticeOverlayMaxWidthPx            int32 = 640
	noticeOverlayMinWidthPx            int32 = 200
	noticeOverlayScreenMarginPx        int32 = 40
	noticeOverlayNoWorkAreaMaxHeightPx int32 = 600

	// noticeOverlayTextSlackPx is added to a measured width so that the paint wraps exactly like the measuring did.
	noticeOverlayTextSlackPx int32 = 4

	// noticeOverlayAfterGestureMs is how long a notice that was shown after its gesture already ended stays up (a notice
	// shown during a gesture is hidden when the gesture ends instead).
	noticeOverlayAfterGestureMs = 6000

	// noticeOverlayMaxRunes bounds a whole notice, noticeFieldMaxRunes each user-controlled field in it.
	noticeOverlayMaxRunes = 1500
	noticeFieldMaxRunes   = 80
)

// clipNoticeField keeps one user-controlled value (a pattern, a class name...) from blowing up a notice.
func clipNoticeField(s string) string { return truncateRunes(s, noticeFieldMaxRunes) }

// measureNoticeText returns the size text needs when word-wrapped into at most maxInnerWidth pixels, using the
// overlay window's own DC so the font is the one it paints with.
func measureNoticeText(text string, maxInnerWidth int32) (int32, int32, error) {
	if overlayHwnd == 0 {
		return 0, 0, fmt.Errorf("measureNoticeText: %w", errNoOverlayWindow)
	}
	w, h, err := measureTextExtent(overlayHwnd, 0, text, maxInnerWidth, noticeDrawTextFlags)
	if err != nil {
		return 0, 0, fmt.Errorf("measureNoticeText: %w", err)
	}
	return w, h, nil
}

// measureTextExtent returns the size text needs when laid out with DrawText flags into at most maxWidth pixels,
// measured with a DC of hwnd and with font selected into it (0: the DC's own font). Empty text measures 0x0.
func measureTextExtent(hwnd, font windows.Handle, text string, maxWidth int32, flags uint32) (width, height int32, err error) {
	if text == "" {
		return 0, 0, nil // DrawText reports a height of 0 for it, which the call's failure check would mistake for a failure
	}
	err = withWindowDC(hwnd, font, func(hdc windows.Handle) error {
		var measureErr error
		width, height, measureErr = measureTextOnDC(hdc, text, maxWidth, flags)
		return measureErr
	})
	if err != nil {
		return 0, 0, fmt.Errorf("measureTextExtent: %w", err)
	}
	return width, height, nil
}

// withWindowDC runs fn with a DC of hwnd that has font selected into it (0: the DC's own font), and releases it.
func withWindowDC(hwnd, font windows.Handle, fn func(hdc windows.Handle) error) error {
	hdc, getRes := wincoe.GetDC(hwnd)
	if getRes.Failed() {
		return fmt.Errorf("withWindowDC: GetDC(HWND=0x%X) failed: %w", hwnd, getRes.Err)
	}
	defer func() {
		if !wincoe.ReleaseDC(hwnd, hdc) {
			logf("withWindowDC: ReleaseDC(0x%X, 0x%X) reported that the DC wasn't released", hwnd, hdc)
		}
	}()
	if err := withSelectedFont(hdc, font, func() error { return fn(hdc) }); err != nil {
		return fmt.Errorf("withWindowDC: %w", err)
	}
	return nil
}

// measureTextOnDC is measureTextExtent on a DC that is ready, for measuring many texts with one DC.
func measureTextOnDC(hdc windows.Handle, text string, maxWidth int32, flags uint32) (width, height int32, err error) {
	if text == "" {
		return 0, 0, nil // see measureTextExtent
	}
	textPtr, convErr := windows.UTF16PtrFromString(text)
	if convErr != nil {
		return 0, 0, fmt.Errorf("measureTextOnDC: converting the text to UTF-16: %w", convErr)
	}
	rect := wincoe.RECT{Right: maxWidth}
	if drawRes := wincoe.DrawText(hdc, textPtr, wincoe.DrawTextLengthNullTerminated, &rect, flags|wincoe.DT_CALCRECT); drawRes.Failed() {
		return 0, 0, fmt.Errorf("measureTextOnDC: DrawText(DT_CALCRECT) failed: %w", drawRes.Err)
	}
	return rect.Right - rect.Left, rect.Bottom - rect.Top, nil
}

// withSelectedFont runs fn with font selected into hdc (0: the DC's font is left alone) and selects the previous
// font back afterwards, even if fn fails.
func withSelectedFont(hdc, font windows.Handle, fn func() error) (err error) {
	if font != 0 {
		old, res := wincoe.SelectObject(hdc, font)
		if res.Failed() {
			return fmt.Errorf("withSelectedFont: SelectObject(font 0x%X) failed: %w", font, res.Err)
		}
		defer func() {
			if _, restoreRes := wincoe.SelectObject(hdc, old); restoreRes.Failed() {
				err = errors.Join(err, fmt.Errorf("withSelectedFont: selecting the previous font 0x%X back failed: %w", old, restoreRes.Err))
			}
		}()
	}
	if fnErr := fn(); fnErr != nil {
		return fmt.Errorf("withSelectedFont: %w", fnErr)
	}
	return nil
}

// unregisterWindowClass unregisters one of our window classes; a failure is only logged (who names the caller).
func unregisterWindowClass(who, className string) {
	if res := wincoe.UnregisterClassW(mustUTF16(className), selfHInstance); res.Failed() {
		logf("%s: UnregisterClassW failed for the class %s, res: %v", who, className, res)
	}
}

// estimateNoticeTextSize is the fallback when measuring fails: a rough size from the character count.
func estimateNoticeTextSize(text string, maxInnerWidth int32) (int32, int32) {
	const avgCharWidthPx, lineHeightPx = 8, 20
	perLine := max(int(maxInnerWidth)/avgCharWidthPx, 1)
	lines := 0
	for _, line := range strings.Split(text, "\n") {
		lines += max(1, (utf8.RuneCountInString(line)+perLine-1)/perLine)
	}
	return maxInnerWidth, toInt32Clamped(int64(lines) * lineHeightPx)
}

// noticeOverlayLimits returns the biggest a notice may be: min(640, work width - 40) wide, and as tall as the work
// area minus the margin, never below what still holds some text.
func noticeOverlayLimits(work wincoe.RECT, haveWork bool) (maxW, maxH int32) {
	maxW, maxH = noticeOverlayMaxWidthPx, noticeOverlayNoWorkAreaMaxHeightPx
	if haveWork {
		maxW = min(maxW, toInt32Clamped(rectW(work))-noticeOverlayScreenMarginPx)
		maxH = toInt32Clamped(rectH(work)) - noticeOverlayScreenMarginPx
	}
	return max(maxW, noticeOverlayMinWidthPx), max(maxH, overlayDefaultHeight)
}

// noticeOverlaySizeFor returns the outer size of the overlay window for text, within maxW x maxH.
func noticeOverlaySizeFor(text string, maxW, maxH int32) (w, h int32) {
	maxInner := max(maxW-2*noticeOverlayPaddingPx, 1)
	textW, textH, err := measureNoticeText(text, maxInner)
	if err != nil {
		logf("noticeOverlaySizeFor: couldn't measure the notice text, estimating its size instead: %v", err)
		textW, textH = estimateNoticeTextSize(text, maxInner)
	}
	w = min(textW+2*noticeOverlayPaddingPx+noticeOverlayTextSlackPx, maxW)
	h = min(textH+2*noticeOverlayPaddingPx, maxH)
	return max(w, noticeOverlayMinWidthPx), max(h, overlayDefaultHeight)
}

// showNoticeOverlay shows text, sized to it and colored by kind, centered on target (clamped into its monitor's work
// area). It sets no timer: whoever shows a notice decides how it goes away. Main thread only.
func showNoticeOverlay(target windows.Handle, kind overlayKind, text string) {
	if overlayHwnd == 0 {
		return
	}
	text = truncateRunes(strings.ReplaceAll(text, "\x00", ""), noticeOverlayMaxRunes)

	work, haveWork := monitorWorkAreaFor(target)
	maxW, maxH := noticeOverlayLimits(work, haveWork)
	w, h := noticeOverlaySizeFor(text, maxW, maxH)

	var cx, cy int32
	var r wincoe.RECT
	if res := wincoe.GetWindowRect(target, &r); res.Succeeded() {
		cx, cy = r.Left+(r.Right-r.Left)/2, r.Top+(r.Bottom-r.Top)/2
	} else {
		var pt wincoe.POINT
		if res2 := wincoe.GetCursorPos(&pt); res2.Failed() {
			logf("showNoticeOverlay: neither GetWindowRect (%v) nor GetCursorPos (%v) worked for HWND=0x%X; not showing the notice", res.Err, res2.Err, target)
			return
		}
		cx, cy = pt.X, pt.Y
	}
	if haveWork {
		if isExplorerShellSurface(target) {
			// The taskbar is topmost and re-asserts itself over our (also topmost) notice, so
			// centering on it hides all but the first line; the desktop hosts span everything.
			// Center on the monitor's work area instead.
			cx = work.Left + (work.Right-work.Left)/2
			cy = work.Top + (work.Bottom-work.Top)/2
		}
		cx = max(work.Left+w/2, min(cx, work.Right-w/2))
		cy = max(work.Top+h/2, min(cy, work.Bottom-h/2))
	}
	showOverlayCentered(cx, cy, w, h, text, kind)
}

// restartNoticeOverlayTimer (re)starts the one-shot timer that hides a notice after ms; 0 just stops it. Main thread only.
func restartNoticeOverlayTimer(ms uint32) {
	disarmMainThreadTimer(refusalOverlayTimerID, &refusalOverlayTimerArmed, "notice overlay")
	if ms > 0 {
		armMainThreadTimer(refusalOverlayTimerID, ms, &refusalOverlayTimerArmed, "notice overlay")
	}
}
