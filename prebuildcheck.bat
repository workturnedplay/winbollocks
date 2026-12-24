@echo off
rem 1. Prevent the current working directory from taking precedence over PATH, doesn't work with eg. "start go.exe"
set "NoDefaultCurrentDirectoryInExePath=1"

::if running as admin must get back to current dir:
:: 1. Change directory and store path BEFORE enabling delayed expansion.
::    While delayed expansion is disabled, '!' is treated as a literal character.
setlocal disabledelayedexpansion
:: ^ needed if called by a 'call me.bat' command where it's already enabled in parent!
cd /d "%~dp0"
set "SCRIPT_DIR=%~dp0"

:: 2. Enable delayed expansion for script logic
setlocal enabledelayedexpansion

:: 3. Test: Use !SCRIPT_DIR! (safe), do NOT use %SCRIPT_DIR% or %~dp0 (unsafe)
rem echo Current DIR: "!SCRIPT_DIR!"


rem I put custom Go in PATH
set "goexe=go.exe"
rem set "goexe=D:\custom-go\go\bin\go.exe"

if not exist "rsrc_windows_amd64.syso" (
  echo [^^!] WARNING: rsrc_windows_amd64.syso is missing: run regen_syso.bat first, else the .exe has no icon and no manifest ^(see README^)
)
if NOT "%1" == "silent" (
  echo Using GO exe as: %goexe%
  "%goexe%" version
  set | findstr GO
)
rem shouldn't see anything other than GOPATH being set, if GOROOT is set then we've a problem for gcc might use it?! unsure


REM REM 0. Capture Workspace State
REM REM Run this BEFORE you 'set GOWORK=off' if you want to know the original state
REM set "WS_PATH="
REM for /f "tokens=*" %%w in ('go env GOWORK') do set "WS_PATH=%%w"

REM rem If WS_PATH is "off" or empty, we aren't in a workspace.
REM rem Otherwise, WS_PATH contains the full path to your go.work file.
REM if NOT "!WS_PATH!"=="off" if NOT "!WS_PATH!"=="" (
    REM set "HAS_WORKSPACE=1"
    REM if NOT "%1" == "silent" (
      REM rem Extract the directory from the full file path
      REM echo Detected Workspace: !WS_PATH!
    REM )
REM ) else (
    REM set "HAS_WORKSPACE=0"
REM )

REM if "!HAS_WORKSPACE!"=="1" (
  REM set "MOD_FLAG="
  REM if NOT "%1" == "silent" (
    REM echo Running unvendored due to workspace
  REM )
REM ) else (
  REM rem Use vendor ONLY if we are NOT in a workspace
  REM set "MOD_FLAG=-mod=vendor"
  REM if NOT "%1" == "silent" (
    REM echo Running vendored due to lack of workspace
    REM rem This is the long-form flag the linter actually understands
  REM )
  REM set "LINT_MOD_FLAG=--modules-download-mode=vendor"
REM )

if NOT "%1" == "silent" (
  echo Running vendored
)
set "MOD_FLAG=-mod=vendor"
set "LINT_MOD_FLAG=--modules-download-mode=vendor"

echo Running go vet...
:: ./... means “Walk the directory tree from here, find every Go package, and apply vet to each.”
:: 'go vet' does:
:: Full static analysis of the package
:: Including unreachable code
:: Including dead branches
:: Including code not exercised by tests
::go vet -mod=vendor ./...
"%goexe%" vet !MOD_FLAG! -unsafeptr=true
if errorlevel 1 goto :fail

echo Running go vet for shadowing ...
set "shade=%USERPROFILE%\go\bin\shadow.exe"
:: Check if shadow.exe exists, if not, install it
if not exist "%shade%" (
    echo [^^!] shadow.exe not found. Installing via go install...
    "%goexe%" install golang.org/x/tools/go/analysis/passes/shadow/cmd/shadow@latest
    
    :: Double check if installation actually succeeded
    if not exist "%shade%" (
        echo [ERROR] Failed to install shadow analyzer. Check your internet/DNS.
        exit /b 1
    )
)
"%goexe%"  vet !MOD_FLAG! -vettool="%shade%" ./...
if errorlevel 1 goto :fail

echo Running go vet on everything...
"%goexe%" vet !MOD_FLAG! -unsafeptr=true ./...
if errorlevel 1 goto :fail

set "lintexe=%USERPROFILE%\go\bin\golangci-lint.exe"
rem :: Check if golangci-lint.exe exists, if not, install it
if not exist "%lintexe%" (
    echo [^^!] golangci-lint.exe not found. Installing via go install...
    "%goexe%" install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@latest
    
    :: Double check if installation actually succeeded
    if not exist "%lintexe%" (
        echo [ERROR] Failed to install golangci-lint. Check your internet/DNS.
        exit /b 1
    )
)
echo Checking if lint file .golangci.yml is valid
rem Only v1.68+ requires internet now: "Failed executing command with error: [..\.golangci.yml] validate: compile schema: failing loading "https://golangci-lint.run/jsonschema/golangci.v1.64.jsonschema.json": Get "https://golangci-lint.run/jsonschema/golangci.v1.64.jsonschema.json": dial tcp: lookup golangci-lint.run: no such host"
rem but this is supposed to be v2 so like: golangci-lint has version 2.12.3-0.20260726112511-6b2ddf922476
"%lintexe%" --color always config verify
if errorlevel 1 goto :fail

echo Running %lintexe% run !LINT_MOD_FLAG! ./...
"%lintexe%" --color always run !LINT_MOD_FLAG! ./...
if errorlevel 1 goto :fail


echo Check succeeded ^^!
if NOT "%1" == "silent" pause
goto :eof

:fail
echo.
echo *** CHECK FAILED ***
if NOT "%1" == "silent" pause
exit /b 1

