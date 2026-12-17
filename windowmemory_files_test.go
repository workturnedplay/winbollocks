//go:build windows && amd64

package main

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/workturnedplay/wincoe"
)

func newTestMemoryFiles(t *testing.T) *windowMemoryFiles {
	t.Helper()
	var lg atomic.Pointer[slog.Logger]
	lg.Store(slog.New(slog.NewTextHandler(io.Discard, nil)))
	dir := t.TempDir()
	f, err := newWindowMemoryFiles(filepath.Join(dir, "rules.ini"), filepath.Join(dir, "state.json"), wincoe.NewWin11SafeFileWriter(true, 1, 1, &lg))
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// registeredStore registers a Notepad window titled title the way the runtime will: a store holding its auto rule
// and slot, with the rule appended to the rules file.
func registeredStore(t *testing.T, f *windowMemoryFiles, title string) (*windowMemoryStore, fileStamp) {
	t.Helper()
	st := &windowMemoryStore{}
	res, err := st.toggleWindow(testNotepadIdentity(title), nil, "L", testPlace, true)
	if err != nil {
		t.Fatal(err)
	}
	sugg, _ := suggestTitlePattern(title)
	stamp, err := f.appendRuleToFile(res.Rule, sugg)
	if err != nil {
		t.Fatal(err)
	}
	return st, stamp
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func snapshotAt(t *testing.T, left int32) *windowMemoryStore {
	t.Helper()
	st := &windowMemoryStore{}
	if _, err := st.toggleWindow(testNotepadIdentity("x"), nil, "L", windowPlacement{Rect: testRect(left, 0, left+400, 300)}, true); err != nil {
		t.Fatal(err)
	}
	return st
}

// mustSucceed stops the test if err isn't nil.
func mustSucceed(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func mustWriteFile(t *testing.T, path string, data []byte) {
	t.Helper()
	mustSucceed(t, os.WriteFile(path, data, 0o600)) //nolint:gosec // G703: test-only, every caller passes a path under t.TempDir()
}

func mustMarshalState(t *testing.T, st *windowMemoryStore) []byte {
	t.Helper()
	data, err := st.marshalState()
	mustSucceed(t, err)
	return data
}

// mustWriteState writes st's state file through f, the way the state writer does.
func mustWriteState(t *testing.T, f *windowMemoryFiles, st *windowMemoryStore) {
	t.Helper()
	mustSucceed(t, f.writeState(mustMarshalState(t, st)))
}

// appendToTestFile appends text to the existing file at path, like a user editing it.
func appendToTestFile(t *testing.T, path, text string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	mustSucceed(t, err)
	mustWriteFile(t, path, append(raw, text...))
}

// stateLeft returns the Left of rule r1's slot 0 as the state file currently has it (ok false if it isn't there/parsable).
func stateLeft(f *windowMemoryFiles) (int32, bool) {
	data, err := os.ReadFile(f.statePath)
	if err != nil {
		return 0, false
	}
	res, err := parseStateFile(data)
	if err != nil || len(res.Slots["r1"]) != 1 || len(res.Slots["r1"][0].Entries) != 1 {
		return 0, false
	}
	return res.Slots["r1"][0].Entries[0].Placement.Rect.Left, true
}

func TestReadFileLimited(t *testing.T) {
	dir := t.TempDir()
	data, stamp, err := readFileLimited(filepath.Join(dir, "missing"), 10)
	if err != nil || data != nil || stamp.Exists {
		t.Errorf("a missing file is no error: %v %v %+v", data, err, stamp)
	}
	p := filepath.Join(dir, "f")
	mustWriteFile(t, p, []byte("0123456789"))
	if data, stamp, err := readFileLimited(p, 10); err != nil || string(data) != "0123456789" || !stamp.Exists || stamp.Size != 10 {
		t.Errorf("exactly the limit: %q %+v err=%v", data, stamp, err)
	}
	if _, _, err := readFileLimited(p, 9); !errors.Is(err, errFileTooBig) {
		t.Errorf("over the limit: %v", err)
	}
	if _, _, err := readFileLimited(dir, 10); err == nil {
		t.Error("a directory must be refused")
	}
	if _, err := statFileStamp(dir); !errors.Is(err, errNotRegularFile) {
		t.Errorf("statFileStamp of a directory: %v", err)
	}
	a := fileStamp{Exists: true, ModTime: time.Unix(5, 0), Size: 3}
	if !a.equal(a) || a.equal(fileStamp{Exists: true, ModTime: time.Unix(5, 0), Size: 4}) || a.equal(fileStamp{}) {
		t.Error("fileStamp.equal")
	}
}

func TestLoadAllFirstRun(t *testing.T) {
	f := newTestMemoryFiles(t)
	load, err := f.loadAll()
	if err != nil {
		t.Fatal(err)
	}
	if r, s := load.Store.counts(); r != 0 || s != 0 || len(load.Problems) != 0 || load.RulesStamp.Exists {
		t.Errorf("first run: %+v", load)
	}
	for _, p := range []string{f.rulesPath, f.statePath} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("loading must not create %q: %v", p, err)
		}
	}
}

func TestRulesFileAppendAndRemove(t *testing.T) {
	f := newTestMemoryFiles(t)
	st, stamp := registeredStore(t, f, "Untitled - Notepad")

	raw, err := os.ReadFile(f.rulesPath)
	if err != nil || !strings.HasPrefix(string(raw), rulesFileHeader) {
		t.Fatalf("a new rules file must start with the documenting header: %v", err)
	}
	load, err := f.loadAll()
	if err != nil {
		t.Fatal(err)
	}
	if r, _ := load.Store.counts(); r != 1 || len(load.Problems) != 0 || !load.RulesStamp.equal(stamp) {
		t.Errorf("after append: %+v (stamp from append %+v)", load, stamp)
	}

	if _, dupErr := f.appendRuleToFile(st.ruleByID("r1"), ""); !errors.Is(dupErr, errDuplicateRuleID) {
		t.Errorf("appending an id the file already has: %v", dupErr)
	}
	if _, nilErr := f.appendRuleToFile(nil, ""); !errors.Is(nilErr, errInvalidRule) {
		t.Errorf("nil rule: %v", nilErr)
	}

	removedStamp, err := f.removeRuleFromFile("R1")
	if err != nil {
		t.Fatal(err)
	}
	load, err = f.loadAll()
	if err != nil {
		t.Fatal(err)
	}
	if r, _ := load.Store.counts(); r != 0 {
		t.Errorf("rule must be gone, %d left", r)
	}
	again, err := f.removeRuleFromFile("r1")
	if err != nil || !again.equal(removedStamp) {
		t.Errorf("removing a missing rule must write nothing: %+v vs %+v err=%v", again, removedStamp, err)
	}
	after, err := os.ReadFile(f.rulesPath)
	if err != nil || !strings.HasPrefix(string(after), rulesFileHeader) {
		t.Errorf("the rest of the file must survive: %v", err)
	}

	f2 := newTestMemoryFiles(t)
	if s, err := f2.removeRuleFromFile("r1"); err != nil || s.Exists {
		t.Errorf("removing from a missing file: %+v err=%v", s, err)
	}
	if _, err := os.Stat(f2.rulesPath); !errors.Is(err, os.ErrNotExist) {
		t.Error("removing must not create the rules file")
	}
}

func TestRulesChanged(t *testing.T) {
	f := newTestMemoryFiles(t)
	_, stamp := registeredStore(t, f, "Untitled - Notepad")
	if changed, _, err := f.rulesChanged(stamp); err != nil || changed {
		t.Errorf("nothing changed: %v %v", changed, err)
	}

	appendToTestFile(t, f.rulesPath, "# edited by the user\n")
	changed, cur, err := f.rulesChanged(stamp)
	if err != nil || !changed || cur.equal(stamp) {
		t.Errorf("an edit must be noticed: %v %+v err=%v", changed, cur, err)
	}
}

func TestLoadAllRestoresStateFromDisk(t *testing.T) {
	f := newTestMemoryFiles(t)
	st, _ := registeredStore(t, f, "Untitled - Notepad")
	mustWriteState(t, f, st)
	load, err := f.loadAll()
	if err != nil {
		t.Fatal(err)
	}
	if r, s := load.Store.counts(); r != 1 || s != 1 || len(load.Problems) != 0 || load.StateRecoveredFromStaging || load.StateQuarantinedAs != "" {
		t.Errorf("round trip: %+v", load)
	}
}

func TestStateLeftoverStagingIsTheNewestCopy(t *testing.T) {
	f := newTestMemoryFiles(t)
	st, _ := registeredStore(t, f, "Untitled - Notepad")
	oldData := mustMarshalState(t, st)
	mustSucceed(t, st.ruleByID("r1").Slots[0].set("L", windowPlacement{Rect: testRect(300, 300, 900, 800), State: windowStateNormal}))
	newData := mustMarshalState(t, st)
	staging := stagingPathOf(f.statePath)
	mustWriteFile(t, f.statePath, oldData)
	mustWriteFile(t, staging, newData)

	load, err := f.loadAll()
	if err != nil {
		t.Fatal(err)
	}
	if !load.StateRecoveredFromStaging {
		t.Fatalf("must recover from the staging copy: %+v", load.Problems)
	}
	p, _, ok := load.Store.ruleByID("r1").Slots[0].lookup("L")
	if !ok || p.Rect.Left != 300 {
		t.Errorf("the staging copy is the newest: %+v", p)
	}
	if got, err := os.ReadFile(f.statePath); err != nil || !bytes.Equal(got, newData) {
		t.Errorf("the state file must now hold the recovered copy: err=%v", err)
	}
	if fi, err := os.Stat(staging); err == nil && fi.Size() != 0 {
		t.Errorf("the staging file must be removed or emptied, it has %d bytes", fi.Size())
	}
}

func TestUnusableLeftoverStagingIsIgnoredAndLeftAlone(t *testing.T) {
	f := newTestMemoryFiles(t)
	st, _ := registeredStore(t, f, "Untitled - Notepad")
	data := mustMarshalState(t, st)
	staging := stagingPathOf(f.statePath)
	mustWriteFile(t, f.statePath, data)
	mustWriteFile(t, staging, []byte(`{"version": 1, "rul`)) // cut off mid-write
	load, err := f.loadAll()
	if err != nil {
		t.Fatal(err)
	}
	if load.StateRecoveredFromStaging {
		t.Error("a half-written staging copy must not be used")
	}
	if _, s := load.Store.counts(); s != 1 {
		t.Errorf("the state file itself must be used: %d slots", s)
	}
	found := false
	for _, p := range load.Problems {
		found = found || errors.Is(p, errStagingLeftover)
	}
	if !found {
		t.Errorf("the leftover must be reported: %v", load.Problems)
	}
	if got, err := os.ReadFile(staging); err != nil || string(got) != `{"version": 1, "rul` {
		t.Errorf("the unusable leftover must be left untouched: %q err=%v", got, err)
	}
}

func TestUnusableStateFileIsMovedAside(t *testing.T) {
	for name, content := range map[string][]byte{
		"garbage":    []byte("not json"),
		"newer":      []byte(`{"version": 99}`),
		"oversized":  bytes.Repeat([]byte{' '}, maxStateFileBytes+1),
		"wrong type": []byte(`[1,2,3]`),
	} {
		f := newTestMemoryFiles(t)
		mustWriteFile(t, f.statePath, content)
		load, err := f.loadAll()
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if load.StateQuarantinedAs == "" || len(load.Problems) == 0 {
			t.Errorf("%s: must be quarantined and reported: %+v", name, load)
			continue
		}
		if _, err := os.Stat(f.statePath); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: the unusable file must no longer be at the state path: %v", name, err)
		}
		if got, err := os.ReadFile(load.StateQuarantinedAs); err != nil || !bytes.Equal(got, content) {
			t.Errorf("%s: the moved-aside copy must be intact: err=%v", name, err)
		}
	}
}

func TestReloadRulesKeepsSlotsOfRejectedSection(t *testing.T) {
	f := newTestMemoryFiles(t)
	st, stamp := registeredStore(t, f, "Untitled - Notepad")

	const broken = "[rule r1]\nexe = notepad.exe\nclass = Notepad\ntitle = a^b\n"
	mustWriteFile(t, f.rulesPath, []byte(broken))
	if changed, _, err := f.rulesChanged(stamp); err != nil || !changed {
		t.Fatalf("the edit must be noticed: %v %v", changed, err)
	}
	load, err := f.reloadRules(st)
	if err != nil {
		t.Fatal(err)
	}
	if load.Store.ruleByID("r1") != nil || len(load.Problems) == 0 {
		t.Errorf("the broken section must be rejected and reported: %+v", load.Problems)
	}
	data := mustMarshalState(t, load.Store)
	if res, parseErr := parseStateFile(data); parseErr != nil || len(res.Slots["r1"]) != 1 {
		t.Errorf("the slots must survive while the section is broken: %+v err=%v", res.Slots, parseErr)
	}

	const fixed = "[rule r1]\nexe = notepad.exe\nclass = Notepad\ntitle = *\n"
	mustWriteFile(t, f.rulesPath, []byte(fixed))
	load, err = f.reloadRules(load.Store)
	if err != nil || load.Store.ruleByID("r1") == nil || len(load.Store.ruleByID("r1").Slots) != 1 {
		t.Errorf("fixing the section must give the rule its slots back: err=%v problems=%v", err, load.Problems)
	}
	if _, err := f.reloadRules(nil); !errors.Is(err, errNilStore) {
		t.Errorf("nil store: %v", err)
	}
}

func TestNewWindowMemoryFilesValidation(t *testing.T) {
	var lg atomic.Pointer[slog.Logger]
	lg.Store(slog.New(slog.NewTextHandler(io.Discard, nil)))
	w := wincoe.NewWin11SafeFileWriter(true, 1, 1, &lg)
	if _, err := newWindowMemoryFiles("", "s", w); !errors.Is(err, errFilesSetup) {
		t.Errorf("empty rules path: %v", err)
	}
	if _, err := newWindowMemoryFiles("r", " ", w); !errors.Is(err, errFilesSetup) {
		t.Errorf("blank state path: %v", err)
	}
	if _, err := newWindowMemoryFiles("r", "s", nil); !errors.Is(err, errFilesSetup) {
		t.Errorf("nil writer: %v", err)
	}
}

func newTestWriter(t *testing.T, f *windowMemoryFiles, debounce, maxDelay time.Duration, errs chan<- error) *windowStateWriter {
	t.Helper()
	w, err := newWindowStateWriter(f, debounce, maxDelay, func(e error) { errs <- e })
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func TestStateWriterWritesTheLatestSnapshot(t *testing.T) {
	f := newTestMemoryFiles(t)
	w := newTestWriter(t, f, 20*time.Millisecond, 200*time.Millisecond, make(chan error, 16))
	for _, left := range []int32{10, 20, 30, 40, 50} {
		if err := w.Submit(snapshotAt(t, left)); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, "the last snapshot to be written", func() bool { l, ok := stateLeft(f); return ok && l == 50 })
	if err := w.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
}

func TestStateWriterFlushAndClose(t *testing.T) {
	f := newTestMemoryFiles(t)
	w := newTestWriter(t, f, time.Hour, 2*time.Hour, make(chan error, 16))

	if err := w.Submit(snapshotAt(t, 111)); err != nil {
		t.Fatal(err)
	}
	if _, ok := stateLeft(f); ok {
		t.Fatal("nothing may be written before the debounce is over")
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	if l, ok := stateLeft(f); !ok || l != 111 {
		t.Errorf("Flush must write right now: %d %v", l, ok)
	}

	if err := w.Submit(snapshotAt(t, 222)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if l, ok := stateLeft(f); !ok || l != 222 {
		t.Errorf("Close must write what is pending: %d %v", l, ok)
	}
	if err := w.Submit(snapshotAt(t, 333)); !errors.Is(err, errWriterClosed) {
		t.Errorf("Submit after Close: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Errorf("a second Close must be a no-op: %v", err)
	}
	if err := w.Submit(nil); err == nil {
		t.Error("a nil snapshot must be refused")
	}
}

func TestStateWriterKeepsAFailedSnapshotForTheNextAttempt(t *testing.T) {
	f := newTestMemoryFiles(t)
	f.statePath = filepath.Join(filepath.Dir(f.statePath), "missingdir", "state.json")
	errs := make(chan error, 16)
	w := newTestWriter(t, f, time.Hour, 2*time.Hour, errs)

	if err := w.Submit(snapshotAt(t, 77)); err != nil {
		t.Fatal(err)
	}
	if err := w.Flush(); err == nil {
		t.Fatal("writing into a missing directory must fail")
	}
	if err := os.MkdirAll(filepath.Dir(f.statePath), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := w.Flush(); err != nil {
		t.Fatalf("the failed snapshot must be retried: %v", err)
	}
	if l, ok := stateLeft(f); !ok || l != 77 {
		t.Errorf("retried write: %d %v", l, ok)
	}
	if err := w.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
}

func TestStateWriterReportsBackgroundFailures(t *testing.T) {
	f := newTestMemoryFiles(t)
	f.statePath = filepath.Join(filepath.Dir(f.statePath), "missingdir", "state.json")
	errs := make(chan error, 16)
	w := newTestWriter(t, f, 5*time.Millisecond, 20*time.Millisecond, errs)
	if err := w.Submit(snapshotAt(t, 1)); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-errs:
		if err == nil {
			t.Error("nil error reported")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the background failure must be reported")
	}
	if err := w.Close(); err == nil {
		t.Error("Close retries the kept snapshot and must report that it still fails")
	}
}

func TestStateWriterConcurrentSubmits(t *testing.T) {
	f := newTestMemoryFiles(t)
	w := newTestWriter(t, f, 5*time.Millisecond, 50*time.Millisecond, make(chan error, 64))
	// Built up front: snapshotAt can call t.Fatal, which is only allowed on the test goroutine.
	var snaps [4][25]*windowMemoryStore
	left := int32(0)
	for g := range snaps {
		for i := range snaps[g] {
			snaps[g][i] = snapshotAt(t, left)
			left++
		}
	}
	var wg sync.WaitGroup
	for g := range snaps {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for _, snap := range snaps[g] {
				if err := w.Submit(snap); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	wg.Wait()
	if err := w.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	if _, ok := stateLeft(f); !ok {
		t.Error("something must have been written")
	}
}

func TestNewWindowStateWriterValidation(t *testing.T) {
	f := newTestMemoryFiles(t)
	if _, err := newWindowStateWriter(nil, time.Second, time.Second, nil); !errors.Is(err, errFilesSetup) {
		t.Errorf("nil files: %v", err)
	}
	if _, err := newWindowStateWriter(f, 0, time.Second, nil); !errors.Is(err, errFilesSetup) {
		t.Errorf("zero debounce: %v", err)
	}
	if _, err := newWindowStateWriter(f, 2*time.Second, time.Second, nil); !errors.Is(err, errFilesSetup) {
		t.Errorf("max delay below debounce: %v", err)
	}
}
