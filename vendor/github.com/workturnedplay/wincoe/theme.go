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
	"errors"
	"fmt"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// What's needed to make an ordinary window follow the dark theme: the title bar, the themed controls and custom draw.

// Uxtheme is loaded lazily, only programs that theme something pay for it.
var Uxtheme = windows.NewLazySystemDLL("uxtheme.dll")

// DWMWA_USE_IMMERSIVE_DARK_MODE is the DwmSetWindowAttribute attribute that makes the title bar dark.
const DWMWA_USE_IMMERSIVE_DARK_MODE = 20

// uxthemeAllowDarkModeForWindowOrdinal is uxtheme's undocumented (exported by ordinal only) AllowDarkModeForWindow.
const uxthemeAllowDarkModeForWindowOrdinal = 133

// Window messages (see also the ones in main_api.go and window_controls.go).
const (
	WM_SETREDRAW      = 0x000B
	WM_SETTEXT        = 0x000C
	WM_ERASEBKGND     = 0x0014
	WM_SYSCOLORCHANGE = 0x0015
	WM_NOTIFY         = 0x004E
	WM_QUERYUISTATE   = 0x0129
	WM_CTLCOLORBTN    = 0x0135
	WM_THEMECHANGED   = 0x031A

	// UISF_HIDEFOCUS in WM_QUERYUISTATE's answer: focus rectangles aren't to be drawn (no keyboard use so far).
	UISF_HIDEFOCUS = 0x1
)

// STATIC control styles.
const (
	SS_CENTER   = 0x00000001
	SS_NOPREFIX = 0x00000080
)

// Custom draw: the WM_NOTIFY code, its stage, return values and item states.
const (
	// NM_CUSTOMDRAW is -12 as the UINT it arrives as.
	NM_CUSTOMDRAW uint32 = ^uint32(11)

	CDDS_PREPAINT = 0x00000001

	CDRF_DODEFAULT   = 0x00000000
	CDRF_SKIPDEFAULT = 0x00000004

	CDIS_SELECTED = 0x0001
	CDIS_DISABLED = 0x0004
	CDIS_FOCUS    = 0x0010
	CDIS_HOT      = 0x0040
)

// Theme parts and states of the BUTTON class. The unchecked states are normal, hot, pressed, disabled in that order,
// the checked ones follow in the same order.
const (
	BP_CHECKBOX = 3

	CBS_UNCHECKEDNORMAL = 1

	// TS_DRAW asks GetThemePartSize for the size the part is drawn at.
	TS_DRAW = 2
)

// RedrawWindow flags.
const (
	RDW_INVALIDATE  = 0x0001
	RDW_ERASE       = 0x0004
	RDW_ALLCHILDREN = 0x0080
	RDW_FRAME       = 0x0400
)

// High contrast, for SystemParametersInfo.
const (
	SPI_GETHIGHCONTRAST = 0x0042
	HCF_HIGHCONTRASTON  = 0x00000001
)

// ErrSetTextRefused is wrapped by SetWindowText when the window didn't take the text.
var ErrSetTextRefused = errors.New("the window didn't accept the text")

// SIZE is a width and a height.
type SIZE struct {
	CX, CY int32
}

// NMHDR is the start of every WM_NOTIFY structure.
type NMHDR struct {
	HwndFrom windows.Handle
	IDFrom   uintptr
	Code     uint32
}

// NMCUSTOMDRAW is what NM_CUSTOMDRAW's lParam points to (80 bytes).
type NMCUSTOMDRAW struct {
	Hdr         NMHDR
	DwDrawStage uint32
	Hdc         windows.Handle
	Rc          RECT
	DwItemSpec  uintptr
	UItemState  uint32
	LItemlParam uintptr
}

// HIGHCONTRAST is HIGHCONTRASTW (16 bytes).
type HIGHCONTRAST struct {
	CbSize            uint32
	DwFlags           uint32
	LpszDefaultScheme *uint16
}

var (
	procSetWindowTheme        = NewLazyBoundProc3(Uxtheme, "SetWindowTheme", CheckHRESULT)
	procOpenThemeData         = NewLazyBoundProc2(Uxtheme, "OpenThemeData", CheckNull)
	procCloseThemeData        = NewLazyBoundProc1(Uxtheme, "CloseThemeData", CheckHRESULT)
	procDrawThemeBackground   = NewLazyBoundProc6(Uxtheme, "DrawThemeBackground", CheckHRESULT)
	procGetThemePartSize      = NewLazyBoundProc7(Uxtheme, "GetThemePartSize", CheckHRESULT)
	procDwmSetWindowAttribute = NewLazyBoundProc4(Dwmapi, "DwmSetWindowAttribute", CheckHRESULT)
	procDrawFocusRect         = NewBoundProc2(User32, "DrawFocusRect", CheckBool)
	procRedrawWindow          = NewBoundProc4(User32, "RedrawWindow", CheckBool)
)

// SetWindowTheme makes hwnd use the visual style of subAppName (eg. "DarkMode_Explorer"); "" goes back to the default.
func SetWindowTheme(hwnd windows.Handle, subAppName string) error {
	var namePtr *uint16
	if subAppName != "" {
		p, err := windows.UTF16PtrFromString(subAppName)
		if err != nil {
			return fmt.Errorf("SetWindowTheme: converting %q to UTF-16: %w", subAppName, err)
		}
		namePtr = p
	}
	if res := procSetWindowTheme.Call(uintptr(hwnd), uintptr(unsafe.Pointer(namePtr)), 0); res.Failed() {
		return fmt.Errorf("SetWindowTheme(HWND=0x%X, %q) failed: %w", hwnd, subAppName, res.Err)
	}
	return nil
}

// AllowDarkModeForWindow opts hwnd in (or out) of the dark variants of the system's visual styles.
func AllowDarkModeForWindow(hwnd windows.Handle, allow bool) error {
	if err := Uxtheme.Load(); err != nil {
		return fmt.Errorf("AllowDarkModeForWindow: loading uxtheme.dll: %w", err)
	}
	addr, err := windows.GetProcAddressByOrdinal(windows.Handle(Uxtheme.Handle()), uxthemeAllowDarkModeForWindowOrdinal)
	if err != nil {
		return fmt.Errorf("AllowDarkModeForWindow: uxtheme ordinal %d not found: %w", uxthemeAllowDarkModeForWindowOrdinal, err)
	}
	if _, _, errno := syscall.SyscallN(addr, uintptr(hwnd), boolToUintptr(allow)); errno != 0 {
		return fmt.Errorf("AllowDarkModeForWindow(HWND=0x%X) reported: %w", hwnd, errno)
	}
	return nil
}

// DwmSetImmersiveDarkMode makes hwnd's title bar dark or light.
func DwmSetImmersiveDarkMode(hwnd windows.Handle, dark bool) error {
	var value int32 // BOOL
	if dark {
		value = 1
	}
	res := procDwmSetWindowAttribute.Call(
		uintptr(hwnd),
		uintptr(DWMWA_USE_IMMERSIVE_DARK_MODE),
		uintptr(unsafe.Pointer(&value)),
		unsafe.Sizeof(value),
	)
	if res.Failed() {
		return fmt.Errorf("DwmSetWindowAttribute(DWMWA_USE_IMMERSIVE_DARK_MODE) on HWND=0x%X failed: %w", hwnd, res.Err)
	}
	return nil
}

// OpenThemeData opens the theme data of a window class (eg. "Button") as hwnd sees it; close it with CloseThemeData.
func OpenThemeData(hwnd windows.Handle, classList string) (windows.Handle, error) {
	classPtr, err := windows.UTF16PtrFromString(classList)
	if err != nil {
		return 0, fmt.Errorf("OpenThemeData: converting %q to UTF-16: %w", classList, err)
	}
	res := procOpenThemeData.Call(uintptr(hwnd), uintptr(unsafe.Pointer(classPtr)))
	if res.Failed() {
		return 0, fmt.Errorf("OpenThemeData(HWND=0x%X, %q) failed: %w", hwnd, classList, res.Err)
	}
	return windows.Handle(res.R1), nil
}

// CloseThemeData closes theme data opened by OpenThemeData.
func CloseThemeData(theme windows.Handle) error {
	if res := procCloseThemeData.Call(uintptr(theme)); res.Failed() {
		return fmt.Errorf("CloseThemeData(0x%X) failed: %w", theme, res.Err)
	}
	return nil
}

// DrawThemeBackground draws a theme part in a state into rect.
func DrawThemeBackground(theme, hdc windows.Handle, part, state int32, rect *RECT) error {
	res := procDrawThemeBackground.Call(
		uintptr(theme),
		uintptr(hdc),
		// #nosec G115
		uintptr(part),
		// #nosec G115
		uintptr(state),
		uintptr(unsafe.Pointer(rect)),
		0, // no clip rect
	)
	if res.Failed() {
		return fmt.Errorf("DrawThemeBackground(part %d, state %d) failed: %w", part, state, res.Err)
	}
	return nil
}

// GetThemePartSize returns the size of a theme part; sizeKind is one of the TS_* constants.
func GetThemePartSize(theme, hdc windows.Handle, part, state, sizeKind int32) (SIZE, error) {
	var size SIZE
	res := procGetThemePartSize.Call(
		uintptr(theme),
		uintptr(hdc),
		// #nosec G115
		uintptr(part),
		// #nosec G115
		uintptr(state),
		0, // no drawing rect
		// #nosec G115
		uintptr(sizeKind),
		uintptr(unsafe.Pointer(&size)),
	)
	if res.Failed() {
		return SIZE{}, fmt.Errorf("GetThemePartSize(part %d, state %d) failed: %w", part, state, res.Err)
	}
	return size, nil
}

// DrawFocusRect draws (XOR) the dotted keyboard focus rectangle.
func DrawFocusRect(hdc windows.Handle, rect *RECT) WinResult {
	return procDrawFocusRect.Call(uintptr(hdc), uintptr(unsafe.Pointer(rect)))
}

// RedrawWindow invalidates (and more, see the RDW_* flags) all of hwnd.
func RedrawWindow(hwnd windows.Handle, flags uint32) WinResult {
	return procRedrawWindow.Call(uintptr(hwnd), 0, 0, uintptr(flags))
}

// SetWindowText sets the text of a window of the calling process.
func SetWindowText(hwnd windows.Handle, text string) error {
	textPtr, err := windows.UTF16PtrFromString(text)
	if err != nil {
		return fmt.Errorf("SetWindowText: converting the text to UTF-16: %w", err)
	}
	if SendMessage(hwnd, WM_SETTEXT, 0, uintptr(unsafe.Pointer(textPtr))) == 0 {
		return fmt.Errorf("SetWindowText(HWND=0x%X): %w", hwnd, ErrSetTextRefused)
	}
	return nil
}

// IsHighContrastOn reports whether the user turned on a high contrast theme.
func IsHighContrastOn() (bool, error) {
	var hc HIGHCONTRAST
	hc.CbSize = uint32(unsafe.Sizeof(hc))
	if res := SystemParametersInfo(SPI_GETHIGHCONTRAST, hc.CbSize, unsafe.Pointer(&hc), 0); res.Failed() {
		return false, fmt.Errorf("IsHighContrastOn: SystemParametersInfo(SPI_GETHIGHCONTRAST) failed: %w", res.Err)
	}
	return hc.DwFlags&HCF_HIGHCONTRASTON != 0, nil
}