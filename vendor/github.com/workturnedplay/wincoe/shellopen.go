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

package wincoe

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// SW_SHOWNORMAL activates and displays a window in its original size and position.
const SW_SHOWNORMAL = 1

// shellExecuteMaxErrorCode: ShellExecuteW returns an HINSTANCE that is only a success if it is greater than this;
// anything at or below it is an error code (a Win32 error code or one of the SE_ERR_* values).
const shellExecuteMaxErrorCode = 32

var (
	// ErrEmptyPath is wrapped by OpenFolderInExplorer's error for a blank path.
	ErrEmptyPath = errors.New("empty path")

	// ErrNotADirectory is wrapped by OpenFolderInExplorer's error for a path that exists but isn't a directory.
	ErrNotADirectory = errors.New("not a directory")
)

// checkShellExecute is ShellExecuteW's WinCheckFunc: failure is r1 <= shellExecuteMaxErrorCode.
func checkShellExecute(r1 uintptr, _ error) bool { return r1 <= shellExecuteMaxErrorCode }

var procShellExecuteW = NewBoundProc6(Shell32, "ShellExecuteW", checkShellExecute)

// OpenFolderInExplorer opens dir (made absolute first) in a File Explorer window.
//
// Deliberately only for existing directories: ShellExecute's "open" verb on a FILE runs it (an .exe included),
// and on a missing path it pops up an error dialog of its own, so both are refused here before the shell is
// ever involved (errors wrap os.ErrNotExist and ErrNotADirectory respectively).
//
// The os.Stat can block for a while on a dead network path, so don't call this from a latency-sensitive thread
// for a path that may be remote. COM isn't initialized by this function: that is fine for plain folders, which
// is all it opens.
func OpenFolderInExplorer(dir string) error {
	if strings.TrimSpace(dir) == "" {
		return fmt.Errorf("OpenFolderInExplorer: %w", ErrEmptyPath)
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return fmt.Errorf("OpenFolderInExplorer: making %q absolute: %w", dir, err)
	}
	fi, err := os.Stat(abs)
	if err != nil {
		return fmt.Errorf("OpenFolderInExplorer: %q: %w", abs, err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("OpenFolderInExplorer: %q: %w", abs, ErrNotADirectory)
	}
	verbPtr, err := windows.UTF16PtrFromString("open")
	if err != nil {
		return fmt.Errorf("OpenFolderInExplorer: converting the verb to UTF-16: %w", err)
	}
	pathPtr, err := windows.UTF16PtrFromString(abs)
	if err != nil {
		return fmt.Errorf("OpenFolderInExplorer: converting %q to UTF-16: %w", abs, err)
	}
	// hwnd=0 (no owner), no parameters, no working directory.
	res := procShellExecuteW.Call(
		0,
		uintptr(unsafe.Pointer(verbPtr)),
		uintptr(unsafe.Pointer(pathPtr)),
		0,
		0,
		SW_SHOWNORMAL,
	)
	// The error code of a failed ShellExecuteW is in r1, GetLastError() may be stale, see errnoInR1Result.
	res = errnoInR1Result("ShellExecuteW", res)
	if res.Failed() {
		return fmt.Errorf("OpenFolderInExplorer: opening %q failed: %w", abs, res.Err)
	}
	return nil
}