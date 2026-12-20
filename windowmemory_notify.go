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
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/windows"
)

// Window position memory, part 11: the NOTIFIER. Every problem that goes through windowMemoryManager.reportProblems is
// classified (classifyProblem), remembered once per (kind, window/operation) until a success clears it (see
// noteProblem, which calls forgetKey), batched into ONE short systray notice (the full list stays in the log) and
// handed to windowMemoryManager.notify (showTrayInfo in the live instance). showTrayInfo drops a message that comes too
// soon after the previous one, so a dropped notice stays pending and is retried (flushNotices), a bounded number of
// times. Everything here runs on the MAIN thread, except asyncProblemSink, which is how other goroutines (the state
// writer's) hand problems over.

var (
	// errWindowUnresponsive is wrapped by the restore executor when a window didn't answer its ping.
	errWindowUnresponsive = errors.New("the window didn't answer in time (hung?)")

	// errLayoutClamped is wrapped by the notice about a window whose remembered place wasn't reachable.
	errLayoutClamped = errors.New("its remembered place had to be fitted onto the current monitors")

	// errStateWriteFailed is wrapped by what asyncProblemSink collects: the state writer's failures.
	errStateWriteFailed = errors.New("the state file couldn't be written")
)

const (
	// noticeMaxRunes bounds one systray notice (showTrayInfo truncates to about 255 characters anyway).
	noticeMaxRunes = 250

	// noticeMaxNames is how many distinct program names one group of a notice lists.
	noticeMaxNames = 3

	// noticeRetryDelay is how long a notice that showTrayInfo refused waits before the next attempt: a bit more than
	// showTrayInfo's own minimum spacing, so that the attempt isn't refused again for being a moment too early.
	noticeRetryDelay = showTrayInfoMinInterval + 250*time.Millisecond

	// maxNoticeAttempts is how many times a notice is offered to showTrayInfo before it is given up on.
	maxNoticeAttempts = 5

	// maxNotifiedSubjects/maxPendingNotices bound the notifier's memory.
	maxNotifiedSubjects = 512
	maxPendingNotices   = 128

	// maxAsyncProblems bounds what asyncProblemSink holds between two drains (the rest is dropped: the same failure
	// repeats with the next write anyway).
	maxAsyncProblems = 16
)

/* ---------------- Problems that remember what they were about ---------------- */

// windowProblem is a problem noteProblem let through: err, plus the key it was noted under, so the notifier knows
// which window and operation it was about. It reads exactly like err and unwraps to it.
type windowProblem struct {
	key scanProblemKey
	err error
}

func (p *windowProblem) Error() string { return p.err.Error() }

func (p *windowProblem) Unwrap() error { return p.err }

/* ---------------- Classification ---------------- */

type problemKind uint8

const (
	problemKindElevated problemKind = iota + 1 // access denied: UIPI, the window is elevated
	problemKindUnresponsive
	problemKindMoveFailed
	problemKindLayoutClamped
	problemKindProcessName
	problemKindFiles
	problemKindOther
)

// filesProblemSentinels are the errors that mean "the rules file, the state file or a rule in them is wrong".
var filesProblemSentinels = [...]error{
	errRulesUnreadable, errStateUnreadable, errStateUnusable, errStagingLeftover, errRulesEditRace, errFileTooBig,
	errBadRulesFile, errBadStateFile, errStateVersion, errDuplicateRuleID, errRuleLimit, errUnknownRule, errInvalidRule,
	errNotRegularFile, errStateWriteFailed, errInvalidOwnerOffset,
	errEmptyPattern, errPatternTooLong, errBadPatternAnchor, errTrailingEscape, errBadEscape,
}

func isFilesProblem(err error) bool {
	return slices.ContainsFunc(filesProblemSentinels[:], func(target error) bool { return errors.Is(err, target) })
}

// classifyProblem says what kind of problem err is. The order of the checks matters: an unreadable process name or a
// file problem can wrap an access-denied errno too, and must not be taken for an elevated window.
func classifyProblem(err error) problemKind {
	switch {
	case errors.Is(err, errLayoutClamped):
		return problemKindLayoutClamped
	case errors.Is(err, errProcessNameUnreadable):
		return problemKindProcessName
	case isFilesProblem(err):
		return problemKindFiles
	case errors.Is(err, windows.ERROR_ACCESS_DENIED):
		return problemKindElevated
	case errors.Is(err, errWindowUnresponsive):
		return problemKindUnresponsive
	}
	if wp, ok := errors.AsType[*windowProblem](err); ok && wp.key.op == scanOpRestore {
		return problemKindMoveFailed
	}
	return problemKindOther
}

/* ---------------- The notifier's state ---------------- */

// noticeSubject is what a notice is about, and what "reported once" is counted per: the kind and the window/operation
// (key); text is only set for a problem that has no key (it wasn't noted through noteProblem), where the message itself
// is the identity.
type noticeSubject struct {
	kind problemKind
	key  scanProblemKey
	text string
}

// problemNotifier is the notifier's state. The zero value is ready to use.
type problemNotifier struct {
	notified map[noticeSubject]struct{} // reported (pending or shown) and not forgotten since
	pending  map[noticeSubject]error    // not shown yet
	retryAt  time.Time
	attempts int
}

func (n *problemNotifier) ensureMaps() {
	if n.notified == nil {
		n.notified = make(map[noticeSubject]struct{})
	}
	if n.pending == nil {
		n.pending = make(map[noticeSubject]error)
	}
}

// add queues a notice for err unless its subject was reported already. It reports whether it was queued.
func (n *problemNotifier) add(kind problemKind, key scanProblemKey, err error) bool {
	n.ensureMaps()
	subject := noticeSubject{kind: kind, key: key}
	if key == (scanProblemKey{}) {
		subject.text = err.Error()
	}
	if _, done := n.notified[subject]; done {
		return false
	}
	if len(n.pending) >= maxPendingNotices {
		return false // not marked as notified, so a later report of it still has a chance
	}
	if len(n.notified) >= maxNotifiedSubjects {
		clear(n.notified) // bounded memory beats never repeating a notice; the pending ones are re-marked below
		for pendingSubject := range n.pending {
			n.notified[pendingSubject] = struct{}{}
		}
	}
	n.notified[subject] = struct{}{}
	n.pending[subject] = err
	return true
}

// forgetMatching forgets every subject match says yes to, pending or not.
func (n *problemNotifier) forgetMatching(match func(noticeSubject) bool) {
	maps.DeleteFunc(n.notified, func(s noticeSubject, _ struct{}) bool { return match(s) })
	maps.DeleteFunc(n.pending, func(s noticeSubject, _ error) bool { return match(s) })
}

// forgetKey is what a success does: the problem noted under key is over, a later one is news again.
func (n *problemNotifier) forgetKey(key scanProblemKey) {
	n.forgetMatching(func(s noticeSubject) bool { return s.key == key })
}

func (n *problemNotifier) forgetOp(op scanOp) {
	n.forgetMatching(func(s noticeSubject) bool { return s.key.op == op })
}

// forgetDeadWindows forgets the subjects about windows that no longer exist.
func (n *problemNotifier) forgetDeadWindows(alive func(windows.Handle) bool) {
	n.forgetMatching(func(s noticeSubject) bool { return s.key.hwnd != 0 && !alive(s.key.hwnd) })
}

// sortedPending returns the pending subjects ordered by kind, window, operation and text.
func (n *problemNotifier) sortedPending() []noticeSubject {
	subjects := slices.Collect(maps.Keys(n.pending))
	slices.SortFunc(subjects, func(a, b noticeSubject) int {
		return cmp.Or(
			cmp.Compare(a.kind, b.kind),
			cmp.Compare(a.key.hwnd, b.key.hwnd),
			cmp.Compare(a.key.op, b.key.op),
			strings.Compare(a.text, b.text),
		)
	})
	return subjects
}

/* ---------------- The text ---------------- */

// noticeGroup is the part of a notice about one kind of problem.
type noticeGroup struct {
	kind  problemKind
	count int
	names []string // distinct program names of the windows involved, in the order seen; only those that are known
}

// groupNoticeSubjects groups subjects (which must be sorted by kind, see sortedPending) by kind. label gives the
// program name of a window ("" if unknown).
func groupNoticeSubjects(subjects []noticeSubject, label func(windows.Handle) string) []noticeGroup {
	var groups []noticeGroup
	for _, s := range subjects {
		if len(groups) == 0 || groups[len(groups)-1].kind != s.kind {
			groups = append(groups, noticeGroup{kind: s.kind})
		}
		g := &groups[len(groups)-1]
		g.count++
		if s.key.hwnd == 0 {
			continue
		}
		if name := label(s.key.hwnd); name != "" && !slices.Contains(g.names, name) {
			g.names = append(g.names, name)
		}
	}
	return groups
}

// describeWindows is eg. "2 windows (a.exe, b.exe)".
func describeWindows(count int, names []string) string {
	noun := "windows"
	if count == 1 {
		noun = "window"
	}
	if len(names) == 0 {
		return fmt.Sprintf("%d %s", count, noun)
	}
	shown, more := names, ""
	if len(names) > noticeMaxNames {
		shown, more = names[:noticeMaxNames], fmt.Sprintf(", +%d more", len(names)-noticeMaxNames)
	}
	return fmt.Sprintf("%d %s (%s%s)", count, noun, strings.Join(shown, ", "), more)
}

func noticePhrase(g noticeGroup) string {
	windowsText := describeWindows(g.count, g.names)
	switch g.kind {
	case problemKindElevated:
		return "can't move " + windowsText + ": elevated windows need winbollocks to run as Administrator"
	case problemKindUnresponsive:
		return windowsText + " didn't answer in time (hung?), left alone for now"
	case problemKindMoveFailed:
		return "couldn't put " + windowsText + " at the remembered place"
	case problemKindLayoutClamped:
		return "fitted " + windowsText + " onto the current monitors (the remembered place wasn't reachable)"
	case problemKindProcessName:
		return "can't identify the program of " + windowsText + " (protected process?)"
	case problemKindFiles:
		return fmt.Sprintf("%d problem(s) with the rules/state files", g.count)
	case problemKindOther:
		return fmt.Sprintf("%d other problem(s)", g.count)
	}
	return fmt.Sprintf("%d problem(s) of an unknown kind", g.count)
}

// noticeText is the whole notice, one short sentence per group.
func noticeText(groups []noticeGroup) string {
	parts := make([]string, 0, len(groups))
	for _, g := range groups {
		parts = append(parts, noticePhrase(g))
	}
	return truncateRunes("Window position memory (see the log): "+strings.Join(parts, "; ")+".", noticeMaxRunes)
}

/* ---------------- The manager's side ---------------- */

// noticeWindowLabel is the program name of a claimed window, "" if it holds no claim.
func (m *windowMemoryManager) noticeWindowLabel(hwnd windows.Handle) string {
	if cl, ok := m.claims[hwnd]; ok {
		return clipNoticeField(cl.owner.exe)
	}
	return ""
}

// queueNotice queues the systray notice for err (see reportProblems, which logs it).
func (m *windowMemoryManager) queueNotice(err error) {
	var key scanProblemKey
	if wp, ok := errors.AsType[*windowProblem](err); ok {
		key = wp.key
	}
	m.notifier.add(classifyProblem(err), key, err)
}

// flushNotices shows the pending notices as one message, if it is time. A message showTrayInfo refuses stays pending
// and is offered again after noticeRetryDelay, maxNoticeAttempts times at most.
func (m *windowMemoryManager) flushNotices() {
	n := &m.notifier
	if len(n.pending) == 0 {
		n.attempts = 0
		return
	}
	if m.notify == nil {
		clear(n.pending) // nobody to tell; everything was logged already
		return
	}
	now := m.now()
	if now.Before(n.retryAt) {
		return
	}
	text := noticeText(groupNoticeSubjects(n.sortedPending(), m.noticeWindowLabel))
	if m.notify(selfName, text) {
		clear(n.pending)
		n.attempts = 0
		return
	}
	n.attempts++
	n.retryAt = now.Add(noticeRetryDelay)
	if n.attempts >= maxNoticeAttempts {
		logf("window position memory: the systray notice couldn't be shown after %d attempts, giving up on it (the problems are in the log): %s", n.attempts, text)
		clear(n.pending)
		n.attempts = 0
	}
}

// noteClampedRestores queues the notice for the restores that had to fit a remembered place onto the monitors (a
// window the user could otherwise think of as lost).
func (m *windowMemoryManager) noteClampedRestores(batches ...[]restoreEvent) {
	for _, batch := range batches {
		for _, ev := range batch {
			if !ev.Adjusted {
				continue
			}
			err := fmt.Errorf("HWND=0x%X (rule %q slot %d): %w", ev.Hwnd, ev.Ref.RuleID, ev.Ref.Slot, errLayoutClamped)
			if m.notifier.add(problemKindLayoutClamped, scanProblemKey{hwnd: ev.Hwnd, op: scanOpClamp}, err) {
				logf("window position memory: restore: %v", err)
			}
		}
	}
	m.flushNotices()
}

/* ---------------- Problems from other goroutines ---------------- */

// asyncProblemSink collects problems found on other goroutines (the state writer's), to be reported by the main thread
// at its next reportProblems. Safe for concurrent use; a nil sink ignores everything.
type asyncProblemSink struct {
	mu   sync.Mutex
	errs []error
}

// add queues err as a state-writing failure. It has the signature newWindowStateWriter's onError wants.
func (s *asyncProblemSink) add(err error) {
	if s == nil || err == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.errs) >= maxAsyncProblems {
		return
	}
	s.errs = append(s.errs, fmt.Errorf("%w: %w", errStateWriteFailed, err))
}

// drain returns what was queued since the last drain.
func (s *asyncProblemSink) drain() []error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.errs
	s.errs = nil
	return out
}

// withAsyncProblems is problems plus whatever other goroutines queued meanwhile.
func (m *windowMemoryManager) withAsyncProblems(problems []error) []error {
	extra := m.asyncSink.drain()
	if len(extra) == 0 {
		return problems
	}
	return slices.Concat(problems, extra)
}
