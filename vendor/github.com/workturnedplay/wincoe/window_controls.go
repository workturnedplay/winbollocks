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

package wincoe

import (
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"
)

// What's needed to build an ordinary resizable window with standard controls, a scrollbar and keyboard navigation.

// Window styles (see also the ones in main_api.go).
const (
	WS_SYSMENU       = 0x00080000
	WS_MINIMIZEBOX   = 0x00020000
	WS_MAXIMIZEBOX   = 0x00010000
	WS_TABSTOP       = 0x00010000
	WS_VSCROLL       = 0x00200000
	WS_CLIPCHILDREN  = 0x02000000
	WS_CLIPSIBLINGS  = 0x04000000
	WS_EX_APPWINDOW  = 0x00040000
	// WS_EX_CONTROLPARENT lets IsDialogMessage's Tab navigation descend into a window's children.
	WS_EX_CONTROLPARENT = 0x00010000

	// WS_OVERLAPPEDWINDOW is a resizable top-level window with a title bar, system menu and min/max buttons.
	WS_OVERLAPPEDWINDOW = WS_CAPTION | WS_SYSMENU | WS_THICKFRAME | WS_MINIMIZEBOX | WS_MAXIMIZEBOX
)

// BUTTON control styles, messages, states and notifications.
const (
	BS_PUSHBUTTON   = 0x00000000
	BS_AUTOCHECKBOX = 0x00000003
	BS_TOP          = 0x00000400
	BS_MULTILINE    = 0x00002000
	BS_NOTIFY       = 0x00004000

	BM_GETCHECK = 0x00F0
	BM_SETCHECK = 0x00F1

	BST_UNCHECKED = 0
	BST_CHECKED   = 1

	BN_CLICKED  = 0
	BN_SETFOCUS = 6
)

// Window messages (see also the ones in main_api.go).
const (
	WM_SIZE           = 0x0005
	WM_GETMINMAXINFO  = 0x0024
	WM_SETFONT        = 0x0030
	WM_NCDESTROY      = 0x0082
	WM_COMMAND        = 0x0111
	WM_VSCROLL        = 0x0115
	WM_CTLCOLORSTATIC = 0x0138
	WM_MOUSEWHEEL     = 0x020A
	WM_EXITSIZEMOVE   = 0x0232
)

// WHEEL_DELTA is what one notch of a mouse wheel reports.
const WHEEL_DELTA = 120

// Scrollbar identifiers, WM_VSCROLL requests and SCROLLINFO masks.
const (
	SB_VERT = 1

	SB_LINEUP        = 0
	SB_LINEDOWN      = 1
	SB_PAGEUP        = 2
	SB_PAGEDOWN      = 3
	SB_THUMBPOSITION = 4
	SB_THUMBTRACK    = 5
	SB_TOP           = 6
	SB_BOTTOM        = 7

	SIF_RANGE           = 0x0001
	SIF_PAGE            = 0x0002
	SIF_POS             = 0x0004
	SIF_DISABLENOSCROLL = 0x0008
	SIF_TRACKPOS        = 0x0010
)

// MessageBox flags and results.
const (
	MB_YESNOCANCEL = 0x00000003
	MB_ICONWARNING = 0x00000030
	MB_DEFBUTTON2  = 0x00000100

	IDOK     = 1
	IDCANCEL = 2
	IDYES    = 6
	IDNO     = 7
)

// System color indices.
const (
	COLOR_WINDOW     = 5
	COLOR_WINDOWTEXT = 8
	COLOR_BTNFACE    = 15
	COLOR_BTNSHADOW  = 16
	COLOR_GRAYTEXT   = 17
)

const (
	// SPI_GETNONCLIENTMETRICS is SystemParametersInfo's action for NONCLIENTMETRICS.
	SPI_GETNONCLIENTMETRICS = 0x0029

	// GW_ENABLEDPOPUP is GetWindow's uCmd code for the enabled popup owned by a window (eg. its modal message box).
	GW_ENABLEDPOPUP = 6

	// DT_NOPREFIX makes DrawText show '&' as is instead of underlining the next character.
	DT_NOPREFIX uint32 = 0x00000800
)

// LOGFONT is LOGFONTW (92 bytes).
type LOGFONT struct {
	LfHeight         int32
	LfWidth          int32
	LfEscapement     int32
	LfOrientation    int32
	LfWeight         int32
	LfItalic         byte
	LfUnderline      byte
	LfStrikeOut      byte
	LfCharSet        byte
	LfOutPrecision   byte
	LfClipPrecision  byte
	LfQuality        byte
	LfPitchAndFamily byte
	LfFaceName       [32]uint16
}

// NONCLIENTMETRICS is NONCLIENTMETRICSW (504 bytes, the Vista and later layout).
type NONCLIENTMETRICS struct {
	CbSize             uint32
	IBorderWidth       int32
	IScrollWidth       int32
	IScrollHeight      int32
	ICaptionWidth      int32
	ICaptionHeight     int32
	LfCaptionFont      LOGFONT
	ISmCaptionWidth    int32
	ISmCaptionHeight   int32
	LfSmCaptionFont    LOGFONT
	IMenuWidth         int32
	IMenuHeight        int32
	LfMenuFont         LOGFONT
	LfStatusFont       LOGFONT
	LfMessageFont      LOGFONT
	IPaddedBorderWidth int32
}

// SCROLLINFO describes a scrollbar's range, page and position.
type SCROLLINFO struct {
	CbSize    uint32
	FMask     uint32
	NMin      int32
	NMax      int32
	NPage     uint32
	NPos      int32
	NTrackPos int32
}

// MINMAXINFO is what WM_GETMINMAXINFO's lParam points to.
type MINMAXINFO struct {
	PtReserved     POINT
	PtMaxSize      POINT
	PtMaxPosition  POINT
	PtMinTrackSize POINT
	PtMaxTrackSize POINT
}

var (
	procGetDpiForWindow            = NewBoundProc1(User32, "GetDpiForWindow", CheckZero)
	procSystemParametersInfoForDpi = NewBoundProc5(User32, "SystemParametersInfoForDpi", CheckBool)
	procCreateFontIndirect         = NewBoundProc1(Gdi32, "CreateFontIndirectW", CheckNull)
	// SelectObject returns the previously selected object, NULL on failure (for non-region objects).
	procSelectObject = NewBoundProc2(Gdi32, "SelectObject", CheckNull)
	// SetScrollInfo returns the scroll position, where 0 is legitimate.
	procSetScrollInfo   = NewBoundProc4(User32, "SetScrollInfo", CheckNone)
	procGetScrollInfo   = NewBoundProc3(User32, "GetScrollInfo", CheckBool)
	procIsDialogMessage = NewBoundProc2(User32, "IsDialogMessageW", CheckNone) // FALSE just means "not mine"
	procMessageBox      = NewBoundProc4(User32, "MessageBoxW", CheckZero)
	procEnableWindow    = NewBoundProc2(User32, "EnableWindow", CheckNone) // returns the previous state
	// SetFocus returns the previous focus window, which can legitimately be NULL.
	procSetFocus         = NewBoundProc1(User32, "SetFocus", CheckNullWithLastError)
	procGetSysColor      = NewBoundProc1(User32, "GetSysColor", CheckNone)
	procGetSysColorBrush = NewBoundProc1(User32, "GetSysColorBrush", CheckNull)
)

// GetDpiForWindow returns the DPI of hwnd (of its monitor, for a per-monitor DPI aware window); 0 and a failed
// result for an invalid window.
func GetDpiForWindow(hwnd windows.Handle) (uint32, WinResult) {
	res := procGetDpiForWindow.Call(uintptr(hwnd))
	return lowDWORD(res.R1), res
}

// GetNonClientMetricsForDpi returns the system's non-client metrics (incl. the UI fonts) scaled for dpi.
func GetNonClientMetricsForDpi(dpi uint32) (NONCLIENTMETRICS, WinResult) {
	var ncm NONCLIENTMETRICS
	ncm.CbSize = uint32(unsafe.Sizeof(ncm))
	res := procSystemParametersInfoForDpi.Call(
		uintptr(SPI_GETNONCLIENTMETRICS),
		uintptr(ncm.CbSize),
		uintptr(unsafe.Pointer(&ncm)),
		0,
		uintptr(dpi),
	)
	return ncm, res
}

// CreateFontIndirect creates a font; release it with GdiDeleteObject.
func CreateFontIndirect(lf *LOGFONT) (windows.Handle, WinResult) {
	res := procCreateFontIndirect.Call(uintptr(unsafe.Pointer(lf)))
	return windows.Handle(res.R1), res
}

// SelectObject selects a GDI object into hdc and returns the one it replaced, which must be selected back.
func SelectObject(hdc, object windows.Handle) (windows.Handle, WinResult) {
	res := procSelectObject.Call(uintptr(hdc), uintptr(object))
	return windows.Handle(res.R1), res
}

// SetScrollInfo sets a scrollbar's parameters (si.CbSize is set here) and returns its resulting position.
func SetScrollInfo(hwnd windows.Handle, bar int32, si *SCROLLINFO, redraw bool) int32 {
	if si == nil {
		return 0
	}
	si.CbSize = uint32(unsafe.Sizeof(*si))
	res := procSetScrollInfo.Call(
		uintptr(hwnd),
		// #nosec G115
		uintptr(bar),
		uintptr(unsafe.Pointer(si)),
		boolToUintptr(redraw),
	)
	return lowInt32(res.R1)
}

// GetScrollInfo reads the scrollbar parameters selected by si.FMask (si.CbSize is set here).
func GetScrollInfo(hwnd windows.Handle, bar int32, si *SCROLLINFO) WinResult {
	if si == nil {
		return WinResult{Err: fmt.Errorf("GetScrollInfo: nil SCROLLINFO pointer: %w", windows.ERROR_INVALID_PARAMETER)}
	}
	si.CbSize = uint32(unsafe.Sizeof(*si))
	return procGetScrollInfo.Call(
		uintptr(hwnd),
		// #nosec G115
		uintptr(bar),
		uintptr(unsafe.Pointer(si)),
	)
}

// IsDialogMessage gives a window dialog-like keyboard handling (Tab, Esc, arrows...). true means the message was
// consumed and must not be translated/dispatched.
func IsDialogMessage(hDlg windows.Handle, msg *MSG) bool {
	return lowDWORD(procIsDialogMessage.Call(uintptr(hDlg), uintptr(unsafe.Pointer(msg))).R1) != 0
}

// MessageBox shows a modal message box owned by hwnd (0: none) and returns the id (ID*) of the button pressed.
func MessageBox(hwnd windows.Handle, text, caption string, flags uint32) (int32, error) {
	textPtr, err := windows.UTF16PtrFromString(text)
	if err != nil {
		return 0, fmt.Errorf("MessageBox: converting the text to UTF-16: %w", err)
	}
	captionPtr, err := windows.UTF16PtrFromString(caption)
	if err != nil {
		return 0, fmt.Errorf("MessageBox: converting the caption to UTF-16: %w", err)
	}
	res := procMessageBox.Call(
		uintptr(hwnd),
		uintptr(unsafe.Pointer(textPtr)),
		uintptr(unsafe.Pointer(captionPtr)),
		uintptr(flags),
	)
	if res.Failed() {
		return 0, fmt.Errorf("MessageBoxW failed: %w", res.Err)
	}
	return lowInt32(res.R1), nil
}

// EnableWindow enables or disables a window, reporting whether it was disabled before.
func EnableWindow(hwnd windows.Handle, enable bool) (wasDisabled bool) {
	return lowDWORD(procEnableWindow.Call(uintptr(hwnd), boolToUintptr(enable)).R1) != 0
}

// SetFocus gives the keyboard focus to a window of the calling thread.
func SetFocus(hwnd windows.Handle) WinResult {
	return procSetFocus.Call(uintptr(hwnd))
}

// GetSysColor returns a system color (COLORREF) by its COLOR_* index.
func GetSysColor(index int32) uint32 {
	// #nosec G115
	return lowDWORD(procGetSysColor.Call(uintptr(index)).R1)
}

// GetSysColorBrush returns the system's brush for a COLOR_* index. It is owned by the system, never delete it.
func GetSysColorBrush(index int32) (windows.Handle, WinResult) {
	// #nosec G115
	res := procGetSysColorBrush.Call(uintptr(index))
	return windows.Handle(res.R1), res
}