//go:build windows && amd64

package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseCfgDirFlag(t *testing.T) {
	tests := []struct {
		name      string
		args      []string
		wantValue string
		wantFound bool
		wantErr   error
	}{
		{"no args", nil, "", false, nil},
		{"other flags only", []string{"-nolog"}, "", false, nil},
		{"separate value", []string{"-cfgdir", `D:\cfg`}, `D:\cfg`, true, nil},
		{"double dash", []string{"--cfgdir", `D:\cfg`}, `D:\cfg`, true, nil},
		{"equals", []string{`-cfgdir=D:\cfg`}, `D:\cfg`, true, nil},
		{"equals keeps an inner =", []string{`--cfgdir=D:\a=b`}, `D:\a=b`, true, nil},
		{"empty equals", []string{"-cfgdir="}, "", true, nil},
		{"missing value", []string{"-cfgdir"}, "", true, errCfgDirFlagNoValue},
		{"value looks like a flag", []string{"-cfgdir", "-nolog"}, "", true, errCfgDirFlagNoValue},
		{"longer flag name is another flag", []string{"-cfgdirx", "foo"}, "", false, nil},
		{"first one wins", []string{"-cfgdir=a", "-cfgdir=b"}, "a", true, nil},
		{"after other flags", []string{"-nolog", "-cfgdir", "x"}, "x", true, nil},
	}
	for _, tt := range tests {
		value, found, err := parseCfgDirFlag(tt.args)
		if value != tt.wantValue || found != tt.wantFound {
			t.Errorf("%s: got (%q, %v), want (%q, %v)", tt.name, value, found, tt.wantValue, tt.wantFound)
		}
		if (err == nil) != (tt.wantErr == nil) || (tt.wantErr != nil && !errors.Is(err, tt.wantErr)) {
			t.Errorf("%s: err=%v, want %v", tt.name, err, tt.wantErr)
		}
	}
}

func TestAbsoluteAgainst(t *testing.T) {
	base := t.TempDir()
	if got, ok := absoluteAgainst(base, `sub\x`); !ok || got != filepath.Join(base, "sub", "x") {
		t.Errorf("relative: %q %v", got, ok)
	}
	if got, ok := absoluteAgainst(base, base); !ok || got != base {
		t.Errorf("absolute: %q %v", got, ok)
	}
	if got, ok := absoluteAgainst(base, `\x`); !ok || got != filepath.Join(filepath.VolumeName(base), `\x`) {
		t.Errorf("rooted without a drive: %q %v", got, ok)
	}
	if _, ok := absoluteAgainst(base, `C:x`); ok {
		t.Error("a drive-relative path must be refused")
	}
	if _, ok := absoluteAgainst("", `x`); ok {
		t.Error("a relative path with no base must be refused")
	}
}

func TestResolveConfigDir(t *testing.T) {
	exeDir, cwd, other := t.TempDir(), t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(cwd, "sub"), 0o750); err != nil {
		t.Fatal(err)
	}
	notADir := filepath.Join(t.TempDir(), "afile")
	mustWriteFile(t, notADir, []byte("x"))
	missing := filepath.Join(t.TempDir(), "does", "not", "exist")

	tests := []struct {
		name         string
		in           configDirInputs
		wantDir      string
		wantSource   string
		wantProblems int
		wantProblem  error
	}{
		{"default", configDirInputs{exeDir: exeDir, cwd: cwd}, exeDir, "default", 0, nil},
		{"flag", configDirInputs{args: []string{"-cfgdir", other}, exeDir: exeDir, cwd: cwd}, other, "flag", 0, nil},
		{"flag with equals", configDirInputs{args: []string{"--cfgdir=" + other}, exeDir: exeDir, cwd: cwd}, other, "flag", 0, nil},
		{"env", configDirInputs{env: other, exeDir: exeDir, cwd: cwd}, other, "environment", 0, nil},
		{"flag beats env", configDirInputs{args: []string{"-cfgdir", other}, env: cwd, exeDir: exeDir, cwd: cwd}, other, "flag", 0, nil},
		{"invalid flag falls back to env", configDirInputs{args: []string{"-cfgdir=" + missing}, env: other, exeDir: exeDir, cwd: cwd}, other, "environment", 1, errCfgDirBad},
		{"everything invalid falls back to the exe dir", configDirInputs{args: []string{"-cfgdir=" + missing}, env: notADir, exeDir: exeDir, cwd: cwd}, exeDir, "default", 2, errCfgDirBad},
		{"empty flag value", configDirInputs{args: []string{"-cfgdir="}, exeDir: exeDir, cwd: cwd}, exeDir, "default", 1, errCfgDirEmpty},
		{"flag without value", configDirInputs{args: []string{"-cfgdir"}, exeDir: exeDir, cwd: cwd}, exeDir, "default", 1, errCfgDirFlagNoValue},
		{"cwd keyword", configDirInputs{args: []string{"-cfgdir", "CWD"}, exeDir: exeDir, cwd: cwd}, cwd, "flag", 0, nil},
		{"cwd keyword without a working directory", configDirInputs{args: []string{"-cfgdir", "cwd"}, exeDir: exeDir}, exeDir, "default", 1, errCfgDirNoCwd},
		{"relative to the working directory", configDirInputs{args: []string{"-cfgdir", "sub"}, exeDir: exeDir, cwd: cwd}, filepath.Join(cwd, "sub"), "flag", 0, nil},
		{"unknown exe dir falls back to the working directory", configDirInputs{cwd: cwd}, cwd, "working directory", 0, nil},
		{"nothing known", configDirInputs{}, "", "relative", 1, errCfgDirNoCwd},
	}
	for _, tt := range tests {
		res := resolveConfigDir(tt.in)
		if res.Dir != tt.wantDir || !strings.Contains(res.Source, tt.wantSource) || len(res.Problems) != tt.wantProblems {
			t.Errorf("%s: got dir=%q source=%q problems=%v; want dir=%q source containing %q and %d problem(s)",
				tt.name, res.Dir, res.Source, res.Problems, tt.wantDir, tt.wantSource, tt.wantProblems)
			continue
		}
		if tt.wantProblem != nil && !errors.Is(res.Problems[0], tt.wantProblem) {
			t.Errorf("%s: first problem %v must wrap %v", tt.name, res.Problems[0], tt.wantProblem)
		}
	}
}

func TestApplyConfigDir(t *testing.T) {
	savedDir, savedSettings, savedRules, savedState := configDir, settingsFilePath, windowRulesFilePath, windowStateFilePath
	defer func() {
		configDir, settingsFilePath, windowRulesFilePath, windowStateFilePath = savedDir, savedSettings, savedRules, savedState
	}()
	dir := t.TempDir()
	applyConfigDir(dir)
	if settingsFilePath != filepath.Join(dir, settingsFileName) || windowRulesFilePath != filepath.Join(dir, windowRulesFileName) ||
		windowStateFilePath != filepath.Join(dir, windowStateFileName) || configDir != dir {
		t.Errorf("paths: %q %q %q %q", configDir, settingsFilePath, windowRulesFilePath, windowStateFilePath)
	}
	applyConfigDir("")
	if settingsFilePath != settingsFileName || windowRulesFilePath != windowRulesFileName || windowStateFilePath != windowStateFileName {
		t.Errorf("an empty dir must leave the bare file names: %q %q %q", settingsFilePath, windowRulesFilePath, windowStateFilePath)
	}
}

func TestLegacyConfigFiles(t *testing.T) {
	cwd, dir := t.TempDir(), t.TempDir()
	if names, err := legacyConfigFiles(cwd, dir); err != nil || len(names) != 0 {
		t.Fatalf("nothing anywhere: %v %v", names, err)
	}
	mustWriteFile(t, filepath.Join(cwd, settingsFileName), []byte("x"))
	mustWriteFile(t, filepath.Join(cwd, windowRulesFileName), []byte("x"))
	mustWriteFile(t, filepath.Join(dir, windowRulesFileName), []byte("y")) // already there: not legacy
	names, err := legacyConfigFiles(cwd, dir)
	if err != nil || len(names) != 1 || names[0] != settingsFileName {
		t.Errorf("got %v err=%v", names, err)
	}
	if names, err := legacyConfigFiles(cwd, cwd); err != nil || len(names) != 0 {
		t.Errorf("the same directory has no legacy files: %v %v", names, err)
	}
	if names, err := legacyConfigFiles("", dir); err != nil || len(names) != 0 {
		t.Errorf("unknown working directory: %v %v", names, err)
	}
	if names, err := legacyConfigFiles(cwd, strings.ToUpper(cwd)); err != nil || len(names) != 0 {
		t.Errorf("the same directory spelled differently: %v %v", names, err)
	}
}

func TestResolveLogFilePath(t *testing.T) {
	cfg, cwd, other := t.TempDir(), t.TempDir(), t.TempDir()
	def := filepath.Join(cfg, defaultLogFileName)

	tests := []struct {
		name        string
		env, logDir string
		want        string
		wantWarning bool
	}{
		{"default", "", "", def, false},
		{"blank values are unset", "  ", "  ", def, false},
		{"absolute env", filepath.Join(other, "x.log"), "", filepath.Join(other, "x.log"), false},
		{"relative env is relative to the working directory", `.\x.log`, "", filepath.Join(cwd, "x.log"), false},
		{"traversal is allowed", `sub\..\y.log`, "", filepath.Join(cwd, "y.log"), false},
		{"env with a trailing separator is a directory", other + `\`, "", filepath.Join(other, defaultLogFileName), false},
		{"env naming an existing directory", other, "", filepath.Join(other, defaultLogFileName), false},
		{"env beats logDir", filepath.Join(other, "x.log"), "logs", filepath.Join(other, "x.log"), false},
		{"relative logDir is relative to the config directory", "", "logs", filepath.Join(cfg, "logs", defaultLogFileName), false},
		{"absolute logDir", "", other, filepath.Join(other, defaultLogFileName), false},
		{"reserved device name", filepath.Join(other, "nul.log"), "", def, true},
		{"drive-relative env", `C:x.log`, "", def, true},
		{"drive-relative logDir", "", `C:logs`, def, true},
		{"NUL character", "a\x00b.log", "", def, true},
	}
	for _, tt := range tests {
		got, warning := resolveLogFilePath(tt.env, tt.logDir, cfg, cwd)
		if got != tt.want || (warning != "") != tt.wantWarning {
			t.Errorf("%s: got %q (warning %q), want %q (warning=%v)", tt.name, got, warning, tt.want, tt.wantWarning)
		}
	}

	// With the working directory unknown a relative env value is left to the OS.
	if got, warning := resolveLogFilePath(`.\x.log`, "", cfg, ""); got != "x.log" || warning != "" {
		t.Errorf("unknown cwd: %q %q", got, warning)
	}
}

func TestEnsureLogDir(t *testing.T) {
	base := t.TempDir()
	nested := filepath.Join(base, "a", "b", "x.log")
	if err := ensureLogDir(nested); err != nil {
		t.Fatalf("creating nested: %v", err)
	}
	if fi, err := os.Stat(filepath.Dir(nested)); err != nil || !fi.IsDir() {
		t.Errorf("the directory must exist: %v", err)
	}
	if err := ensureLogDir(nested); err != nil {
		t.Errorf("an existing directory is fine: %v", err)
	}
	if err := ensureLogDir("x.log"); err != nil {
		t.Errorf("a bare file name needs nothing: %v", err)
	}
	file := filepath.Join(base, "afile")
	mustWriteFile(t, file, []byte("x"))
	if err := ensureLogDir(filepath.Join(file, "x.log")); !errors.Is(err, errLogDirBad) {
		t.Errorf("a file where the directory should be: %v", err)
	}
}

func TestStringSettings(t *testing.T) {
	var a atomicString
	if a.Load() != "" {
		t.Error("the zero value is empty")
	}
	a.Store("D:\\logs")
	if a.Load() != "D:\\logs" {
		t.Errorf("Load: %q", a.Load())
	}
	for _, v := range []string{"a\nb", "a\rb", "a\x00b"} {
		if validSettingString(v) {
			t.Errorf("%q must be invalid", v)
		}
	}
	if !validSettingString(`D:\my logs`) || !validSettingString("") {
		t.Error("ordinary values and the empty one must be valid")
	}
	var bad atomicString
	bad.Store("a\nb")
	if got := (&persistedStringSetting{name: "x", v: &bad}).valueToPersist(); got != "" {
		t.Errorf("an unwritable value must persist as empty, got %q", got)
	}
	if got := (&persistedStringSetting{name: "x", v: &a}).valueToPersist(); got != "D:\\logs" {
		t.Errorf("valueToPersist: %q", got)
	}
}

func TestReadPersistedBootstrapSettingsEarly(t *testing.T) {
	savedPath, savedLogDir, savedNoLog := settingsFilePath, logDirSetting.Load(), disableFileLogging.Load()
	defer func() {
		settingsFilePath = savedPath
		logDirSetting.Store(savedLogDir)
		disableFileLogging.Store(savedNoLog)
	}()

	p := filepath.Join(t.TempDir(), "s.ini")
	settingsFilePath = p
	logDirSetting.Store("")
	disableFileLogging.Store(false)
	readPersistedDisableFileLoggingEarly() // a missing file changes nothing
	if logDirSetting.Load() != "" || disableFileLogging.Load() {
		t.Fatal("a missing file must change nothing")
	}

	mustWriteFile(t, p, []byte("# c\r\ndisableFileLogging = true\r\nlogDir = D:\\my logs\r\nlogDir = ignored\r\n"))
	readPersistedDisableFileLoggingEarly()
	if logDirSetting.Load() != `D:\my logs` || !disableFileLogging.Load() {
		t.Errorf("got logDir=%q noLog=%v", logDirSetting.Load(), disableFileLogging.Load())
	}

	// An explicit -nolog must not be overridden, the logDir is still read.
	disableFileLogging.Store(true)
	logDirSetting.Store("")
	disableFileLoggingForcedByCmdline = true
	defer func() { disableFileLoggingForcedByCmdline = false }()
	mustWriteFile(t, p, []byte("disableFileLogging = false\nlogDir = E:\\l\n"))
	readPersistedDisableFileLoggingEarly()
	if !disableFileLogging.Load() || logDirSetting.Load() != `E:\l` {
		t.Errorf("forced: got logDir=%q noLog=%v", logDirSetting.Load(), disableFileLogging.Load())
	}
}