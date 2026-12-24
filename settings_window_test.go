//go:build windows && amd64

package main

import (
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/workturnedplay/wincoe"
)

func TestSettingsWindowShowsEverySettingExactlyOnce(t *testing.T) {
	seen := make(map[*atomic.Bool]int)
	for _, g := range settingsGroups() {
		if g.title == "" {
			t.Error("a group without a title")
		}
		for _, item := range g.items {
			if item.label == "" {
				t.Errorf("group %q: an item without a text", g.title)
			}
			seen[item.v]++
		}
	}
	for i := range persistedSettings {
		s := &persistedSettings[i]
		if seen[s.v] != 1 {
			t.Errorf("%s: shown %d times", s.name, seen[s.v])
		}
		if s.def == nil {
			t.Errorf("%s: has no default", s.name)
		}
		delete(seen, s.v)
	}
	if len(seen) != 0 {
		t.Errorf("%d shown setting(s) aren't persisted", len(seen))
	}
}

func TestApplySettingValuesAndCancel(t *testing.T) {
	noLog := findPersistedSetting(&disableFileLogging)
	if noLog == nil {
		t.Fatal("disableFileLogging isn't persisted")
	}
	savedPath, savedSnap, savedNoLog := settingsFilePath, snapToEdgesEnabled.Load(), disableFileLogging.Load()
	savedSkip, savedDisk := noLog.skip, noLog.diskValue
	defer func() {
		settingsFilePath = savedPath
		snapToEdgesEnabled.Store(savedSnap)
		disableFileLogging.Store(savedNoLog)
		noLog.skip, noLog.diskValue = savedSkip, savedDisk
	}()
	settingsFilePath = filepath.Join(t.TempDir(), "s.ini")
	noLog.skip, noLog.diskValue = func() bool { return true }, false
	disableFileLogging.Store(true)
	snapToEdgesEnabled.Store(false)

	contains := func(want ...string) {
		t.Helper()
		data, err := os.ReadFile(settingsFilePath)
		mustSucceed(t, err)
		for _, w := range want {
			if !strings.Contains(string(data), w) {
				t.Errorf("the settings file is missing %q", w)
			}
		}
	}

	snap := takeSettingsSnapshot()
	if n := applySettingValues(settingValues{&snapToEdgesEnabled: true, &disableFileLogging: false}, nil); n != 2 {
		t.Fatalf("changed %d, want 2", n)
	}
	contains("snapToEdgesEnabled = true", "disableFileLogging = false")
	if noLog.skip != nil {
		t.Error("a deliberate change ends the command line override")
	}

	if n := applySettingValues(snap.values, snap.overrides); n != 2 {
		t.Fatalf("Cancel changed %d, want 2", n)
	}
	// The override is back: the live value is on again, the file keeps what it had.
	contains("snapToEdgesEnabled = false", "disableFileLogging = false")
	if !disableFileLogging.Load() || noLog.skip == nil {
		t.Error("Cancel must put the command line override back")
	}
	if n := applySettingValues(snap.values, snap.overrides); n != 0 {
		t.Errorf("nothing left to change, got %d", n)
	}

	// Off and on again through two Applies: the value equals the snapshot again, the override still has to come back.
	applySettingValues(settingValues{&disableFileLogging: false}, nil)
	applySettingValues(settingValues{&disableFileLogging: true}, nil)
	contains("disableFileLogging = true")
	if n := applySettingValues(snap.values, snap.overrides); n != 1 {
		t.Errorf("Cancel must put the override back, changed %d, want 1", n)
	}
	contains("disableFileLogging = false")
	if noLog.skip == nil {
		t.Error("Cancel must put the command line override back even if the value didn't change")
	}
}

func TestSettingsWindowPlacement(t *testing.T) {
	tests := []struct {
		name         string
		work         wincoe.RECT
		wantW, wantH int32
		want         wincoe.RECT
	}{
		{"centered", testRect(0, 0, 1920, 1040), 760, 900, testRect(580, 70, 1340, 970)},
		{"tiny screen", testRect(0, 0, 640, 400), 760, 900, testRect(0, 0, 640, 400)},
		{"monitor left of the primary", testRect(-1920, 0, 0, 1040), 760, 2000, testRect(-1340, 0, -580, 1040)},
	}
	for _, tt := range tests {
		if got := settingsWindowPlacement(tt.work, tt.wantW, tt.wantH); got != tt.want {
			t.Errorf("%s: got %+v, want %+v", tt.name, got, tt.want)
		}
	}
}

func TestLayoutSettings(t *testing.T) {
	m := settingsLayoutMetrics{Margin: 10, Padding: 10, ItemSpacing: 6, GroupSpacing: 8}
	const width = 500
	got := layoutSettings(width, m, []settingsGroupSizes{
		{TitleWidth: 100, TitleHeight: 16, ItemHeights: []int32{20, 40}},
		{TitleWidth: 9000, TitleHeight: 16, ItemHeights: []int32{30}},
	})
	if len(got.Groups) != 2 || len(got.Items) != 3 {
		t.Fatalf("got %d groups and %d items", len(got.Groups), len(got.Items))
	}
	prevBottom := int32(0)
	for i, r := range got.Items {
		if r.Left != 20 || r.Right != width-20 || r.Top < prevBottom {
			t.Errorf("item %d: %+v", i, r)
		}
		prevBottom = r.Bottom
	}
	if f := got.Groups[0].Frame; got.Items[1].Bottom+m.Padding != f.Bottom || got.Groups[1].Title.Top != f.Bottom+m.GroupSpacing {
		t.Errorf("frames: %+v", got.Groups)
	}
	if got.Groups[1].Title.Right > width-20 {
		t.Errorf("a long title must be cut to the frame: %+v", got.Groups[1].Title)
	}
	if got.Height != got.Groups[1].Frame.Bottom+m.Margin {
		t.Errorf("height %d", got.Height)
	}
	if narrow := layoutSettings(0, m, []settingsGroupSizes{{ItemHeights: []int32{5}}}); narrow.Items[0].Right <= narrow.Items[0].Left {
		t.Errorf("even a useless width must give non-empty rects: %+v", narrow.Items[0])
	}
}
