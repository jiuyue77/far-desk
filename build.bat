@echo off
setlocal
cd /d "%~dp0"

rem ========== Stage 1: single toolchain ==========
rem Go 1.20.14 is the last official Go release supporting Windows 7.
rem The main line is TCP-only (Go 1.20 UDP read path breaks QUIC on Windows).
rem Products: fardesk-viewer-{amd64,386}.exe + fardesk-agent-{amd64,386}.exe
rem Override the toolchain path with FARDESK_GO_LEGACY.

set "GO=%FARDESK_GO_LEGACY%"
if not defined GO if exist "D:\dev_env\Go\go1.20.14\bin\go.exe" set "GO=D:\dev_env\Go\go1.20.14\bin\go.exe"
if not defined GO (
  where go >nul 2>nul
  if not errorlevel 1 set "GO=go"
)
if not defined GO (
  echo [ERROR] Go 1.20.x toolchain not found. Install it or set FARDESK_GO_LEGACY.
  exit /b 1
)

set CGO_ENABLED=0
set GOOS=windows
if not defined GOPROXY set GOPROXY=https://goproxy.cn,direct

if not exist dist mkdir dist
if exist "dist\fardesk-agent-win7-*.exe" del /q "dist\fardesk-agent-win7-*.exe"

for %%A in (amd64 386) do (
  echo === agent windows/%%A ===
  set GOARCH=%%A
  "%GO%" build -trimpath -ldflags "-s -w -H=windowsgui" -o "dist\fardesk-agent-%%A.exe" .\cmd\agent
  if errorlevel 1 exit /b 1
)

rem ========== Stage 2: embed agents into viewer ==========
rem The viewer carries both agents so it stays a single distributable exe.
if not exist "internal\deploy\agentbin" mkdir "internal\deploy\agentbin"
for %%A in (amd64 386) do (
  copy /y "dist\fardesk-agent-%%A.exe" "internal\deploy\agentbin\fardesk-agent-%%A.exe" >nul
  if errorlevel 1 exit /b 1
)

for %%A in (amd64 386) do (
  echo === viewer windows/%%A ===
  set GOARCH=%%A
  "%GO%" build -trimpath -ldflags "-s -w -H=windowsgui" -o "dist\fardesk-viewer-%%A.exe" .\cmd\viewer
  if errorlevel 1 exit /b 1
)

echo.
echo Build OK:
dir /b dist
endlocal
