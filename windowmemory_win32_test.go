//go:build windows && amd64

package main

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"golang.org/x/sys/windows"

	"github.com/workturnedplay/wincoe"
)

func TestShowStateFromShowCmd(t *testing.T) {
	tests := []struct {
		cmd  uint32
		want windowShowState
	}{
		{wincoe.SW_HIDE, windowStateNormal}, // a never shown window
		{wincoe.SW_SHOWNORMAL, windowStateNormal},
		{wincoe.SW_RESTORE, windowStateNormal},
		{showCmdShowMinimized, windowStateMinimized},
		{wincoe.SW_MINIMIZE, windowStateMinimized},
		{wincoe.SW_SHOWMINNOACTIVE, windowStateMinimized},
		{wincoe.SW_MAXIMIZE, windowStateMaximized},
		{12345, windowStateNormal},
	}
	for _, tt := range tests {
		if got := showStateFromShowCmd(tt.cmd); got != tt.want {
			t.Errorf("showStateFromShowCmd(%d) = %v, want %v", tt.cmd, got, tt.want)
		}
	}
}

func TestMonitorGeometriesFrom(t *testing.T) {
	if _, err := monitorGeometriesFrom(nil); !errors.Is(err, errNoMonitors) {
		t.Errorf("no monitors: %v", err)
	}
	good := wincoe.MonitorInfo{Handle: 1, Rect: testRect(0, 0, 1920, 1080), Work: testRect(0, 0, 1920, 1040), Primary: true, DPI: 144}
	mons, err := monitorGeometriesFrom([]wincoe.MonitorInfo{good})
	if err != nil || len(mons) != 1 || mons[0] != (monitorGeometry{Rect: good.Rect, Work: good.Work, DPI: 144}) {
		t.Errorf("good monitor: %+v err=%v", mons, err)
	}

	dpiErr := errors.New("boom")
	bad := wincoe.MonitorInfo{Handle: 2, Rect: testRect(-1920, 0, 0, 1080), Work: testRect(-1920, 0, 0, 1080), DPIErr: dpiErr}
	if mons, err := monitorGeometriesFrom([]wincoe.MonitorInfo{good, bad}); err == nil || mons != nil || !errors.Is(err, dpiErr) {
		t.Errorf("a monitor without DPI must make the whole result an error that wraps its cause: %+v err=%v", mons, err)
	}
}

func TestCurrentLayoutIsStable(t *testing.T) {
	k1, mons, err := currentLayout()
	if errors.Is(err, errNoMonitors) {
		t.Skipf("no monitor on this machine: %v", err)
	}
	if err != nil {
		t.Fatalf("currentLayout: %v", err)
	}
	if k1 == "" || len(mons) == 0 {
		t.Fatalf("empty result: key=%q monitors=%d", k1, len(mons))
	}
	k2, _, err := currentLayout()
	if err != nil || k2 != k1 {
		t.Errorf("two reads in a row must agree: %q vs %q (err=%v)", k1, k2, err)
	}
	if want, err := computeLayoutKey(mons); err != nil || want != k1 {
		t.Errorf("key doesn't match computeLayoutKey of the same monitors: %q vs %q (err=%v)", k1, want, err)
	}
}

// createTestWindow creates a hidden, never shown popup of the system's STATIC class owned by the calling thread
// (which must be locked to its OS thread by the caller, and be the one that destroys it).
func createTestWindow(t *testing.T, title string, x, y, w, h int32) windows.Handle {
	t.Helper()
	class, err := windows.UTF16PtrFromString("STATIC")
	if err != nil {
		t.Fatal(err)
	}
	name, err := windows.UTF16PtrFromString(title)
	if err != nil {
		t.Fatal(err)
	}
	res := wincoe.CreateWindowEx(0, class, name, wincoe.WS_POPUP, x, y, w, h, 0, 0, selfHInstance, nil)
	if res.Failed() {
		t.Fatalf("CreateWindowEx failed: %v", res.Err)
	}
	return windows.Handle(res.R1)
}

func TestReadWindowIdentityAndSnapshot(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	const title = "winbollocks test window"
	hwnd := createTestWindow(t, title, 10, 20, 300, 200)
	destroyed := false
	defer func() {
		if !destroyed {
			if res := wincoe.DestroyWindow(hwnd); res.Failed() {
				t.Errorf("DestroyWindow: %v", res.Err)
			}
		}
	}()

	id, err := readWindowIdentity(hwnd)
	if err != nil {
		t.Fatalf("readWindowIdentity: %v", err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.EqualFold(id.Exe, filepath.Base(self)) || !strings.EqualFold(id.Class, "Static") || id.Title != title {
		t.Errorf("identity = %+v, want exe %q class Static title %q", id, filepath.Base(self), title)
	}

	snap, err := readWindowSnapshot(hwnd)
	if err != nil {
		t.Fatalf("readWindowSnapshot: %v", err)
	}
	if snap.State != windowStateNormal || snap.Fullscreen || snap.Rect != testRect(10, 20, 310, 220) {
		t.Errorf("snapshot = %+v", snap)
	}
	if got := snap.placement(); got.Rect != snap.Rect || got.State != snap.State {
		t.Errorf("placement() = %+v", got)
	}

	if res := wincoe.DestroyWindow(hwnd); res.Failed() {
		t.Fatalf("DestroyWindow: %v", res.Err)
	}
	destroyed = true
	if _, err := readWindowClass(hwnd); !errors.Is(err, errWindowClassUnreadable) {
		t.Errorf("class of a destroyed window: %v", err)
	}
	if _, err := readWindowIdentity(hwnd); err == nil {
		t.Error("identity of a destroyed window must fail")
	}
	if _, err := readWindowSnapshot(hwnd); !errors.Is(err, errWindowStateUnreadable) {
		t.Errorf("snapshot of a destroyed window: %v", err)
	}
	if _, err := readWindowExeName(0); !errors.Is(err, errProcessNameUnreadable) {
		t.Errorf("exe name of HWND 0: %v", err)
	}
	if _, err := readWindowSnapshot(0); !errors.Is(err, errWindowStateUnreadable) {
		t.Errorf("snapshot of HWND 0: %v", err)
	}
}