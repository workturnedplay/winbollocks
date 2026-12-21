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
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"

	"github.com/workturnedplay/wincoe"
)

// Config and log location. The CONFIG DIRECTORY holds the settings file, the window rules file and the window state
// file. It is resolved once, in bootstrapConfigDir (first thing in main(), before any goroutine exists and before any
// file is read), from, in this order of precedence:
//   - the -cfgdir DIR / -cfgdir=DIR / --cfgdir DIR / --cfgdir=DIR command-line flag,
//   - the winbollocks_cfg_dir environment variable (deliberately NOT a readcfg.env key: readcfg.bat refuses a
//     whitelisted variable that is already set in the environment),
//   - the directory of the executable.
//
// The value "cwd" stands for the working directory; any other relative value is relative to it. An explicit value
// that can't be used (empty, not an existing directory...) is reported and skipped, the next source is tried.
//
// The LOG FILE is, in this order: the winbollocks_log_file environment variable (readcfg.env's key, a full path or
// relative to the working directory), the logDir line of the settings file (a directory, relative to the config
// directory; read once at startup, see readPersistedDisableFileLoggingEarly), else winbollocks_debug.log in the
// config directory.
//
// Before this existed everything lived in the working directory: files found there but not in the config directory
// are reported (legacyConfigFiles) but never migrated or used.

const (
	settingsFileName    = selfName + "_settings.ini"
	windowRulesFileName = selfName + "_windowrules.ini"
	windowStateFileName = selfName + "_windowstate.json"
	defaultLogFileName  = selfName + "_debug.log"

	cfgDirFlagName   = "cfgdir"
	cfgDirEnvName    = selfName + "_cfg_dir"
	cfgDirCwdKeyword = "cwd"

	// logDirSettingName is the settings file key of the log directory.
	logDirSettingName = "logDir"

	// logDirPerm is the mode of a log directory this program has to create (Windows ignores the mode bits, ACLs are inherited).
	logDirPerm os.FileMode = 0o750

	// configNoticeMaxRunes bounds the systray notice about the config directory (the details are in the log).
	configNoticeMaxRunes = 200
)

var (
	errCfgDirFlagNoValue = errors.New("the -" + cfgDirFlagName + " flag needs a directory (write -" + cfgDirFlagName + "=DIR if the directory starts with '-')")
	errCfgDirEmpty       = errors.New("empty config directory")
	errCfgDirBad         = errors.New("unusable config directory")
	errCfgDirNoCwd       = errors.New("the working directory is unknown")
	errLogDirBad         = errors.New("unusable log directory")
)

// configDir is the resolved config directory ("" until applyConfigDir ran: then every file name is relative to the
// working directory, which is what the unit tests rely on). Written once, early, before any goroutine exists.
var configDir string

// configStartup is what bootstrapConfigDir found, for reportConfigDirStartup (and the log location). Written once, early.
var configStartup configStartupInfo

type configStartupInfo struct {
	source     string  // where the config directory came from, in words
	cwd        string  // the working directory at startup, "" if unknown
	problems   []error // everything that was ignored or couldn't be determined
	legacyFrom string  // the directory (the working directory) the legacy files were found in
	legacy     []string
}

// atomicString is a string that can be read and replaced from any goroutine.
type atomicString struct{ p atomic.Pointer[string] }

func (a *atomicString) Load() string {
	if s := a.p.Load(); s != nil {
		return *s
	}
	return ""
}

func (a *atomicString) Store(s string) { a.p.Store(&s) }

// persistedStringSetting is the string counterpart of persistedSetting: a "name = value" line of the settings file.
type persistedStringSetting struct {
	name    string
	v       *atomicString
	comment string // written as a comment line above the setting
}

// logDirSetting is the logDir setting: the directory of the log file, "" meaning the config directory.
var logDirSetting atomicString

// persistedStringSettings lists the string settings that survive a restart, see persistedSettings for the bool ones.
var persistedStringSettings = []persistedStringSetting{
	{
		name:    logDirSettingName,
		v:       &logDirSetting,
		comment: "logDir: directory of the log file (empty = the config directory; a relative path is relative to the config directory); only read at startup. winbollocks_log_file, if set, wins.",
	},
}

// validSettingString reports whether v can be written to and read back from one line of the settings file.
func validSettingString(v string) bool { return !strings.ContainsAny(v, "\r\n\x00") }

// valueToPersist is what saveSettings writes for this setting.
func (s *persistedStringSetting) valueToPersist() string {
	v := s.v.Load()
	if !validSettingString(v) {
		return ""
	}
	return v
}

/* ---------------- Paths ---------------- */

// absoluteAgainst makes p absolute against base (p itself, cleaned, if it is absolute already). ok is false for what
// can't be resolved meaningfully: a drive-relative path (C:foo, it depends on a per-drive current directory) and a
// relative path while base is unknown.
func absoluteAgainst(base, p string) (abs string, ok bool) {
	switch {
	case filepath.IsAbs(p):
		return filepath.Clean(p), true
	case filepath.VolumeName(p) != "":
		return "", false
	case base == "":
		return "", false
	case strings.HasPrefix(p, `\`) || strings.HasPrefix(p, "/"):
		return filepath.Join(filepath.VolumeName(base), p), true // rooted, no drive: the base's drive
	default:
		return filepath.Join(base, p), true
	}
}

// endsWithPathSeparator reports whether p names a directory by its trailing separator.
func endsWithPathSeparator(p string) bool {
	return strings.HasSuffix(p, `\`) || strings.HasSuffix(p, "/")
}

// regularFileExists reports whether path exists and is a regular file; a missing file is no error.
func regularFileExists(path string) (bool, error) {
	fi, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("regularFileExists: %w", err)
	}
	return fi.Mode().IsRegular(), nil
}

// sameDirectory reports whether a and b are the same directory. Any failure to tell counts as "different" (the
// worst outcome is an unneeded warning, see legacyConfigFiles).
func sameDirectory(a, b string) bool {
	if strings.EqualFold(filepath.Clean(a), filepath.Clean(b)) {
		return true
	}
	fa, errA := os.Stat(a)
	fb, errB := os.Stat(b)
	if errA != nil || errB != nil {
		return false
	}
	return os.SameFile(fa, fb)
}

/* ---------------- The config directory ---------------- */

// parseCfgDirFlag looks for the -cfgdir flag in args (os.Args without the program name). found is true if the flag is
// there at all, err says it has no usable value (the first occurrence wins). A separate value must not start with
// '-' (it would be taken for another flag); write -cfgdir=VALUE for such a directory.
func parseCfgDirFlag(args []string) (value string, found bool, err error) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		name, inlineValue, hasInline := strings.Cut(arg, "=")
		if name != "-"+cfgDirFlagName && name != "--"+cfgDirFlagName {
			continue
		}
		if hasInline {
			return inlineValue, true, nil
		}
		if i+1 >= len(args) || strings.HasPrefix(args[i+1], "-") {
			return "", true, fmt.Errorf("parseCfgDirFlag: %q: %w", arg, errCfgDirFlagNoValue)
		}
		return args[i+1], true, nil
	}
	return "", false, nil
}

// explicitConfigDir turns a config directory somebody asked for (flag or environment) into an absolute, existing
// directory, or says why it can't.
func explicitConfigDir(value, cwd string) (string, error) {
	v := strings.TrimSpace(value)
	if v == "" {
		return "", fmt.Errorf("explicitConfigDir: %w", errCfgDirEmpty)
	}
	if strings.ContainsRune(v, 0) {
		return "", fmt.Errorf("explicitConfigDir: %q contains a NUL character: %w", v, errCfgDirBad)
	}
	var dir string
	if strings.EqualFold(v, cfgDirCwdKeyword) {
		if cwd == "" {
			return "", fmt.Errorf("explicitConfigDir: %q: %w", v, errCfgDirNoCwd)
		}
		dir = filepath.Clean(cwd)
	} else {
		abs, ok := absoluteAgainst(cwd, v)
		if !ok {
			return "", fmt.Errorf("explicitConfigDir: %q can't be made absolute (a drive-relative path, or no working directory known): %w", v, errCfgDirBad)
		}
		dir = abs
	}
	fi, err := os.Stat(dir)
	if err != nil {
		return "", fmt.Errorf("explicitConfigDir: %q: %w: %w", dir, errCfgDirBad, err)
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("explicitConfigDir: %q is not a directory: %w", dir, errCfgDirBad)
	}
	return dir, nil
}

// configDirInputs is everything resolveConfigDir looks at, so that it can be tested without touching the process.
type configDirInputs struct {
	args   []string // os.Args without the program name
	env    string   // the winbollocks_cfg_dir environment variable
	exeDir string   // the directory of the executable, "" if unknown
	cwd    string   // the working directory, "" if unknown
}

type configDirResult struct {
	Dir      string // "" only if nothing at all is known: file names are then relative to the working directory
	Source   string
	Problems []error
}

// resolveConfigDir picks the config directory, see the part header above for the order. Whatever couldn't be used is
// in Problems; there is always a result.
func resolveConfigDir(in configDirInputs) configDirResult {
	var res configDirResult

	type candidate struct{ value, source string }
	var cands []candidate
	flagValue, flagFound, flagErr := parseCfgDirFlag(in.args)
	switch {
	case flagErr != nil:
		res.Problems = append(res.Problems, fmt.Errorf("resolveConfigDir: %w", flagErr))
	case flagFound:
		cands = append(cands, candidate{flagValue, "the -" + cfgDirFlagName + " command-line flag"})
	}
	if env := strings.TrimSpace(in.env); env != "" {
		cands = append(cands, candidate{env, "the " + cfgDirEnvName + " environment variable"})
	}

	for _, c := range cands {
		dir, err := explicitConfigDir(c.value, in.cwd)
		if err != nil {
			res.Problems = append(res.Problems, fmt.Errorf("resolveConfigDir: ignoring the config directory from %s: %w", c.source, err))
			continue
		}
		res.Dir, res.Source = dir, c.source
		return res
	}

	switch {
	case in.exeDir != "":
		res.Dir, res.Source = filepath.Clean(in.exeDir), "the executable's directory (the default)"
	case in.cwd != "":
		res.Dir, res.Source = filepath.Clean(in.cwd), "the working directory (the executable's directory is unknown)"
	default:
		res.Source = "relative to the working directory (neither the executable's nor the working directory is known)"
		res.Problems = append(res.Problems, fmt.Errorf("resolveConfigDir: no usable config directory: %w", errCfgDirNoCwd))
	}
	return res
}

// applyConfigDir makes dir the config directory: every config file path is put inside it. Called once, early
// (bootstrapConfigDir), before any goroutine exists and before any of the paths is read.
func applyConfigDir(dir string) {
	configDir = dir
	settingsFilePath = filepath.Join(dir, settingsFileName)
	windowRulesFilePath = filepath.Join(dir, windowRulesFileName)
	windowStateFilePath = filepath.Join(dir, windowStateFileName)
}

// legacyConfigFiles lists the config files that exist in cwd (where they used to live) but not in dir (where they
// are looked for now). An error means some of the checks couldn't be made, names is still what was found.
func legacyConfigFiles(cwd, dir string) (names []string, err error) {
	if cwd == "" || dir == "" || sameDirectory(cwd, dir) {
		return nil, nil
	}
	var errs []error
	for _, name := range [...]string{settingsFileName, windowRulesFileName, windowStateFileName} {
		inCwd, cwdErr := regularFileExists(filepath.Join(cwd, name))
		if cwdErr != nil {
			errs = append(errs, cwdErr)
			continue
		}
		if !inCwd {
			continue
		}
		inDir, dirErr := regularFileExists(filepath.Join(dir, name))
		if dirErr != nil {
			errs = append(errs, dirErr)
			continue
		}
		if !inDir {
			names = append(names, name)
		}
	}
	if len(errs) > 0 {
		return names, fmt.Errorf("legacyConfigFiles: %w", errors.Join(errs...))
	}
	return names, nil
}

// bootstrapConfigDir resolves and applies the config directory and notes what reportConfigDirStartup has to say about
// it. Must be the first thing main() does (nothing may read a config path before), on the main thread, before any
// goroutine is started; it doesn't log (logging isn't up yet).
func bootstrapConfigDir() {
	var problems []error

	exeDir := ""
	if exe, exeErr := os.Executable(); exeErr != nil {
		problems = append(problems, fmt.Errorf("bootstrapConfigDir: can't find the executable's own path: %w", exeErr))
	} else {
		exeDir = filepath.Dir(exe)
	}
	cwd, cwdErr := os.Getwd()
	if cwdErr != nil {
		problems = append(problems, fmt.Errorf("bootstrapConfigDir: can't get the working directory: %w", cwdErr))
		cwd = ""
	}
	args := os.Args
	if len(args) > 0 {
		args = args[1:]
	}

	res := resolveConfigDir(configDirInputs{args: args, env: os.Getenv(cfgDirEnvName), exeDir: exeDir, cwd: cwd})
	applyConfigDir(res.Dir)
	problems = append(problems, res.Problems...)

	legacy, legacyErr := legacyConfigFiles(cwd, res.Dir)
	if legacyErr != nil {
		problems = append(problems, fmt.Errorf("bootstrapConfigDir: %w", legacyErr))
	}
	configStartup = configStartupInfo{source: res.Source, cwd: cwd, problems: problems, legacyFrom: cwd, legacy: legacy}
}

// reportConfigDirStartup logs where the config files and the log file are and tells the user (one systray notice, the
// details are in the log) if something about that needs their attention. Main thread, needs the tray.
func reportConfigDirStartup() {
	logf("config directory: %q, from %s; settings: %q, window rules: %q, window state: %q",
		configDir, configStartup.source, settingsFilePath, windowRulesFilePath, windowStateFilePath)
	logPath, logWarning := currentLogFilePath()
	logf("log file: %q", logPath)
	if logWarning != "" {
		logf("log file: %s", logWarning)
	}
	for _, p := range configStartup.problems {
		logf("config directory: %v", p)
	}

	var notices []string
	if len(configStartup.problems) > 0 {
		notices = append(notices, "A requested config directory couldn't be used (see the log).")
	}
	if len(configStartup.legacy) > 0 {
		logf("config directory: %s found in the working directory %q but not in the config directory %q: they are NOT used; copy them there to keep their content, or start with -%s %s",
			strings.Join(configStartup.legacy, ", "), configStartup.legacyFrom, configDir, cfgDirFlagName, cfgDirCwdKeyword)
		notices = append(notices, "Config files found in the working directory but not in the config directory are NOT used (see the log).")
	}
	if len(notices) > 0 {
		// Its return value only says whether the balloon was shown (it is rate-limited), everything is in the log anyway.
		showTrayInfo(selfName, truncateRunes(strings.Join(notices, " "), configNoticeMaxRunes))
	}
}

/* ---------------- The log file ---------------- */

// defaultLogFilePath is the log file of last resort: in the config directory.
func defaultLogFilePath() string { return filepath.Join(configDir, defaultLogFileName) }

// resolveLogFilePath picks the log file path: envLogFile (the winbollocks_log_file environment variable) if set, else
// logDir (the logDir setting) if set, else the config directory. A relative envLogFile is relative to cwd (like
// run.bat, which clears that very file, treats it), a relative logDir to cfgDir. An envLogFile that names a directory
// (trailing separator, or an existing one) gets the default file name inside it. These values come from this
// process's own environment/settings file, never from the network, so they are trusted (traversal like "..\" is
// fine); what is refused is a path whose file name isn't usable, then warning says so and the default is used.
func resolveLogFilePath(envLogFile, logDir, cfgDir, cwd string) (path, warning string) {
	envLogFile = strings.TrimSpace(envLogFile)
	logDir = strings.TrimSpace(logDir)
	// Fallback just in case it's run directly without the .bat
	defaultPath := filepath.Join(cfgDir, defaultLogFileName)

	var wanted, raw, from string
	switch {
	case envLogFile != "":
		raw, from = envLogFile, "the "+selfName+"_log_file environment variable"
		dirLike := endsWithPathSeparator(envLogFile)
		abs, ok := absoluteAgainst(cwd, envLogFile)
		switch {
		case ok:
			wanted = abs
		case cwd == "" && filepath.VolumeName(envLogFile) == "":
			wanted = filepath.Clean(envLogFile) // the working directory is unknown: leave a relative path to the OS
		default:
			return defaultPath, fmt.Sprintf("Bad log file path %q from %s, using the default %q instead", raw, from, defaultPath)
		}
		if !dirLike {
			if fi, err := os.Stat(wanted); err == nil && fi.IsDir() { //nolint:gosec // G703: wanted comes from this process's own environment (winbollocks_log_file), never from network input
				dirLike = true
			}
		}
		if dirLike {
			wanted = filepath.Join(wanted, defaultLogFileName)
		}
	case logDir != "":
		raw, from = logDir, "the "+logDirSettingName+" setting"
		abs, ok := absoluteAgainst(cfgDir, logDir)
		switch {
		case ok:
			wanted = filepath.Join(abs, defaultLogFileName)
		case cfgDir == "" && filepath.VolumeName(logDir) == "":
			wanted = filepath.Join(filepath.Clean(logDir), defaultLogFileName)
		default:
			return defaultPath, fmt.Sprintf("Bad log file path %q from %s, using the default %q instead", raw, from, defaultPath)
		}
	default:
		return defaultPath, ""
	}

	wanted = filepath.Clean(wanted)
	base := filepath.Base(wanted)
	if strings.ContainsRune(wanted, 0) || base == "" || base == "." || base == string(filepath.Separator) || wincoe.IsWindowsReservedFileName(base) {
		return defaultPath, fmt.Sprintf("Bad log file path %q from %s, using the default %q instead", raw, from, defaultPath)
	}
	return wanted, ""
}

// currentLogFilePath is resolveLogFilePath for this process: where the log file is (or would be created), and a
// warning if what was asked for couldn't be used.
func currentLogFilePath() (path, warning string) {
	envLogFile := os.Getenv(selfName + "_log_file") // aka "winbollocks_log_file" env. var. which depends on readcfg.env 's key value being this! and readcfg.bat reading it and run.bat the top caller thus using it(the env. var.!)
	return resolveLogFilePath(envLogFile, logDirSetting.Load(), configDir, configStartup.cwd)
}

// ensureLogDir creates the directory of the log file at path if it doesn't exist yet.
func ensureLogDir(path string) error {
	dir := filepath.Dir(path)
	if dir == "" || dir == "." {
		return nil
	}
	fi, err := os.Stat(dir)
	if err == nil {
		if fi.IsDir() {
			return nil
		}
		return fmt.Errorf("ensureLogDir: %q exists but is not a directory: %w", dir, errLogDirBad)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("ensureLogDir: %q: %w", dir, err)
	}
	if mkErr := os.MkdirAll(dir, logDirPerm); mkErr != nil {
		return fmt.Errorf("ensureLogDir: creating %q: %w", dir, mkErr)
	}
	return nil
}
