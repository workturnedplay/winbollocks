//go:build windows && amd64

package main

import (
	"strings"
	"testing"

	"github.com/workturnedplay/wincoe"
)

func TestCheckboxThemeState(t *testing.T) {
	tests := []struct {
		checked bool
		item    uint32
		want    int32
	}{
		{false, 0, 1},
		{false, wincoe.CDIS_HOT, 2},
		{false, wincoe.CDIS_HOT | wincoe.CDIS_SELECTED, 3},
		{false, wincoe.CDIS_DISABLED | wincoe.CDIS_HOT, 4},
		{true, 0, 5},
		{true, wincoe.CDIS_DISABLED, 8},
	}
	for _, tt := range tests {
		if got := checkboxThemeState(tt.checked, tt.item); got != tt.want {
			t.Errorf("checkboxThemeState(%v, 0x%X) = %d, want %d", tt.checked, tt.item, got, tt.want)
		}
	}
}

func TestSettingsScrollHint(t *testing.T) {
	if got := settingsScrollHint(0, 0); got != "" {
		t.Errorf("everything fits: %q", got)
	}
	for _, tt := range []struct {
		pos         int32
		below, over bool
	}{{0, true, false}, {50, true, true}, {100, false, true}} {
		got := settingsScrollHint(tt.pos, 100)
		if strings.Contains(got, "▼") != tt.below || strings.Contains(got, "▲") != tt.over {
			t.Errorf("at %d of 100: %q", tt.pos, got)
		}
	}
}

func TestWrappedExtentValidFor(t *testing.T) {
	e := wrappedExtent{measuredAt: 300, width: 250, height: 32}
	for width, want := range map[int32]bool{249: false, 250: true, 300: true, 301: false} {
		if got := e.validFor(width); got != want {
			t.Errorf("validFor(%d) = %v, want %v", width, got, want)
		}
	}
	if (wrappedExtent{}).validFor(0) {
		t.Error("nothing measured yet must never be valid")
	}
}

func TestLayoutSettingsItemWidths(t *testing.T) {
	m := settingsLayoutMetrics{Margin: 10, Padding: 10}
	got := layoutSettings(500, m, []settingsGroupSizes{{ItemHeights: []int32{20, 20}, ItemWidths: []int32{100, 9000}}})
	if got.Items[0].Right-got.Items[0].Left != 100 || got.Items[1].Right != 480 {
		t.Errorf("items: %+v", got.Items)
	}
}