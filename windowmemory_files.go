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
	"io"
	"os"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/workturnedplay/wincoe"
)

// Window position memory, part 4: FILE I/O (no Win32 window calls, no policy about WHAT to remember).
//
// Safety rules this layer keeps:
//   - a file that exists but can't be read is never overwritten (the caller gets an error and must not write);
//   - a state file whose content is unusable is MOVED ASIDE (never deleted, never silently overwritten);
//   - the rules file is the user's: every edit re-reads it right before changing it, only appends/cuts text
//     (see appendRuleSection/removeRuleSection), and backs off if it changed under us;
//   - a non-empty leftover staging file next to the STATE file (an interrupted write, see wincoe's
//     PowerlossFileExtension) is the newest complete copy and is recovered from instead of panicking the next
//     boot the way wincoe's CheckPowerLossFile would; next to the RULES file it is only reported.

var (
	errNotRegularFile  = errors.New("not a regular file")
	errRulesUnreadable = errors.New("the rules file can't be read")
	errStateUnreadable = errors.New("the state file can't be read")
	errStateUnusable   = errors.New("the state file is unusable and couldn't be moved aside")
	errStagingLeftover = errors.New("leftover staging file")
	errRulesEditRace   = errors.New("the rules file kept changing while it was being edited")
	errFilesSetup      = errors.New("invalid window memory files setup")
	errWriterClosed    = errors.New("the state writer is closed")
	errWriterTimeout   = errors.New("the state writer didn't stop in time")
)

// windowRulesFilePath/windowStateFilePath are where the rules and the state files are: inside the config directory,
// set once by applyConfigDir (see configdir.go) before anything reads them.
var (
	windowRulesFilePath = windowRulesFileName
	windowStateFilePath = windowStateFileName
)

const (
	// windowMemoryFilePerm is 0644 not 0600 for the same reason as the settings file's: winbollocks often runs
	// elevated and the user should be able to read/edit these without becoming admin.
	windowMemoryFilePerm os.FileMode = 0o644

	// stateCorruptSuffix is followed by a timestamp when an unusable state file is moved aside.
	stateCorruptSuffix = ".corrupt-"

	fileOpAttempts       = 3
	fileOpBackoff        = 50 * time.Millisecond
	rulesEditMaxAttempts = 3

	// The state writer writes once no snapshot arrived for stateWriteDebounce, but never later than
	// stateWriteMaxDelay after the first unwritten one (continuous sampling must not starve the writes).
	stateWriteDebounce      = 2 * time.Second
	stateWriteMaxDelay      = 10 * time.Second
	stateWriterCloseTimeout = 5 * time.Second
)

/* ---------------- Low-level file helpers ---------------- */

// fileStamp identifies a version of a file well enough to notice that somebody changed it: mtime AND size,
// since mtime alone can be too coarse (or set backwards by a restore).
type fileStamp struct {
	Exists  bool
	ModTime time.Time
	Size    int64
}

func stampOfInfo(fi os.FileInfo) fileStamp {
	return fileStamp{Exists: true, ModTime: fi.ModTime(), Size: fi.Size()}
}

func (a fileStamp) equal(b fileStamp) bool {
	return a.Exists == b.Exists && a.Size == b.Size && a.ModTime.Equal(b.ModTime)
}

// statFileStamp stamps path; a missing file is not an error (Exists is false). Only regular files are accepted.
func statFileStamp(path string) (fileStamp, error) {
	fi, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fileStamp{}, nil
		}
		return fileStamp{}, fmt.Errorf("statFileStamp: %w", err)
	}
	if !fi.Mode().IsRegular() {
		return fileStamp{}, fmt.Errorf("statFileStamp: %q: %w", path, errNotRegularFile)
	}
	return stampOfInfo(fi), nil
}

// readFileLimited reads the regular file at path, refusing anything over maxBytes (errFileTooBig). A missing
// file is not an error: nil data and a stamp with Exists false. The stamp is taken from the same handle the data
// is read from, BEFORE reading, so a change during the read shows up as a different stamp on the next check.
func readFileLimited(path string, maxBytes int64) (data []byte, stamp fileStamp, err error) {
	f, err := os.Open(path) //nolint:gosec // G304: path is always one of this program's own configured file paths, never network input
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fileStamp{}, nil
		}
		return nil, fileStamp{}, fmt.Errorf("readFileLimited: %w", err)
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil && err == nil {
			data, stamp = nil, fileStamp{}
			err = fmt.Errorf("readFileLimited: closing %q: %w", path, closeErr)
		}
	}()

	fi, err := f.Stat()
	if err != nil {
		return nil, fileStamp{}, fmt.Errorf("readFileLimited: stat of the opened %q: %w", path, err)
	}
	if !fi.Mode().IsRegular() {
		return nil, fileStamp{}, fmt.Errorf("readFileLimited: %q: %w", path, errNotRegularFile)
	}
	if fi.Size() > maxBytes {
		return nil, fileStamp{}, fmt.Errorf("readFileLimited: %q is %d bytes, the limit is %d: %w", path, fi.Size(), maxBytes, errFileTooBig)
	}
	data, err = io.ReadAll(io.LimitReader(f, maxBytes+1)) // +1: a file that grew meanwhile is noticed
	if err != nil {
		return nil, fileStamp{}, fmt.Errorf("readFileLimited: reading %q: %w", path, err)
	}
	if int64(len(data)) > maxBytes {
		return nil, fileStamp{}, fmt.Errorf("readFileLimited: %q grew past the limit of %d bytes while being read: %w", path, maxBytes, errFileTooBig)
	}
	return data, stampOfInfo(fi), nil
}

// stagingPathOf is where wincoe's safe writers put the staging copy of path.
func stagingPathOf(path string) string { return path + wincoe.PowerlossFileExtension }

// neutralizeStagingFile makes a staging file harmless: removed, or failing that truncated to 0 bytes (which
// wincoe's CheckPowerLossFile also treats as a benign leftover).
func neutralizeStagingFile(path string) error {
	removeErr := wincoe.RetryFileOp(fileOpAttempts, fileOpBackoff, func() error {
		if rmErr := os.Remove(path); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return fmt.Errorf("remove: %w", rmErr)
		}
		return nil
	})
	if removeErr == nil {
		return nil
	}
	truncErr := wincoe.RetryFileOp(fileOpAttempts, fileOpBackoff, func() error {
		return wincoe.TruncateStagingFileToZero(path, windowMemoryFilePerm)
	})
	if truncErr == nil {
		return nil
	}
	return fmt.Errorf("neutralizeStagingFile: %q could be neither removed (%w) nor truncated: %w", path, removeErr, truncErr)
}

// rulesFileHasID reports whether the parsed rules file already has a section (valid or rejected) with that id.
func rulesFileHasID(rr rulesFileResult, id string) bool {
	id = strings.ToLower(id)
	if slices.ContainsFunc(rr.Rules, func(r *storedRule) bool { return r.ID == id }) {
		return true
	}
	return slices.Contains(rr.ReservedIDs, id)
}

/* ---------------- The files ---------------- */

// windowMemoryFiles knows where the two files are and how to read and write them. It has no state besides the
// paths, so it is safe to use from any goroutine (the writer goroutine and the main thread both do).
type windowMemoryFiles struct {
	rulesPath string
	statePath string
	writer    wincoe.FileWriter
}

func newWindowMemoryFiles(rulesPath, statePath string, writer wincoe.FileWriter) (*windowMemoryFiles, error) {
	if strings.TrimSpace(rulesPath) == "" || strings.TrimSpace(statePath) == "" {
		return nil, fmt.Errorf("newWindowMemoryFiles: empty path (rules %q, state %q): %w", rulesPath, statePath, errFilesSetup)
	}
	if writer == nil {
		return nil, fmt.Errorf("newWindowMemoryFiles: nil file writer: %w", errFilesSetup)
	}
	return &windowMemoryFiles{rulesPath: rulesPath, statePath: statePath, writer: writer}, nil
}

// defaultWindowMemoryFiles puts both files next to the settings file (the config directory).
func defaultWindowMemoryFiles() (*windowMemoryFiles, error) {
	return newWindowMemoryFiles(windowRulesFilePath, windowStateFilePath, settingsFileWriter)
}

/* ---------------- Loading ---------------- */

// windowMemoryLoad is the result of loading (or reloading) the files.
type windowMemoryLoad struct {
	Store      *windowMemoryStore
	RulesStamp fileStamp // of the rules file as it was read, for noticing later edits, see rulesChanged

	// Problems is everything that was ignored or repaired, each saying where and why: report it, once per load.
	Problems []error

	StateRecoveredFromStaging bool
	StateQuarantinedAs        string // non-empty: the unusable state file was moved to this path
}

type rulesLoad struct {
	Result rulesFileResult
	Stamp  fileStamp
	Extra  []error
}

// readRules reads and parses the rules file; a missing file is simply no rules. An unreadable one is an error
// (errRulesUnreadable): the caller must then keep what it has and must not write the state file, which would
// drop the positions of every rule it couldn't see.
func (f *windowMemoryFiles) readRules() (rulesLoad, error) {
	data, stamp, err := readFileLimited(f.rulesPath, maxRulesFileBytes)
	if err != nil {
		return rulesLoad{}, fmt.Errorf("readRules: %q: %w: %w", f.rulesPath, errRulesUnreadable, err)
	}
	rr, err := parseRulesFile(data)
	if err != nil {
		return rulesLoad{}, fmt.Errorf("readRules: %q: %w: %w", f.rulesPath, errRulesUnreadable, err)
	}
	out := rulesLoad{Result: rr, Stamp: stamp}

	staging := stagingPathOf(f.rulesPath)
	if fi, statErr := os.Stat(staging); statErr == nil && fi.Size() > 0 {
		out.Extra = append(out.Extra, fmt.Errorf("readRules: a non-empty leftover staging file %q exists (a write of the rules file was interrupted); it may hold the newest copy, inspect it and delete it, it is ignored: %w", staging, errStagingLeftover))
	}
	return out, nil
}

type stateLoad struct {
	Result      stateFileResult
	FromStaging bool
	Quarantined string
	Extra       []error
}

// quarantineStateFile moves the state file aside (never deletes it) and returns its new path.
func (f *windowMemoryFiles) quarantineStateFile() (string, error) {
	dst := f.statePath + stateCorruptSuffix + time.Now().Format("20060102-150405.000000000")
	if err := os.Rename(f.statePath, dst); err != nil {
		return "", fmt.Errorf("quarantineStateFile: %w", err)
	}
	return dst, nil
}

// recoverStateFromStaging puts the newest complete copy (the leftover staging file's content, already parsed OK)
// into the state file itself, in place (keeping its ACLs), and only then neutralizes the staging file, so a crash in
// between just repeats this on the next start.
func (f *windowMemoryFiles) recoverStateFromStaging(data []byte) error {
	stagingPath := stagingPathOf(f.statePath)
	writeErr := wincoe.RetryFileOp(fileOpAttempts, fileOpBackoff, func() error {
		return wincoe.WriteSyncedFile(f.statePath, data, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, windowMemoryFilePerm)
	})
	if writeErr != nil {
		return fmt.Errorf("recoverStateFromStaging: couldn't copy the leftover staging file %q over %q (both are kept): %w", stagingPath, f.statePath, writeErr)
	}
	if err := neutralizeStagingFile(stagingPath); err != nil {
		return fmt.Errorf("recoverStateFromStaging: %w", err)
	}
	return nil
}

// loadState reads the state file, recovering from a leftover staging file and moving an unusable file aside, see
// the file's header. Only a file that can't be READ is an error (errStateUnreadable, or errStateUnusable if it is
// unusable and couldn't be moved aside either): the caller must then not write the state file.
//
// NOTE: not a pure read: it may rewrite the state file (recovery) or rename it (quarantine).
func (f *windowMemoryFiles) loadState() (stateLoad, error) {
	var out stateLoad
	unusable := func(cause error) (stateLoad, error) {
		quarantined, qErr := f.quarantineStateFile()
		if qErr != nil {
			return stateLoad{}, fmt.Errorf("loadState: %q is unusable (%w) and couldn't be moved aside: %w: %w", f.statePath, cause, errStateUnusable, qErr)
		}
		out.Quarantined = quarantined
		out.Result = stateFileResult{Slots: make(map[string][]windowSlot)}
		out.Extra = append(out.Extra, fmt.Errorf("loadState: %q is unusable and was moved to %q, continuing without remembered positions: %w", f.statePath, quarantined, cause))
		return out, nil
	}

	mainData, _, err := readFileLimited(f.statePath, maxStateFileBytes)
	if err != nil {
		if errors.Is(err, errFileTooBig) {
			return unusable(err)
		}
		return stateLoad{}, fmt.Errorf("loadState: %q: %w: %w", f.statePath, errStateUnreadable, err)
	}

	stagingPath := stagingPathOf(f.statePath)
	stagingData, _, stagingReadErr := readFileLimited(stagingPath, maxStateFileBytes)
	switch {
	case stagingReadErr != nil:
		out.Extra = append(out.Extra, fmt.Errorf("loadState: leftover staging file %q can't be read, ignoring it: %w: %w", stagingPath, errStagingLeftover, stagingReadErr))
	case len(stagingData) > 0:
		stagingRes, stagingParseErr := parseStateFile(stagingData)
		if stagingParseErr != nil {
			out.Extra = append(out.Extra, fmt.Errorf("loadState: leftover staging file %q is unusable (an interrupted write of the staging copy itself?), ignoring it and leaving it alone: %w: %w", stagingPath, errStagingLeftover, stagingParseErr))
			break
		}
		out.Result = stagingRes
		out.FromStaging = true
		if recErr := f.recoverStateFromStaging(stagingData); recErr != nil {
			out.Extra = append(out.Extra, recErr)
		}
		return out, nil
	}

	res, parseErr := parseStateFile(mainData)
	if parseErr != nil {
		return unusable(parseErr)
	}
	out.Result = res
	return out, nil
}

// buildWindowMemoryLoad attaches the slots in st to the rules in rr and gathers every problem.
func buildWindowMemoryLoad(rl rulesLoad, st stateFileResult, extraProblems []error) windowMemoryLoad {
	store, storeProblems := newWindowMemoryStore(rl.Result, st)
	return windowMemoryLoad{
		Store:      store,
		RulesStamp: rl.Stamp,
		Problems:   slices.Concat(rl.Result.Problems, rl.Extra, st.Problems, extraProblems, storeProblems),
	}
}

// loadAll is the startup load: rules file plus state file.
func (f *windowMemoryFiles) loadAll() (windowMemoryLoad, error) {
	rl, err := f.readRules()
	if err != nil {
		return windowMemoryLoad{}, fmt.Errorf("loadAll: %w", err)
	}
	sl, err := f.loadState()
	if err != nil {
		return windowMemoryLoad{}, fmt.Errorf("loadAll: %w", err)
	}
	out := buildWindowMemoryLoad(rl, sl.Result, sl.Extra)
	out.StateRecoveredFromStaging = sl.FromStaging
	out.StateQuarantinedAs = sl.Quarantined
	return out, nil
}

// reloadRules is the hot-reload after the rules file changed: the new rules get the slots from old (the in-memory
// ones, which are newer than the state file), so nothing remembered is lost.
func (f *windowMemoryFiles) reloadRules(old *windowMemoryStore) (windowMemoryLoad, error) {
	if old == nil {
		return windowMemoryLoad{}, fmt.Errorf("reloadRules: %w", errNilStore)
	}
	rl, err := f.readRules()
	if err != nil {
		return windowMemoryLoad{}, fmt.Errorf("reloadRules: %w", err)
	}
	return buildWindowMemoryLoad(rl, stateFileResult{Slots: old.slotsByID()}, nil), nil
}

// rulesChanged compares the rules file's stamp with last (the one of the load or edit that produced the store in
// use). On error the answer is "unchanged" and cur is last.
func (f *windowMemoryFiles) rulesChanged(last fileStamp) (changed bool, cur fileStamp, err error) {
	cur, err = statFileStamp(f.rulesPath)
	if err != nil {
		return false, last, fmt.Errorf("rulesChanged: %w", err)
	}
	return !cur.equal(last), cur, nil
}

/* ---------------- Writing ---------------- */

// writeState writes the state file crash-safely (staging file + atomic replace, see wincoe's safe writers).
func (f *windowMemoryFiles) writeState(data []byte) error {
	if err := f.writer.SafeWriteFile(f.statePath, data, windowMemoryFilePerm); err != nil {
		return fmt.Errorf("writeState: %w", err)
	}
	return nil
}

// mutateRulesFile is the one way the rules file gets edited. apply gets the file's CURRENT text (read fresh, so the
// user's own edits are in it) and says what the new text is, and whether it changed at all. If the file changed
// between the read and the write the edit is redone from a fresh read, at most rulesEditMaxAttempts times. Returns
// the stamp of the file as it is afterwards (a zero stamp if it couldn't be taken, which makes the next
// rulesChanged report a harmless reload).
func (f *windowMemoryFiles) mutateRulesFile(what string, apply func(current []byte, existed bool) (updated []byte, changed bool, err error)) (fileStamp, error) {
	for attempt := 1; attempt <= rulesEditMaxAttempts; attempt++ {
		data, readStamp, err := readFileLimited(f.rulesPath, maxRulesFileBytes)
		if err != nil {
			return fileStamp{}, fmt.Errorf("mutateRulesFile(%s): reading %q: %w: %w", what, f.rulesPath, errRulesUnreadable, err)
		}
		updated, changed, err := apply(data, readStamp.Exists)
		if err != nil {
			return fileStamp{}, fmt.Errorf("mutateRulesFile(%s): %w", what, err)
		}
		if !changed {
			return readStamp, nil
		}
		beforeWrite, err := statFileStamp(f.rulesPath)
		if err != nil {
			return fileStamp{}, fmt.Errorf("mutateRulesFile(%s): %w", what, err)
		}
		if !beforeWrite.equal(readStamp) {
			logf("mutateRulesFile(%s): %q changed while it was being edited (attempt %d/%d), redoing the edit from a fresh read", what, f.rulesPath, attempt, rulesEditMaxAttempts)
			continue
		}
		if err = f.writer.SafeWriteFile(f.rulesPath, updated, windowMemoryFilePerm); err != nil {
			return fileStamp{}, fmt.Errorf("mutateRulesFile(%s): writing %q: %w", what, f.rulesPath, err)
		}
		after, err := statFileStamp(f.rulesPath)
		if err != nil {
			logf("mutateRulesFile(%s): written, but the new stamp of %q can't be taken (the next change check will simply reload it): %v", what, f.rulesPath, err)
			return fileStamp{}, nil
		}
		return after, nil
	}
	return fileStamp{}, fmt.Errorf("mutateRulesFile(%s): %q: %w", what, f.rulesPath, errRulesEditRace)
}

// appendRuleToFile adds sr's section to the rules file (creating the file with its documenting header if it
// doesn't exist yet). Refuses with errDuplicateRuleID if the file already has a section with that id (the user may
// have added one by hand since the store was loaded: the caller should then reload and pick a fresh id).
func (f *windowMemoryFiles) appendRuleToFile(sr *storedRule, titleSuggestion string) (fileStamp, error) {
	if sr == nil {
		return fileStamp{}, fmt.Errorf("appendRuleToFile: nil rule: %w", errInvalidRule)
	}
	return f.mutateRulesFile("append rule "+sr.ID, func(current []byte, existed bool) ([]byte, bool, error) {
		base := current
		if !existed {
			base = []byte(rulesFileHeader)
		}
		parsed, err := parseRulesFile(base)
		if err != nil {
			return nil, false, fmt.Errorf("checking the current rules: %w", err)
		}
		if rulesFileHasID(parsed, sr.ID) {
			return nil, false, fmt.Errorf("rule id %q is already in the rules file: %w", sr.ID, errDuplicateRuleID)
		}
		out, err := appendRuleSection(base, sr, titleSuggestion)
		if err != nil {
			return nil, false, fmt.Errorf("appending the section: %w", err)
		}
		return out, true, nil
	})
}

// removeRuleFromFile cuts the section of rule id out of the rules file. A section that isn't there (the user
// removed it meanwhile) or a missing file is not an error: nothing is written, and no file is created.
func (f *windowMemoryFiles) removeRuleFromFile(id string) (fileStamp, error) {
	return f.mutateRulesFile("remove rule "+id, func(current []byte, existed bool) ([]byte, bool, error) {
		if !existed {
			return nil, false, nil
		}
		out, found := removeRuleSection(current, id)
		return out, found, nil
	})
}

/* ---------------- The debounced state writer ---------------- */

// windowStateWriter writes the state file from a goroutine, so the main thread (which owns the store) never waits
// for the disk. The main thread hands it a store.clone() snapshot per change; the newest snapshot wins, and it is
// written once things were quiet for debounce (but at the latest maxDelay after the first unwritten change).
// A snapshot whose write failed is kept for the next attempt (a newer one supersedes it, Flush/Close retry it).
type windowStateWriter struct {
	files    *windowMemoryFiles
	debounce time.Duration
	maxDelay time.Duration
	onError  func(error) // nil: just logged

	writeMu sync.Mutex // serializes the actual writes (the goroutine's and Flush's)

	mu         sync.Mutex // guards the fields below
	latest     *windowMemoryStore
	firstDirty time.Time // when latest became the first unwritten snapshot
	lastSubmit time.Time
	closed     bool

	wake chan struct{} // cap 1: "something was submitted"
	quit chan struct{}
	done chan struct{}
}

// newWindowStateWriter starts the writer goroutine; call Close to stop it (which also writes what is pending).
func newWindowStateWriter(files *windowMemoryFiles, debounce, maxDelay time.Duration, onError func(error)) (*windowStateWriter, error) {
	if files == nil {
		return nil, fmt.Errorf("newWindowStateWriter: nil files: %w", errFilesSetup)
	}
	if debounce <= 0 || maxDelay < debounce {
		return nil, fmt.Errorf("newWindowStateWriter: debounce %v and max delay %v must satisfy 0 < debounce <= max delay: %w", debounce, maxDelay, errFilesSetup)
	}
	w := &windowStateWriter{
		files:    files,
		debounce: debounce,
		maxDelay: maxDelay,
		onError:  onError,
		wake:     make(chan struct{}, 1),
		quit:     make(chan struct{}),
		done:     make(chan struct{}),
	}
	go w.run()
	return w, nil
}

// Submit hands over a snapshot (which the writer then owns: don't touch it afterwards).
func (w *windowStateWriter) Submit(snap *windowMemoryStore) error {
	if snap == nil {
		return fmt.Errorf("windowStateWriter.Submit: %w", errNilStore)
	}
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return fmt.Errorf("windowStateWriter.Submit: %w", errWriterClosed)
	}
	now := time.Now()
	if w.latest == nil {
		w.firstDirty = now
	}
	w.latest = snap
	w.lastSubmit = now
	w.mu.Unlock()

	select {
	case w.wake <- struct{}{}:
	default: // a wakeup is already pending
	}
	return nil
}

// Flush writes the pending snapshot (if any) right now, on the calling goroutine.
func (w *windowStateWriter) Flush() error {
	if err := w.guarded("flush", w.writeLatest); err != nil {
		return fmt.Errorf("windowStateWriter.Flush: %w", err)
	}
	return nil
}

// Close stops the goroutine and writes what is still pending. Idempotent. Bounded by stateWriterCloseTimeout, so
// a stuck disk can't hang the shutdown; in that case the pending snapshot is NOT written (errWriterTimeout).
func (w *windowStateWriter) Close() error {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return nil
	}
	w.closed = true
	w.mu.Unlock()

	close(w.quit)
	select {
	case <-w.done:
	case <-time.After(stateWriterCloseTimeout):
		return fmt.Errorf("windowStateWriter.Close: waited %v: %w", stateWriterCloseTimeout, errWriterTimeout)
	}
	return w.Flush()
}

func (w *windowStateWriter) run() {
	defer close(w.done)
	for {
		select {
		case <-w.quit:
			return
		case <-w.wake:
		}
		if !w.waitQuiet() {
			return
		}
		if err := w.guarded("write", w.writeLatest); err != nil {
			w.report(err)
		}
	}
}

// waitQuiet blocks until the debounce is over (true), or the writer is closing (false).
func (w *windowStateWriter) waitQuiet() bool {
	for {
		w.mu.Lock()
		first, last := w.firstDirty, w.lastSubmit
		w.mu.Unlock()

		now := time.Now()
		quietFor, dirtyFor := now.Sub(last), now.Sub(first)
		if quietFor >= w.debounce || dirtyFor >= w.maxDelay {
			return true
		}
		select {
		case <-time.After(min(w.debounce-quietFor, w.maxDelay-dirtyFor)):
		case <-w.quit:
			return false
		}
	}
}

// writeLatest writes the pending snapshot; nothing pending is not an error.
func (w *windowStateWriter) writeLatest() error {
	w.writeMu.Lock()
	defer w.writeMu.Unlock()

	w.mu.Lock()
	snap := w.latest
	w.latest = nil
	w.mu.Unlock()
	if snap == nil {
		return nil
	}

	data, err := snap.marshalState()
	if err == nil {
		err = w.files.writeState(data)
	}
	if err != nil {
		w.mu.Lock()
		if w.latest == nil {
			w.latest = snap // keep it for the next attempt; a newer snapshot, if one arrived meanwhile, supersedes it
		}
		w.mu.Unlock()
		return fmt.Errorf("writeLatest: %w", err)
	}
	return nil
}

// guarded runs fn and turns a panic into an error, so a bug here can't kill the process from this goroutine.
func (w *windowStateWriter) guarded(what string, fn func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("windowStateWriter: panic during %s: %v\n%s", what, r, debug.Stack())
		}
	}()
	return fn()
}

func (w *windowStateWriter) report(err error) {
	defer func() {
		if r := recover(); r != nil {
			logf("windowStateWriter: the error handler panicked while reporting %v: %v\n%s", err, r, debug.Stack())
		}
	}()
	if w.onError == nil {
		logf("windowStateWriter: %v", err)
		return
	}
	w.onError(err)
}
