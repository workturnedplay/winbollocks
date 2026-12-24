# Window position memory: status and plan

This file is the hand-over between chats. The project files are the truth about the code; this file holds what the
code can't say: decisions, the remaining design, open questions. Update it after every step.

## What the feature is

The user registers a window (winkey+LMB move gesture, then RMB while moving). winbollocks then remembers that
window's position, size and maximized/minimized state per monitor layout, and puts it back whenever a matching
window appears. The stored position always wins when a window re-matches after its title changed back. At startup
(or when the master switch is turned on) the windows that are already open are only restored if the setting
"restore the windows already open" is on (default off). With "remember where you move registered windows" off (default
on) only the placement given at registration is remembered, to change it the window is un-registered and registered again.

## Code map

- `windowmemory_core.go`: pure logic (title patterns, rects, `fitRectToMonitors`, slots, `assignSlots`,
  `decideSample`, `computeLayoutKey`).
- `windowmemory_store.go`: pure persistence (rules INI parse/append/cut as text, state JSON, `windowMemoryStore`,
  `toggleWindow`).
- `windowmemory_win32.go`: thin reads of the OS (identity, snapshot, monitors, layout). `windowmemory_source.go`:
  the `windowSource` interface + the real one, so the manager is testable with `fakeSource`.
- `windowmemory_files.go`: files, crash-safe writes, debounced state writer.
- `windowmemory_manager.go`: manager (claims, reload, startup assignment, live instance `windowMemory`).
- `windowmemory_scan.go`: scan engine (step 5).
- `windowmemory_restore.go`: restore executor (step 6).
- `windowmemory_sample.go`: sampling and recording (step 7).
- `configdir.go`: config directory, log file location and the string settings (step 12).
- Tests: `fakeSource` and `newTestManager` in `windowmemory_manager_test.go`; `newScanTestManager`, `slotRow`,
  `mustPass` in `windowmemory_scan_test.go`; helpers `mustSucceed`, `mustWriteFile`, `mustWriteState`,
  `appendToTestFile` in `windowmemory_files_test.go`. The manager's clock is `m.now` (inject it in tests).

## Conventions the code follows

- Everything of the manager runs on the MAIN thread; the hook thread only posts messages. WinEvent callbacks
  are out-of-context, so `winEventProc` also runs on the main thread and may call into the manager.
- Reads never message the target window (`GetWindowRect`, `GetWindowPlacement`, `IsWindowVisible`,
  `GetClassName`, `InternalGetWindowText`, `OpenProcess`+`QueryFullProcessImageName`, `GetWindowThreadProcessId`).
- Writes are guarded by `PingWindow` and are async (`SWP_ASYNCWINDOWPOS`, `ShowWindowAsync`): posted requests
  run FIFO in the target's queue, so the order restore, move, state holds.
- Timer ids 1-9 are taken (gesture cursor, move flow, refusal overlay, shell recheck, window scan, window hint, window restore, window sample, window layout).
  `WM_USER` offsets used: +2, +100, +101, +150, +200, +205, +206, +215, +220, +225, +230, +235, +240, +245; new ones start at +250.
- Problems that would repeat every scan go through `noteProblem` (reported once until they clear); one-off ones
  through `reportProblems`.
- Never persist HWND or PID. Stored rects are `GetWindowRect` rects (invisible borders included).

## Decisions already taken

- Two files: the rules INI is human-edited and only appended to or cut as text; positions live in a separate JSON
  keyed by rule id, so editing a pattern never loses positions. Orphan slots (a rule whose section is rejected
  while the user is mid-edit) are kept and written back; slots of a rule truly deleted from the file are dropped
  with a report.
- Title patterns always match the WHOLE title (`*` any run, `?` one char, `\` escapes; `^` at the start and `$` at
  the end are accepted and mean nothing). Plain `Notepad` = exactly that title, `*Notepad*` = contains.
- Layout key = sorted monitor rects + DPI, without work areas (the taskbar moving is not a new layout). A slot
  keeps its 4 most recent layouts.
- Removing a slot renumbers the later ones, so claims are renumbered too (`afterSlotRemoved`).
- The register chord toggles `session.targetWnd`, not the window under the cursor (after a fast drag the cursor can
  be over another window).
- Always restore on claim, also when a window re-matches after its title flipped away and back (decided; a toggle
  for that is a backlog item).
- Sampling and restore skip a window with an active gesture (gesture start un-maximizes a maximized window).
- After a gesture ends, set `Prev=Cur` for that window, or `decideSample` sees "maximized to normal elsewhere" and
  snaps it back right after the user dragged it.
- Detect-to-restore delay 500ms (lets the app finish positioning itself), one verification pass about 500ms after
  the write. Restoring maximized defaults ON, minimized defaults OFF (re-minimizing at startup would hide windows).
- Duplicate tracking exists because identical windows (two Notepads) are common. Its default is NOT decided.
- User-facing notices are aggregated per batch: `showTrayInfo` drops anything within 3s of the previous one and
  truncates to about 255 characters.

## Done

1. wincoe additions (`EVENT_SYSTEM_MOVESIZEEND`, `EnumerateMonitors`, `GetDpiForMonitor`, `OpenFolderInExplorer`).
2. Win32 adapters.
3. Files layer.
4. Manager skeleton, claims, startup assignment.
5. Scan engine. Deviations from the original plan: rules are reloaded BEFORE checking whether any exist; the
   `MOVESIZEEND` case in `winEventProc` waits for step 7; the claim state is `claimState{ref, owner{pid, exe}}`
   and must grow in step 6/7. The scan is a 1s self-rescheduling timer with a 50ms budget (resumes at
   `scanOffset`), `EVENT_OBJECT_SHOW` hints are coalesced for 100ms (`hints`, capped at 64), claims are released
   when the window dies, its pid changes or it stops matching. Nothing is moved.

Title patterns were changed to whole-title matching after step 5 (see Decisions).

6. Restore executor (`windowmemory_restore.go`). The pending restore lives in `claimState.restore`, so releasing a
   claim cancels it; `claim` schedules one at now+500ms. A restore tick timer (id 7, 100ms) runs only while something is
   pending. Deviations: `windowSource` grew the write calls (`ping`, `setRect`, `showAsync`) plus `monitorRect`,
   `hasActiveGesture` and `gestureStarts`; a maximized window counts as "already there" if it is maximized on the monitor
   the stored rect belongs to (its snapshot rect is in workspace coordinates and can't be compared); the `MOVESIZEEND`
   case in `winEventProc` is already wired (`noteWindowMoveSizeEnded`, it only marks the pending verification), step 7 only
   extends it; `gestureStartCount` (hook thread) lets verification notice a gesture that started and ended since the
   write. "Suppress sampling while a restore or verification is pending; set the last rect to the target" is left for
   step 7: sampling must skip a claim whose `restore != nil` and take the written goal as its baseline. The sub-settings
   are `windowMemoryTrackMaximized` (default on) and `windowMemoryTrackMinimized` (default off), their menu items come in
   step 10.

7. Sampling and recording (`windowmemory_sample.go`). Deviations from the plan: a sample is compared against the claim's
   BASELINE (`sampleState.baseline`), not against what the slot remembers: the restore executor sets it when it ends
   (`finishAtGoal`: the goal, which is the FITTED target, with the effective state), a restore that gives up or meets a
   fullscreen window forgets it and the sampler then seeds it from what it sees (so a window that can't be moved is never
   mistaken for a user placement), and a layout change forgets it too (the OS shoves windows around then, step 9 will
   restore them). This is also the answer to the open design point: under a layout with no entry only a real user move is
   recorded, so no entry is created out of nothing; a remembered state that isn't tracked is kept when the rect is recorded.
   Periodic sampling runs inside `scan()` (50ms budget, resumes at `sampleOffset`). Triggers: `EVENT_SYSTEM_MOVESIZEEND`
   (due at once, rect known stable) and the end of our own gesture (`softReset` now `Swap`s the session and posts
   `WM_GESTURE_ENDED`, due 250ms later, stable unless ESC cancelled it), both via a per-claim `sampleTrigger` and a 100ms
   timer (id 8) that runs only while a trigger is pending. After a gesture or a native move/size loop the next sample
   takes the state seen before it as current (`resync`), so a maximized window dragged away isn't snapped back. A window
   in a native modal move/size loop is not sampled at all (new `wincoe.GetGUIThreadInfo`, `GUI_INMOVESIZE`, instead of
   the optional `EVENT_SYSTEM_MOVESIZESTART`: stateless, can't get stuck). `ApplyStoredRect` schedules a new restore
   (after recording the state) instead of writing from the sampler. `persistState()` once per pass that recorded.

8. Register/unregister chord and notices (`windowmemory_register.go`, `overlay_notice.go`). RMB-down during a ModeMove
   gesture posts `WM_REGISTER_WINDOW` (+245) with `session.targetWnd` and is swallowed. The main thread runs
   `toggleRegistration`: reload the rules if edited (refuses while the rules file is unreadable), claim the window first
   if the scan hasn't (else it would be registered twice instead of un-registered), `toggleWindow` on a CLONE, edit the
   rules file (append / cut; `errDuplicateRuleID` reloads and retries with a fresh id), adopt the clone and the edit's
   stamp, update claims, `persistState`. A freshly registered window is claimed via `claimRegistered`: NO restore (it
   would undo what the user is still doing) and the sampler baseline is the registered placement, so the final place is
   recorded by the sample after the gesture ends. Duplicate tracking is the persisted setting
   `windowMemoryTrackDuplicates`, default ON (menu item still step 10). Overlay: `overlayIsRefusal` became the
   `overlayKind` enum (resize green, refusal red, registered green, not registered amber), notices are sized from
   their text (`wincoe.GetDC`/`ReleaseDC`/`DT_CALCRECT`, width min(640, work width - 40)); the refusal overlay is sized
   that way too. A notice shown during a gesture stays until `softReset` hides it; one shown after the gesture already
   ended gets a 6s timer. The notice is static at the toggle position (centered on the window, clamped).

9. Layout changes (`windowmemory_layout.go`). Triggers (`noteLayoutTrigger`): `WM_DISPLAYCHANGE`, `WM_SETTINGCHANGE` with
   `SPI_SETWORKAREA`, `WM_POWERBROADCAST` resume events, `WM_DPICHANGED`, session console/remote connect/disconnect and
   unlock, and `watchLayout` (each scan compares the layout key while windows are claimed; an unreadable layout counts
   as a trigger too). A trigger starts/slides a 1.5s quiet period during which `restoreDue`, `sampleDue`, the scan's
   sampling and claiming and the hinted scan do nothing (sample triggers and pending restores just wait). When it ends
   (`settleLayout`, called by the layout timer id 9 and, as a fallback, by every scan) the layout is read and every
   claim forgets its sampler baseline and gets a FRESH restore (replacing a pending one, whose goal may be for the old
   layout), which is a cheap no-op for a window already in place. An unreadable layout extends the quiet period by 1s,
   at most 5 times; then it gives up and the watch is re-seeded silently (so it doesn't re-trigger while unreadable).
   Not verified on real hardware: that the hidden main message window receives the broadcasts (it is a plain top-level
   window, not message-only, so it should), and the cost of the per-scan layout read (a rate-limited log fires if it
   takes over 5ms). Known risk: a window the user moved less than ~2s before a trigger, not yet sampled, is put back.

10. Notifications, menu, settings (`windowmemory_notify.go`, `windowmemory_menu.go`). Every problem still goes through
   `reportProblems`; `noteProblem` now hands out `*windowProblem` (same message, unwraps to the cause, remembers its
   `scanProblemKey`), and `classifyProblem` sorts them (elevated/UIPI, unresponsive via the new `errWindowUnresponsive`
   wrapped by the restore's ping failure, move failed = any other restore-op problem, layout clamped, process name,
   files, other). The notifier reports once per (kind, window+op) until `noteProblem(nil)` (a success) forgets it, prunes
   dead windows, batches everything pending into ONE notice (< 250 chars, program names from the claims, the full list
   stays in the log) and hands it to `m.notify` (`showTrayInfo`, now returning whether it was requested; nil in tests).
   A refused notice is retried after `noticeRetryDelay`, at most `maxNoticeAttempts` times. The state writer's `onError`
   is an `asyncProblemSink` (goroutine-safe) drained by the main thread's next `reportProblems`. "Layout clamped" is new:
   `restoreEvent.Adjusted` (restoreTarget.Adjusted) is announced by `noteClampedRestores` under `scanOpClamp`, forgotten
   at the next layout settle. Menu ids 33-39 (master toggle, restore maximized, restore minimized, track duplicates, greyed
   status line, open config folder, open log folder), all in `windowmemory_menu.go`; the master toggle is LIVE
   (`applyWindowMemoryEnabled`: `startWindowMemory` is idempotent, `stopWindowMemory` flushes and stops), the sub-toggles
   are greyed while it is off. The folders open from a goroutine (`openFolderAsync`); the log folder is the directory of
   the open log file (until step 12 it is the same as the config folder). Not verified on real hardware: the balloon text
   with a long program list, and toggling the master switch while windows are claimed.

10b. Two options (`windowMemoryRememberMoves`, default on; `windowMemoryRestoreAtStartup`, default off; menu ids 40/41,
   persisted). Remember moves off: `samplePass.sample` forgets the baseline and consumes the trigger and records nothing
   (neither rect nor state, and no `ApplyStoredRect` either), and `settleLayout` only re-restores the claims when the
   layout key really changed (`resettleClaims(restore)`), so a resume from sleep doesn't undo placements. Restore at startup
   off: `assignOpenWindows` clears the restore `claim` scheduled for the windows it claimed (they stay claimed, the
   sampler seeds from where they are); this also covers the master toggle being turned on live. The sampler's
   `inMoveSizeLoop` failure (seen for a classic console window even with everything elevated, cause unknown) no longer is a systray problem: it is logged once per window
   (`scanOpMoveLoop`) and the window is sampled as if it was not in a loop. The un-registered notice has its own color
   (`overlayKindUnregistered`, light blue). Manual test 2 ("move the window while winbollocks is down, then start it: the
   stored position wins") now needs the startup option on.

11. Owned windows (`windowmemory_owner.go`). `windowPlacement.Owner` (and the same field in `restoreGoal`, which
   `adoptBaseline`/`claimRegistered` convert from/to) is an `ownerOffset{Valid, DX, DY, SameMonitor}`: the window's
   Left/Top minus its owner's, and whether both were on one monitor. The owner is `GW_OWNER` via the new
   `windowSource.ownerOf` (owner, its rect, its monitor; no owner, a hidden or a minimized one = the zero value). It is
   read at registration (`readRegistrationTarget`) and by the sampler whenever it records a rect (`remember`; a state-only
   record keeps the stored offset). The restore (`restorePass.ownerAdjustedTarget`, called from `apply`) puts the window at
   owner rect + offset and fits that onto the monitors (only the owner's monitor if `SameMonitor`), falling back to the
   absolute rect when there is no usable owner; if the owner is itself claimed and has a restore pending it waits
   (`restoreBusyRetryDelay` steps, at most `maxOwnerRestoreWaits`), which is the "owners first" ordering. State file: an
   optional `"owner": {"dx","dy","same_monitor"}` object per layout entry, `stateFileVersion` stays 1 (an older build
   reading and rewriting the file drops the offsets, nothing else). The `GW_OWNER` branch of `win32WindowSource.ownerOf` has
   no test (it needs a visible owner window); the offset is relative to the owner's top-left, not its center. The
   `inMoveSizeLoop` failure for a classic console window is NOT UIPI (seen with everything elevated), cause unknown.

12. Config and log location (`configdir.go`). `bootstrapConfigDir` is the first thing `main()` does: config dir = `-cfgdir` flag, else env
   `winbollocks_cfg_dir`, else the exe's directory (`cwd` keyword; an unusable explicit value is skipped and reported, never fatal).
   `settingsFilePath`, `windowRulesFilePath` and `windowStateFilePath` became vars (file names are the `*FileName` consts), set once by
   `applyConfigDir` before any goroutine exists. The log file: env `winbollocks_log_file` (full path, or relative to the working
   directory like run.bat treats it; the `filepath.Base` sanitizing is gone, a bad file name falls back to the default), else the new
   persisted `logDir` setting (relative to the config dir), else the config dir. `logDir` is the first string setting
   (`persistedStringSettings`, `atomicString`), read by `readPersistedDisableFileLoggingEarly` before `logWorker` starts and
   re-applied by `loadSettings`; a changed value only applies after a restart. If the log dir can't be created the default path is used.
   `readcfg.bat`'s whitelist was deliberately NOT extended: it aborts when a whitelisted variable is already set in the environment,
   which would break the env input. No migration: config files found in the working directory but not in the config dir are only
   reported (log + one tray notice). Not verified on real hardware: `-cfgdir` combined with runasadmin.bat (run.bat doesn't forward
   arguments to the exe, so use the environment variable there), and a config dir on a network share.

13. Backlog cleanup. New sub-setting `windowMemoryRestoreRematched` (default on = the decided behaviour; menu id 42, persisted):
   `releaseStaleClaims` marks a window that was released because it stopped matching (not one that died) with its process id
   (`markReleased`, bounded, pruned of dead windows each scan); `claim` consumes the mark (`takeRematchMark`) and, with the option
   off and the same pid, skips the restore (the sampler then seeds its baseline from where the window is). A handle now naming a
   window of another process is a new window and is always restored. `getProcessNameFast` now uses `wincoe.ExePathFromPID` (no
   more fixed MAX_PATH buffer; every failure reads `<failed>`). README now describes the feature, the rules file, the pattern
   syntax and the settings rows.

14. Settings window (`settings_window.go`, wincoe `window_controls.go`). Every boolean in `persistedSettings` moved out of the
   tray menu into a resizable window (checkboxes in titled group frames drawn by the canvas, text word-wrapped by measuring with
   `DrawText(DT_CALCRECT)`, an always-visible vertical scrollbar, wheel and keyboard scrolling, Tab navigation via
   `IsDialogMessage` in the main thread's message loop only). Apply/Cancel/Defaults as asked: Cancel reverts to the values
   from when the window was opened and closes, closing with unapplied changes asks (No/Cancel keep it open), Esc counts as
   closing. `persistedSetting` got `def` (the built-in default, also what `init()` applies now, via `applySettingDefaults`),
   so there is one place for the defaults. `applySettingValues` is the one place that changes settings from the UI: one
   `saveSettings` per Apply, and `runSettingSideEffects` (drag-rate reset, Razer log line, live start/stop of the window memory).
   The window is the one window of ours that is NOT `isInternalOwnWindow`: gestures work on it, it counts for z-order
   verification/refocus and the window position memory can register it (rule: `winbollocks.exe` / `winbollocksSettingsClass` /
   `winbollocks settings`; our WinEvent hook skips our own process, so `noteWindowShown` and `noteWindowMoveSizeEnded` are called
   by hand). The tray menu now has only Settings..., the memory status line, the two folders, the held keys and Exit. Needs the
   common-controls manifest from `gen_ico_resource.go` (`regen_syso.bat`) to look themed. Not verified on real hardware: DPI change
   between monitors while it is open, a very small work area, and the window position memory restoring it.

15. Review of step 14. `gen_ico_resource.go` didn't compile (`UseCommonControlsV6` is the field), so `regen_syso.bat` must be
    re-run. No `BS_NOTIFY` on the checkboxes (keyboard focus is followed in `settingsDialogMessage`), PageUp/PageDown/Home/End
    scroll, group titles wrap, Cancel puts a command line override back even if the value didn't change, and the settings window
    reports its own show/move/foreground events to `winEventProc` (`reportWinEvent`, the hook skips our process).

16. Settings window dark mode (`settings_theme.go`, wincoe `theme.go`): follows the app mode, live; checkboxes are custom
    drawn in dark mode. A scroll hint sits between the buttons. Relayout measures with one DC, caches wrapped sizes and
    moves only the checkboxes that changed. Not verified on real hardware: the dark scrollbar and buttons (undocumented
    theme name and uxtheme ordinal), and whether resizing is now under the 25ms log threshold.

## Step 6, the restore executor: DONE (see Done, item 6)

The original plan, kept as the reference for what was built:

- Pending restores: map hwnd to `{ref, due, phase, attempts}`. A claim (scan, hint pass or startup assignment)
  schedules one at now+500ms; releasing a claim cancels it. Needs a restore timer (id 7) and the `claimState` growth.
- At the due time re-validate: alive, still claimed, identity still matches, no gesture active on it (else
  reschedule), not fullscreen (leave it alone). Then `restoreTargetFor(slot, layout, mons)`. If the rect is within
  2px and the state matches, do nothing.
- Action order: if the current state isn't normal, `ShowWindowAsync(SW_RESTORE)`; then `SetWindowPos` with
  `NOZORDER|NOACTIVATE|ASYNCWINDOWPOS`; then re-apply the stored state (maximize if that sub-setting is on;
  minimize with `SW_SHOWMINNOACTIVE` if that one is on; else leave normal). A minimized window whose stored state is
  minimized (and tracked) is left alone. A minimized or maximized window's snapshot rect is in workspace
  coordinates and must never be applied.
- Ping before each write, a few pings per scan at most; a window that fails a ping gets a backoff of about 5s.
  A ping blocks up to 150ms on the main thread. Open question: ping from a worker goroutine instead
  (`SendMessageTimeout` has no thread affinity).
- Verification about 500ms after the write: re-read; if it isn't at the target and no MOVESIZEEND or gesture
  happened for it since, re-apply once, then stop.
- Suppress sampling for a window while a restore or verification is pending; set its last rect to the target.
- Needs a way to read the sub-settings (restore maximized / minimized): add `atomic.Bool`s via
  `atomicBoolSetting` (menu items come in step 10).

## Step 7, sampling and recording: DONE (see Done, item 7)

The original plan, kept as the reference for what was built:

Each scan, for each claimed window: read the snapshot, build `sampleInput` (`Prev` = last state, or `Cur` on the
first sample after claiming and after a gesture ends; `GestureActive` from `activeSession`; `RectStable` = same rect
as the last sample or an explicit "finished moving" trigger), apply `decideSample`. `RecordRect` calls
`slot.set(layout, {rect, state})` for normal windows only; `RecordState` keeps the stored rect. One
`persistState()` per scan. Triggers: `EVENT_SYSTEM_MOVESIZEEND` (add the case in `winEventProc`), and the end of
our own gesture: change `softReset`'s `activeSession.Store(nil)` to `Swap`, post a "gesture ended" message with the
target, and sample about 250ms later (ESC-cancel uses async calls, an immediate sample would read a half-restored
window). Open design point: if the current layout has no stored entry, `slot.lookup` falls back to another
layout's entry; recording the fitted rect would make it the most recent entry and the fallback for every unknown
layout (an RDP session could shadow the docked placement). Proposed rule: for an inexact layout compare against
the applied target and record only on a real user move.

## Step 8: register/unregister chord and notices: DONE (see Done, item 8)

The original plan, kept as the reference for what was built:

- Hook thread: in `mouseProc`'s RMB-down branch, before `tryBeginResizeGestureAt`, if `activeSession` is non-nil
  with mode `ModeMove`, post a new message with the target HWND, swallow the RMB down (and up) as today, keep
  `markGestureUsedOnce`. Same modifier gating as resize (Alt/Ctrl disqualify).
- Main thread handler: manager ready, HWND alive and not ours; `reloadRulesIfChanged`; claim the window if the scan
  hasn't yet; read identity, snapshot, layout; `toggleWindow` on a CLONE of the store; edit the rules file, then adopt
  the clone (so store and file never diverge; on `errDuplicateRuleID` reload and retry with a fresh id); update
  claims (claim the new slot, or `afterSlotRemoved`); update `rulesStamp` from the edit's returned stamp;
  `persistState`; show the notice.
- The notice is plain words: what a slot is ("slot 2 of 3"), how windows are identified (exe, class, title
  pattern), the pattern in use, the rule id, where to edit. Texts needed for: created rule, added slot, removed slot,
  rule removed, process name unreadable, duplicate tracking off, rule/slot limit reached, monitors unreadable,
  rules file edit failed, feature off or not ready.
- Colors: green registered, amber (COLORREF 0x0000BFFF) not registered and other failures, red stays for refused
  gestures. Generalize the overlay's `overlayIsRefusal bool` to a kind enum (touch points: `overlayWndProc`,
  `showOverlayCentered`, `showRefusalOverlay`, the refusal timer case in `wndProc`). Size from the text with
  `DrawText` `DT_CALCRECT|DT_WORDBREAK` (needs wincoe `GetDC`/`ReleaseDC`), width capped at min(640, work width -
  40), clamped into the work area; extract the centering/clamping out of `showRefusalOverlay`. No timer: it stays
  until the gesture ends (`softReset` hides the overlay); a second RMB toggles again and replaces the text.
- Open: does the notice follow the window (default: static at the toggle position)? Default of "track duplicate
  windows"?

## Step 9: layout changes: DONE (see Done, item 9)

The original plan, kept as the reference for what was built:

Triggers: `WM_DISPLAYCHANGE`, `WM_SETTINGCHANGE` (work area), `WM_POWERBROADCAST` resume, the existing
`WM_WTSSESSION_CHANGE` handler plus remote connect/disconnect (verify that the hidden top-level message window gets
the broadcasts); `WM_DPICHANGED` is unreliable for a hidden window, so also compare the layout key each scan
(measure the cost first). Each trigger sets `quietUntil = now + 1.5s` (sliding); during it no sampling, recording or
restoring (the OS shoves windows around on monitor removal and that must not be recorded under the old key). When it
settles: recompute the key, restore every claimed window to the new layout's placement (the "already there" test
makes a no-op cheap), then resume sampling. The scan must also honour the quiet period.

## Step 10: notifications, menu, settings: DONE (see Done, item 10)

The original plan, kept as the reference for what was built:

- Failure aggregator: kinds access denied (UIPI), unresponsive, move failed, layout clamped, process name
  unreadable, bad rules/state file. Report once per (kind, window) until a success clears it; prune dead windows;
  one batched message under about 250 chars, full list in the log. Make `showTrayInfo` return whether it was shown,
  so a dropped message can be retried next scan. Wire the state writer's `onError` (currently nil in
  `startWindowMemory`, so failures only log) and `reportProblems` into it.
- Menu ids end at 32, so new ones start at 33: master toggle, restore maximized, restore minimized, track
  duplicates, a greyed status line (rules, slots, tracked now, last problem), Open config folder, Open log folder
  (`OpenFolderInExplorer` in a goroutine; config folder = directory of the rules file, absolute). Persist the new
  bools via `atomicBoolSetting`.
- Open: the master toggle needs live start/stop (`windowMemoryEnabled` is only read at startup): make
  `startWindowMemory`/`stopWindowMemory` re-entrant, or label it "applies after restart".

## Step 11: owned windows (dialogs): DONE (see Done, item 11)

The original plan, kept as the reference for what was built:

Extend `windowPlacement` with an optional owner offset (dx, dy relative to the owner's rect) and a "same monitor as
owner" flag, plus optional JSON fields. Detect ownership at registration (`GetRelatedWindow(GW_OWNER)` /
`GetRootOwner`). Restore owners before owned windows; place the dialog at the owner's current rect plus the offset,
clamp to the owner's monitor if the flag is set; without an owner now, fall back to the absolute rect. Open: keep
`stateFileVersion` at 1 with optional fields (a downgrade then rewrite silently drops them) or bump it (any other
version makes `loadState` quarantine the file)? Leaning to no bump.

## Step 12: config and log location: DONE (see Done, item 12)

The original plan, kept as the reference for what was built:

Config dir resolution: `-cfgdir` flag (hand-rolled like `-nolog`), then env `winbollocks_cfg_dir`, then the exe's
directory ("cwd" keyword allowed). Log location: `winbollocks_log_file` may be a full path (relax the
`filepath.Base` sanitizing in `initLogFile` for this trusted value only), else config key `logDir`, default the
config dir. Pitfalls: `saveSettings` rewrites the whole file from `persistedSettings` (bools only), so a string
`logDir` would be dropped unless saving is extended; `readPersistedDisableFileLoggingEarly` must be generalized to
read the bootstrap keys before `logWorker` starts; `readcfg.bat` aborts when a whitelisted variable is already set
in the environment, which conflicts with env input; moving the default from the working directory to the exe's
directory makes existing files look lost (migration or warning); decide whether the settings INI moves too (then
the config dir must be resolved before the early bootstrap read).

## Backlog and pins

- Restore relative to the monitor layout: when the layout (resolution, DPI, arrangement) differs from the one a position
  was last saved under and the slot has no entry for the current layout, `restoreTargetFor` takes the most recent entry
  of another layout and only clamps it onto the monitors (`fitRectToMonitors`), so the window keeps its absolute pixels.
  Instead, remember with each entry the rect relative to the monitor it was on (the monitor's rect plus the window's
  rect as fractions of that monitor's work area), and under another layout map those fractions onto the corresponding
  monitor (same index, else nearest by position), so the window ends up in a similar place and with a similar
  proportion of the screen as under the original resolution; keep the clamping as the final safety net, and keep the
  exact per-layout entry winning once the user placed the window under the new layout. Open: which monitor to pick when
  the monitor count differs, how to scale sizes between different DPIs, minimum sizes, whether to scale at all when
  only the DPI changed (same pixel size).
- Scan cost: the log showed "slow scan: 6.8ms for 23 window(s)". The walk touches every top-level window including
  the hidden ones (hundreds of syscalls). Measure which part dominates; consider raising the 5ms slow-log threshold.
- `todo.txt` has an unverified DPI-crossing note for resize; the verification pass touches the same area.
- Alternative for restoring min/max windows: `SetWindowPlacement` sets rect and state atomically but is
  synchronous (needs a ping, no wincoe wrapper). Not chosen; revisit if `ShowWindowAsync` + `SetWindowPos` is flaky.

## Risks

- An app that moves itself after the verification pass looks like a user move and overwrites the memory.
- Mixed-DPI monitors: `SetWindowPos` sizing can make per-monitor-aware apps resize themselves and fight the
  verification pass.
- UIPI: elevated windows can't be moved unless winbollocks is elevated; reads still work except the exe name of
  protected processes.
- UWP/ApplicationFrameHost windows share one exe and class, so rules differ only by title.
- `SW_RESTORE` of an inactive maximized/minimized window may steal focus (unverified).
- A window moved only while winbollocks wasn't running is overwritten at the next start (by design).
- HWND reuse: the pid check mitigates it but can't eliminate it.
- Pings and other sent messages can dispatch main-thread messages: scans keep their `scanning` guard.
- Cloaked windows (other virtual desktops) must stay included in the scan, unlike `isWindowReallyOnScreen`.

## Manual tests for the whole feature

1. Register Notepad, restart winbollocks, positions come back. 2. Move the window while winbollocks is down, then
start it: the stored position wins. 3. Close and reopen: restore after about 500ms, no flicker loop. 4. Two
identical windows, duplicate tracking on and off. 5. Maximized registered window across a restart, with the
sub-settings. 6. Winkey+LMB drag a maximized registered window: no snap back on release. 7. ESC during a drag of a
registered window. 8. Fullscreen app: left alone. 9. Elevated window while not elevated: one aggregated
notification. 10. A really hung window (regedit's Find during a search): no main-thread stall. 11. Unplug/replug a
monitor, change DPI, sleep resume, RDP, lock/unlock. 12. Edit the rules file while running: break a pattern, fix
it, slots survive. 13. Leftover `.powergotlost` after a simulated crash mid-write: state recovers. 14. UWP windows
and windows on other virtual desktops. 15. A VirtualBox VM window. 16. Browser windows whose title changes all the
time: claim and release. 17. Systray menu open while scans run. 18. Long or control-character titles. 19. Start menu
open while registering.

## wincoe additions still needed

- `GA_PARENT` (1), if hints ever need it (`GA_ROOT` exists).
- `SW_SHOWNOACTIVATE` (4). (`SW_SHOWNORMAL` lives in `shellopen.go`.)
- Optional: `EVENT_SYSTEM_MOVESIZESTART` (0x000A, needs gofmt realignment of that const block),
  `EVENT_OBJECT_NAMECHANGE` (0x800C), `SetWindowPlacement`.