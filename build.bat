@echo off
setlocal
cd /d "%~dp0"

rem ========== Stage 1: single toolchain ==========
rem Go 1.20.14 is the last official Go release supporting Windows 7.
rem The main line supports TCP and QUIC (quic-go v0.40.x supports Go 1.20).
rem Default transport is TCP; Win7 / UDP-blocked networks stay on TCP.
rem Products: dist\FarDesk.exe (amd64) / dist\FarDesk-x86.exe (386)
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
rem Remove stale products from earlier layouts.
if exist "dist\fardesk-viewer-*.exe" del /q "dist\fardesk-viewer-*.exe"
if exist "dist\fardesk-agent-*.exe" del /q "dist\fardesk-agent-*.exe"

rem ========== Stage 1: build agents into the embed directory ==========
rem dist only ships FarDesk.exe; both architectures of the agent live here
rem and get compiled into the viewer by go:embed.
if not exist "internal\deploy\agentbin" mkdir "internal\deploy\agentbin"
for %%A in (amd64 386) do (
  echo === agent windows/%%A ===
  set GOARCH=%%A
  "%GO%" build -trimpath -ldflags "-s -w -H=windowsgui" -o "internal\deploy\agentbin\fardesk-agent-%%A.exe" .\cmd\agent
  if errorlevel 1 exit /b 1
)

rem ========== Stage 2: build the master console (single exe) ==========
echo === FarDesk.exe windows/amd64 ===
set GOARCH=amd64
"%GO%" build -trimpath -ldflags "-s -w -H=windowsgui" -o "dist\FarDesk.exe" .\cmd\viewer
if errorlevel 1 exit /b 1

echo === FarDesk-x86.exe windows/386 ===
set GOARCH=386
"%GO%" build -trimpath -ldflags "-s -w -H=windowsgui" -o "dist\FarDesk-x86.exe" .\cmd\viewer
if errorlevel 1 exit /b 1

echo.
echo Build OK:
dir /b dist
endlocal
