//go:build windows && amd64

package main

import (
	"errors"
	"runtime"
	"strings"
	"testing"

	"github.com/workturnedplay/wincoe"
)

func TestNoticeOverlayLimits(t *testing.T) {
	if w, h := noticeOverlayLimits(testRect(0, 0, 1920, 1040), true); w != 640 || h != 1000 {
		t.Errorf("big work area: %dx%d", w, h)
	}
	if w, h := noticeOverlayLimits(testRect(0, 0, 500, 400), true); w != 460 || h != 360 {
		t.Errorf("small work area: %dx%d", w, h)
	}
	if w, h := noticeOverlayLimits(testRect(0, 0, 100, 100), true); w != noticeOverlayMinWidthPx || h != 60 {
		t.Errorf("tiny work area: %dx%d", w, h)
	}
	if w, h := noticeOverlayLimits(wincoe.RECT{}, false); w != noticeOverlayMaxWidthPx || h != noticeOverlayNoWorkAreaMaxHeightPx {
		t.Errorf("unknown work area: %dx%d", w, h)
	}
}

func TestEstimateNoticeTextSize(t *testing.T) {
	w, h := estimateNoticeTextSize("a\n"+strings.Repeat("x", 100), 80)
	if w != 80 || h != 11*20 {
		t.Errorf("got %dx%d", w, h)
	}
}

func TestOverlayKinds(t *testing.T) {
	if overlayKindResize.isNotice() || !overlayKindRefusal.isNotice() || !overlayKindRegistered.isNotice() || !overlayKindNotRegistered.isNotice() || !overlayKindUnregistered.isNotice() {
		t.Error("only the resize text is not a notice")
	}
	if overlayKindRefusal.textColor() != colorRefusalRed || overlayKindNotRegistered.textColor() != colorNoticeAmber ||
		overlayKindRegistered.textColor() != wincoe.ColorGreen || overlayKindResize.textColor() != wincoe.ColorGreen ||
		overlayKindUnregistered.textColor() != colorNoticeUnregistered || overlayKindUnregistered.textColor() == overlayKindRegistered.textColor() {
		t.Error("wrong colors")
	}
}

func TestMeasureNoticeText(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	hwnd := createTestWindow(t, "winbollocks measure test", 0, 0, 100, 100)
	saved := overlayHwnd
	overlayHwnd = hwnd
	defer func() {
		overlayHwnd = saved
		if res := wincoe.DestroyWindow(hwnd); res.Failed() {
			t.Errorf("DestroyWindow: %v", res.Err)
		}
	}()

	w1, h1, err := measureNoticeText("short", 300)
	mustSucceed(t, err)
	w2, h2, err := measureNoticeText(strings.Repeat("word ", 200), 300)
	mustSucceed(t, err)
	if w1 <= 0 || h1 <= 0 || w1 > 300 || w2 > 300 || h2 <= h1 {
		t.Errorf("short %dx%d, long %dx%d", w1, h1, w2, h2)
	}

	overlayHwnd = 0
	if _, _, err := measureNoticeText("x", 300); !errors.Is(err, errNoOverlayWindow) {
		t.Errorf("without an overlay window: %v", err)
	}
}
