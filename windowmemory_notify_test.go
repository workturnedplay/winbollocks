//go:build windows && amd64

package main

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/windows"
)

type noticeRecorder struct {
	texts  []string
	result bool
}

func (r *noticeRecorder) notify(_, msg string) bool {
	r.texts = append(r.texts, msg)
	return r.result
}

func newNoticeTestManager(t *testing.T, src *fakeSource) (*windowMemoryManager, *noticeRecorder, *time.Time) {
	t.Helper()
	m := newTestManager(t, "", nil, src)
	clock := time.Unix(3_000_000, 0)
	m.now = func() time.Time { return clock }
	rec := &noticeRecorder{result: true}
	m.notify = rec.notify
	return m, rec, &clock
}

func noteElevated(m *windowMemoryManager, problems *[]error, h windows.Handle) {
	m.noteProblem(problems, scanProblemKey{hwnd: h, op: scanOpRestore}, fmt.Errorf("restore of HWND=0x%X failed: %w", h, windows.ERROR_ACCESS_DENIED))
}

func TestClassifyProblem(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want problemKind
	}{
		{"clamped", fmt.Errorf("x: %w", errLayoutClamped), problemKindLayoutClamped},
		{"access denied", fmt.Errorf("x: %w", windows.ERROR_ACCESS_DENIED), problemKindElevated},
		{"hung", fmt.Errorf("x: %w", errWindowUnresponsive), problemKindUnresponsive},
		{"process name beats access denied", fmt.Errorf("x: %w: %w", errProcessNameUnreadable, windows.ERROR_ACCESS_DENIED), problemKindProcessName},
		{"files beat access denied", fmt.Errorf("x: %w: %w", errRulesUnreadable, windows.ERROR_ACCESS_DENIED), problemKindFiles},
		{"pattern", fmt.Errorf("x: %w", errBadPatternAnchor), problemKindFiles},
		{"state write", fmt.Errorf("x: %w", errStateWriteFailed), problemKindFiles},
		{"restore op", &windowProblem{key: scanProblemKey{hwnd: 1, op: scanOpRestore}, err: errors.New("boom")}, problemKindMoveFailed},
		{"restore op, but elevated", &windowProblem{key: scanProblemKey{hwnd: 1, op: scanOpRestore}, err: windows.ERROR_ACCESS_DENIED}, problemKindElevated},
		{"sample op", &windowProblem{key: scanProblemKey{hwnd: 1, op: scanOpSample}, err: errors.New("boom")}, problemKindOther},
		{"plain", errors.New("boom"), problemKindOther},
	}
	for _, tt := range tests {
		if got := classifyProblem(tt.err); got != tt.want {
			t.Errorf("%s: got %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestNoteProblemKeepsTheCauseAndTheKey(t *testing.T) {
	m, _, _ := newNoticeTestManager(t, newFakeSource())
	cause := errors.New("boom")
	var problems []error
	m.noteProblem(&problems, scanProblemKey{hwnd: 5, op: scanOpExamine}, fmt.Errorf("wrapped: %w", cause))
	if len(problems) != 1 || !errors.Is(problems[0], cause) || problems[0].Error() != "wrapped: boom" {
		t.Fatalf("problems: %v", problems)
	}
	wp, ok := errors.AsType[*windowProblem](problems[0])
	if !ok || wp.key.hwnd != 5 || wp.key.op != scanOpExamine {
		t.Errorf("the key must be recoverable: %+v %v", wp, ok)
	}
}

func TestNoticeTextGrouping(t *testing.T) {
	label := func(h windows.Handle) string {
		if h <= 2 {
			return "a.exe"
		}
		return ""
	}
	subjects := []noticeSubject{
		{kind: problemKindElevated, key: scanProblemKey{hwnd: 1, op: scanOpRestore}},
		{kind: problemKindElevated, key: scanProblemKey{hwnd: 2, op: scanOpRestore}},
		{kind: problemKindFiles, text: "x"},
	}
	groups := groupNoticeSubjects(subjects, label)
	if len(groups) != 2 || groups[0].count != 2 || len(groups[0].names) != 1 || groups[1].count != 1 {
		t.Fatalf("groups: %+v", groups)
	}
	text := noticeText(groups)
	for _, want := range []string{"2 windows (a.exe)", "Administrator", "1 problem(s) with the rules/state files"} {
		if !strings.Contains(text, want) {
			t.Errorf("%q is missing %q", text, want)
		}
	}
	if got := describeWindows(5, []string{"a", "b", "c", "d", "e"}); !strings.Contains(got, "+2 more") || !strings.HasPrefix(got, "5 windows") {
		t.Errorf("describeWindows: %q", got)
	}
	if got := describeWindows(1, nil); got != "1 window" {
		t.Errorf("describeWindows: %q", got)
	}
}

func TestNoticeTextIsBounded(t *testing.T) {
	var subjects []noticeSubject
	for k := problemKindElevated; k <= problemKindOther; k++ {
		for h := windows.Handle(1); h <= 40; h++ {
			subjects = append(subjects, noticeSubject{kind: k, key: scanProblemKey{hwnd: h, op: scanOpRestore}})
		}
	}
	text := noticeText(groupNoticeSubjects(subjects, func(h windows.Handle) string { return fmt.Sprintf("program-%d-with-a-long-name.exe", h) }))
	if n := utf8.RuneCountInString(text); n > noticeMaxRunes+1 {
		t.Errorf("%d runes: %q", n, text)
	}
}

func TestReportProblemsBatchesIntoOneNotice(t *testing.T) {
	m, rec, _ := newNoticeTestManager(t, newFakeSource())
	var problems []error
	for h := windows.Handle(1); h <= 3; h++ {
		noteElevated(m, &problems, h)
	}
	m.reportProblems("test", problems)
	if len(rec.texts) != 1 || !strings.Contains(rec.texts[0], "3 windows") || !strings.Contains(rec.texts[0], "Administrator") {
		t.Fatalf("one batched notice expected: %q", rec.texts)
	}
	if m.problemCount != 3 {
		t.Errorf("every problem is still counted and logged: %d", m.problemCount)
	}
	m.reportProblems("again", nil)
	if len(rec.texts) != 1 {
		t.Errorf("nothing pending, nothing shown: %q", rec.texts)
	}
}

func TestNoticeNamesTheClaimedProgram(t *testing.T) {
	src := newFakeSource()
	src.add(1, notepadWindow(snapAt(0, 0, 400, 300)))
	m, rec, _ := newNoticeTestManager(t, src)
	m.store, _ = newWindowMemoryStore(mustParseRules(t, testNotepadRules), stateFileResult{Slots: map[string][]windowSlot{"r1": {slotAtRect(t, "L", snapAt(0, 0, 400, 300))}}})
	if err := m.claim(1, slotRef{RuleID: "r1", Slot: 0}, claimOwner{exe: "notepad.exe"}); err != nil {
		t.Fatal(err)
	}
	var problems []error
	noteElevated(m, &problems, 1)
	m.reportProblems("test", problems)
	if len(rec.texts) != 1 || !strings.Contains(rec.texts[0], "1 window (notepad.exe)") {
		t.Errorf("notice: %q", rec.texts)
	}
}

func TestNoticeIsRetriedWhenTheTrayRefusesIt(t *testing.T) {
	m, rec, clock := newNoticeTestManager(t, newFakeSource())
	rec.result = false
	var problems []error
	noteElevated(m, &problems, 1)
	m.reportProblems("test", problems)
	m.reportProblems("again", nil)
	if len(rec.texts) != 1 {
		t.Fatalf("it must wait for the retry delay: %d attempts", len(rec.texts))
	}
	*clock = clock.Add(noticeRetryDelay)
	rec.result = true
	m.reportProblems("again", nil)
	if len(rec.texts) != 2 || len(m.notifier.pending) != 0 {
		t.Fatalf("the retry must show it: %d attempts, pending %d", len(rec.texts), len(m.notifier.pending))
	}
	*clock = clock.Add(noticeRetryDelay)
	m.reportProblems("again", nil)
	if len(rec.texts) != 2 {
		t.Errorf("a shown notice isn't shown again: %d", len(rec.texts))
	}
}

func TestNoticeGivesUpAfterTooManyRefusals(t *testing.T) {
	m, rec, clock := newNoticeTestManager(t, newFakeSource())
	rec.result = false
	var problems []error
	noteElevated(m, &problems, 1)
	m.reportProblems("test", problems)
	for i := 0; i < maxNoticeAttempts+3; i++ {
		*clock = clock.Add(noticeRetryDelay)
		m.reportProblems("again", nil)
	}
	if len(rec.texts) != maxNoticeAttempts || len(m.notifier.pending) != 0 {
		t.Errorf("%d attempts (want %d), pending %d", len(rec.texts), maxNoticeAttempts, len(m.notifier.pending))
	}
}

func TestNoticeIsOncePerSubjectUntilASuccessClearsIt(t *testing.T) {
	m, rec, clock := newNoticeTestManager(t, newFakeSource())
	key := scanProblemKey{hwnd: 1, op: scanOpRestore}
	var problems []error
	noteElevated(m, &problems, 1)
	m.reportProblems("test", problems)
	if len(rec.texts) != 1 {
		t.Fatalf("first: %q", rec.texts)
	}

	problems = nil
	m.noteProblem(&problems, key, fmt.Errorf("a later, different message: %w", windows.ERROR_ACCESS_DENIED))
	m.reportProblems("test", problems)
	if len(rec.texts) != 1 {
		t.Fatalf("the same subject must not be announced again: %q", rec.texts)
	}

	problems = nil
	m.noteProblem(&problems, key, nil) // a success
	noteElevated(m, &problems, 1)
	*clock = clock.Add(noticeRetryDelay)
	m.reportProblems("test", problems)
	if len(rec.texts) != 2 {
		t.Errorf("after a success a new failure is news again: %q", rec.texts)
	}
}

func TestSuccessDropsAPendingNotice(t *testing.T) {
	m, rec, _ := newNoticeTestManager(t, newFakeSource())
	rec.result = false
	var problems []error
	noteElevated(m, &problems, 1)
	m.reportProblems("test", problems)
	m.noteProblem(&problems, scanProblemKey{hwnd: 1, op: scanOpRestore}, nil)
	if len(m.notifier.pending) != 0 {
		t.Errorf("a problem that is over must not be announced: %d pending", len(m.notifier.pending))
	}
}

func TestNoticesOfDeadWindowsAreForgotten(t *testing.T) {
	src := newFakeSource()
	win := src.add(7, notepadWindow(snapAt(0, 0, 400, 300)))
	m, rec, _ := newNoticeTestManager(t, src)
	rec.result = false
	var problems []error
	noteElevated(m, &problems, 7)
	m.reportProblems("test", problems)
	if len(m.notifier.pending) != 1 {
		t.Fatalf("setup: %d pending", len(m.notifier.pending))
	}
	win.dead = true
	m.forgetProblemsOfDeadWindows()
	if len(m.notifier.pending) != 0 || len(m.notifier.notified) != 0 {
		t.Errorf("pending %d notified %d", len(m.notifier.pending), len(m.notifier.notified))
	}
}

func TestNoNotifierDropsPendingNotices(t *testing.T) {
	m, _, _ := newNoticeTestManager(t, newFakeSource())
	m.notify = nil
	var problems []error
	noteElevated(m, &problems, 1)
	m.reportProblems("test", problems)
	if len(m.notifier.pending) != 0 {
		t.Errorf("pending %d", len(m.notifier.pending))
	}
}

func TestAsyncProblemSink(t *testing.T) {
	var nilSink *asyncProblemSink
	nilSink.add(errors.New("x"))
	if nilSink.drain() != nil {
		t.Error("a nil sink has nothing")
	}
	s := &asyncProblemSink{}
	s.add(nil)
	for i := 0; i < maxAsyncProblems+5; i++ {
		s.add(fmt.Errorf("e%d", i))
	}
	got := s.drain()
	if len(got) != maxAsyncProblems || !errors.Is(got[0], errStateWriteFailed) {
		t.Fatalf("drained %d: %v", len(got), got)
	}
	if len(s.drain()) != 0 {
		t.Error("a drain empties the sink")
	}
}

func TestReportProblemsDrainsTheAsyncSink(t *testing.T) {
	m, rec, _ := newNoticeTestManager(t, newFakeSource())
	m.asyncSink = &asyncProblemSink{}
	m.asyncSink.add(errors.New("disk full"))
	m.reportProblems("test", nil)
	if m.problemCount != 1 || len(rec.texts) != 1 || !strings.Contains(rec.texts[0], "rules/state") {
		t.Errorf("count %d notices %q", m.problemCount, rec.texts)
	}
}

func TestClampedRestoreIsAnnounced(t *testing.T) {
	src := newFakeSource()
	src.add(1, notepadWindow(snapAt(100, 100, 500, 400)))
	m, clock := newRestoreTestManager(t, src, slotAtRect(t, "L", snapAt(5000, 5000, 5400, 5300)))
	rec := &noticeRecorder{result: true}
	m.notify = rec.notify
	claimForRestore(t, m, 1, 0)
	*clock = clock.Add(restoreDetectDelay)
	rep := mustRestoreDue(t, m)
	if len(rep.Written) != 1 || !rep.Written[0].Adjusted {
		t.Fatalf("the unreachable place must be fitted: %+v", rep)
	}
	m.noteClampedRestores(rep.Written, rep.Rewritten)
	if len(rec.texts) != 1 || !strings.Contains(rec.texts[0], "monitors") {
		t.Fatalf("notice: %q", rec.texts)
	}
	m.noteClampedRestores(rep.Written)
	if len(rec.texts) != 1 {
		t.Errorf("once per window: %q", rec.texts)
	}
	m.resettleClaims(true)
	*clock = clock.Add(noticeRetryDelay)
	m.noteClampedRestores(rep.Written)
	if len(rec.texts) != 2 {
		t.Errorf("a layout change makes it news again: %q", rec.texts)
	}
}

func TestHungPingIsClassifiedAsUnresponsive(t *testing.T) {
	src := newFakeSource()
	win := src.add(1, notepadWindow(snapAt(500, 400, 900, 700)))
	win.pingErr = errors.New("hung")
	m, clock := newRestoreTestManager(t, src, slotAtRect(t, "L", snapAt(0, 0, 400, 300)))
	claimForRestore(t, m, 1, 0)
	*clock = clock.Add(restoreDetectDelay)
	rep := mustRestoreDue(t, m)
	if len(rep.Problems) != 1 || classifyProblem(rep.Problems[0]) != problemKindUnresponsive {
		t.Errorf("problems: %v", rep.Problems)
	}
}

func TestMenuHelpers(t *testing.T) {
	if got := menuEscape("R&D & more"); got != "R&&D && more" {
		t.Errorf("menuEscape: %q", got)
	}
	for name, fn := range map[string]func() (string, error){"config": configFolderPath, "log": logFolderPath} {
		dir, err := fn()
		if err != nil || !filepath.IsAbs(dir) {
			t.Errorf("%s folder: %q err=%v", name, dir, err)
		}
	}
}

func TestWindowMemoryStatusText(t *testing.T) {
	savedMemory, savedEnabled := windowMemory, windowMemoryEnabled.Load()
	defer func() {
		windowMemory = savedMemory
		windowMemoryEnabled.Store(savedEnabled)
	}()

	windowMemoryEnabled.Store(false)
	if got := windowMemoryStatusText(); !strings.HasSuffix(got, "off") {
		t.Errorf("off: %q", got)
	}
	windowMemoryEnabled.Store(true)
	windowMemory = nil
	if got := windowMemoryStatusText(); !strings.Contains(got, "not running") {
		t.Errorf("not running: %q", got)
	}
	m := newTestManager(t, testNotepadRules, map[string][]windowSlot{"r1": {slotAtRect(t, "L", snapAt(0, 0, 400, 300))}}, newFakeSource())
	windowMemory = m
	if got := windowMemoryStatusText(); !strings.Contains(got, "1 rule(s)") || !strings.Contains(got, "1 remembered spot(s)") || strings.Contains(got, "problem") {
		t.Errorf("running: %q", got)
	}
	m.reportProblems("test", []error{errors.New("something & more")})
	if got := windowMemoryStatusText(); !strings.Contains(got, "1 problem(s)") || !strings.Contains(got, "something & more") {
		t.Errorf("with a problem: %q", got)
	}
}
