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
	"slices"
	"sync/atomic"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	"github.com/workturnedplay/wincoe"
)

// The settings window's LOOK: it follows the "app mode" of Windows (Settings > Personalization > Colors), like the
// tray menu does. Windows only darkens menus by itself, a window has to do it: the title bar (DWM), the push buttons
// and the scrollbar (the "DarkMode_Explorer" visual style), the backgrounds (brushes of our own), and the checkboxes,
// whose themed text is always black, so in dark mode they are custom drawn. High contrast themes keep the system colors.
// The custom draw needs common controls v6, ie. the manifest of gen_ico_resource.go; without it the controls are the
// classic ones.

const (
	personalizeKeyPath    = `Software\Microsoft\Windows\CurrentVersion\Themes\Personalize`
	appsUseLightThemeName = "AppsUseLightTheme"
	settingsDarkThemeName = "DarkMode_Explorer"

	settingsRedrawFlags = wincoe.RDW_INVALIDATE | wincoe.RDW_ERASE | wincoe.RDW_ALLCHILDREN | wincoe.RDW_FRAME
)

// settingsPalette holds the settings window's colors (COLORREFs).
type settingsPalette struct {
	dark                                    bool
	windowBg, panelBg, text, dimText, frame uint32
}

var darkSettingsPalette = settingsPalette{
	dark:     true,
	windowBg: 0x00202020,
	panelBg:  0x002B2B2B,
	text:     0x00FFFFFF,
	dimText:  0x00808080,
	frame:    0x00606060,
}

var lastSettingsDrawErrorLogTime atomic.Int64

func lightSettingsPalette() settingsPalette {
	return settingsPalette{
		windowBg: wincoe.GetSysColor(wincoe.COLOR_BTNFACE),
		panelBg:  wincoe.GetSysColor(wincoe.COLOR_WINDOW),
		text:     wincoe.GetSysColor(wincoe.COLOR_WINDOWTEXT),
		dimText:  wincoe.GetSysColor(wincoe.COLOR_GRAYTEXT),
		frame:    wincoe.GetSysColor(wincoe.COLOR_BTNSHADOW),
	}
}

// appsUseDarkTheme reads the user's app mode. A missing key or value means light (the Windows default).
func appsUseDarkTheme() (dark bool, err error) {
	k, openErr := registry.OpenKey(registry.CURRENT_USER, personalizeKeyPath, registry.QUERY_VALUE)
	if openErr != nil {
		if errors.Is(openErr, registry.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("appsUseDarkTheme: opening HKCU\\%s: %w", personalizeKeyPath, openErr)
	}
	defer func() {
		if closeErr := k.Close(); closeErr != nil {
			dark, err = false, errors.Join(err, fmt.Errorf("appsUseDarkTheme: closing HKCU\\%s: %w", personalizeKeyPath, closeErr))
		}
	}()
	light, _, valueErr := k.GetIntegerValue(appsUseLightThemeName)
	if valueErr != nil {
		if errors.Is(valueErr, registry.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("appsUseDarkTheme: reading %s: %w", appsUseLightThemeName, valueErr)
	}
	return light == 0, nil
}

// currentSettingsPalette is the palette the window should have right now.
func currentSettingsPalette() settingsPalette {
	highContrast, err := wincoe.IsHighContrastOn()
	if err != nil {
		logf("settings window: assuming no high contrast: %v", err)
	}
	if highContrast {
		return lightSettingsPalette() // ie. the system colors, which are the high contrast ones then
	}
	dark, err := appsUseDarkTheme()
	if err != nil {
		logf("settings window: assuming the light theme: %v", err)
	}
	if dark {
		return darkSettingsPalette
	}
	return lightSettingsPalette()
}

/* ---------------- Brushes ---------------- */

type settingsBrushes struct {
	window, panel, frame windows.Handle
}

func newSettingsBrushes(p settingsPalette) (settingsBrushes, error) {
	var b settingsBrushes
	for _, wanted := range [...]struct {
		dst   *windows.Handle
		color uint32
	}{{&b.window, p.windowBg}, {&b.panel, p.panelBg}, {&b.frame, p.frame}} {
		brush, res := wincoe.GdiCreateSolidBrush(wanted.color)
		if res.Failed() {
			b.delete()
			return settingsBrushes{}, fmt.Errorf("newSettingsBrushes: CreateSolidBrush(0x%06X) failed: %w", wanted.color, res.Err)
		}
		*wanted.dst = brush
	}
	return b, nil
}

func (b *settingsBrushes) delete() {
	deleteGDIObject(b.window)
	deleteGDIObject(b.panel)
	deleteGDIObject(b.frame)
	*b = settingsBrushes{}
}

/* ---------------- Applying ---------------- */

func redrawSettingsHWND(hwnd windows.Handle) {
	if res := wincoe.RedrawWindow(hwnd, settingsRedrawFlags); res.Failed() {
		logf("redrawSettingsHWND: RedrawWindow(HWND=0x%X) failed: %v", hwnd, res.Err)
	}
}

// applyTheme gives the window and everything in it the look of p.
func (w *settingsWindow) applyTheme(p settingsPalette) error {
	brushes, err := newSettingsBrushes(p)
	if err != nil {
		return fmt.Errorf("applyTheme: %w", err)
	}
	w.brushes.delete()
	w.brushes, w.palette = brushes, p
	w.closeCheckboxTheme()

	if dwmErr := wincoe.DwmSetImmersiveDarkMode(w.hwnd, p.dark); dwmErr != nil {
		logf("settings window: applyTheme: %v", dwmErr)
	}
	subApp := ""
	if p.dark {
		subApp = settingsDarkThemeName
	}
	// the viewport owns the scrollbar
	for _, hwnd := range append(w.controlHWNDs(), w.viewport) {
		if allowErr := wincoe.AllowDarkModeForWindow(hwnd, p.dark); allowErr != nil {
			logf("settings window: applyTheme: %v", allowErr)
		}
		if themeErr := wincoe.SetWindowTheme(hwnd, subApp); themeErr != nil {
			logf("settings window: applyTheme: %v", themeErr)
		}
	}
	redrawSettingsHWND(w.hwnd)
	return nil
}

// refreshTheme re-applies the look if the system's theme or colors changed.
func (w *settingsWindow) refreshTheme() {
	p := currentSettingsPalette()
	if p == w.palette {
		return
	}
	if err := w.applyTheme(p); err != nil {
		logf("settings window: refreshTheme: %v", err)
	}
}

func (w *settingsWindow) closeCheckboxTheme() {
	if w.checkboxTheme == 0 {
		return
	}
	if err := wincoe.CloseThemeData(w.checkboxTheme); err != nil {
		logf("settings window: closeCheckboxTheme: %v", err)
	}
	w.checkboxTheme = 0
}

/* ---------------- Painting ---------------- */

// onColorMessage paints the backgrounds and sets the control colors for the window and its two panels.
func (w *settingsWindow) onColorMessage(hwnd windows.Handle, msg uint32, wParam uintptr) (result uintptr, handled bool) {
	var brush windows.Handle
	if hwnd == w.hwnd {
		brush = w.brushes.window
	}
	if hwnd == w.viewport || hwnd == w.canvas {
		brush = w.brushes.panel
	}
	if brush == 0 {
		return 0, false
	}
	switch msg {
	case wincoe.WM_ERASEBKGND:
		var client wincoe.RECT
		if res := wincoe.GetClientRect(hwnd, &client); res.Failed() {
			logf("settings window: erase: GetClientRect failed: %v", res.Err)
			return 0, false
		}
		if res := wincoe.FillRect(windows.Handle(wParam), &client, brush); res.Failed() {
			logf("settings window: erase: FillRect failed: %v", res.Err)
			return 0, false
		}
		return 1, true
	case wincoe.WM_CTLCOLORSTATIC, wincoe.WM_CTLCOLORBTN:
		prepareSettingsDC(windows.Handle(wParam), w.palette.text)
		return uintptr(brush), true
	}
	return 0, false
}

// checkboxThemeState is the theme state of a checkbox with the custom draw item state itemState.
func checkboxThemeState(checked bool, itemState uint32) int32 {
	state := int32(wincoe.CBS_UNCHECKEDNORMAL)
	switch {
	case itemState&wincoe.CDIS_DISABLED != 0:
		state += 3
	case itemState&wincoe.CDIS_SELECTED != 0: // pressed
		state += 2
	case itemState&wincoe.CDIS_HOT != 0:
		state++
	}
	if checked {
		state += 4
	}
	return state
}

// onCustomDraw answers NM_CUSTOMDRAW of a checkbox.
func (w *settingsWindow) onCustomDraw(cd *wincoe.NMCUSTOMDRAW) uintptr {
	if !w.palette.dark || cd.DwDrawStage != wincoe.CDDS_PREPAINT {
		return wincoe.CDRF_DODEFAULT
	}
	i := slices.IndexFunc(w.controls, func(c settingsControl) bool { return c.hwnd == cd.Hdr.HwndFrom })
	if i < 0 {
		return wincoe.CDRF_DODEFAULT // a push button
	}
	if err := w.drawCheckbox(cd, w.controls[i]); err != nil {
		if rateLimitedLogDue(&lastSettingsDrawErrorLogTime, time.Second) {
			logf("settings window: leaving a checkbox to the system to draw: %v (log rate-limited to 1/sec)", err)
		}
		return wincoe.CDRF_DODEFAULT
	}
	return wincoe.CDRF_SKIPDEFAULT
}

// drawCheckbox paints all of a checkbox: the themed glyph, the word-wrapped label and the keyboard focus rectangle.
func (w *settingsWindow) drawCheckbox(cd *wincoe.NMCUSTOMDRAW, c settingsControl) error {
	if w.checkboxTheme == 0 {
		theme, err := wincoe.OpenThemeData(c.hwnd, "Button")
		if err != nil {
			return fmt.Errorf("drawCheckbox: %w", err)
		}
		w.checkboxTheme = theme
	}
	area := cd.Rc
	if res := wincoe.FillRect(cd.Hdc, &area, w.brushes.panel); res.Failed() {
		return fmt.Errorf("drawCheckbox: FillRect failed: %w", res.Err)
	}
	state := checkboxThemeState(w.checked(c.hwnd), cd.UItemState)
	size, err := wincoe.GetThemePartSize(w.checkboxTheme, cd.Hdc, wincoe.BP_CHECKBOX, state, wincoe.TS_DRAW)
	if err != nil {
		return fmt.Errorf("drawCheckbox: %w", err)
	}
	top := area.Top + max(w.lineHeight-size.CY, 0)/2 // level with the first line of the text
	glyph := wincoe.RECT{Left: area.Left, Top: top, Right: area.Left + size.CX, Bottom: top + size.CY}
	if drawErr := wincoe.DrawThemeBackground(w.checkboxTheme, cd.Hdc, wincoe.BP_CHECKBOX, state, &glyph); drawErr != nil {
		return fmt.Errorf("drawCheckbox: %w", drawErr)
	}

	color := w.palette.text
	if cd.UItemState&wincoe.CDIS_DISABLED != 0 {
		color = w.palette.dimText
	}
	prepareSettingsDC(cd.Hdc, color)
	label, convErr := windows.UTF16PtrFromString(menuEscape(c.item.label))
	if convErr != nil {
		return fmt.Errorf("drawCheckbox: converting the label to UTF-16: %w", convErr)
	}
	textRect := wincoe.RECT{Left: glyph.Right + w.px(settingsGlyphGap), Top: area.Top, Right: area.Right, Bottom: area.Bottom}
	fontErr := withSelectedFont(cd.Hdc, w.font, func() error {
		if res := wincoe.DrawText(cd.Hdc, label, wincoe.DrawTextLengthNullTerminated, &textRect, wincoe.DT_WORDBREAK); res.Failed() {
			return fmt.Errorf("DrawText failed: %w", res.Err)
		}
		return nil
	})
	if fontErr != nil {
		return fmt.Errorf("drawCheckbox: %w", fontErr)
	}
	if cd.UItemState&wincoe.CDIS_FOCUS != 0 && wincoe.SendMessage(c.hwnd, wincoe.WM_QUERYUISTATE, 0, 0)&wincoe.UISF_HIDEFOCUS == 0 {
		if res := wincoe.DrawFocusRect(cd.Hdc, &textRect); res.Failed() {
			return fmt.Errorf("drawCheckbox: DrawFocusRect failed: %w", res.Err)
		}
	}
	return nil
}