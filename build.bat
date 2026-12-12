@echo off
setlocal
cd /d "%~dp0"

rem ========== Stage 1: single toolchain ==========
rem Go 1.20.14 is the last official Go release supporting Windows 7.
rem The main line supports TCP and QUIC (quic-go v0.40.x supports Go 1.20).
rem Default transport is TCP; Win7 / UDP-blocked networks stay on TCP.
rem Products: dist\FarDesk.exe (amd64) / dist\FarDesk-x86.exe (386)
rem Both products are Authenticode-signed with the current user's CN=FarDesk
rem code-signing certificate. The 32-bit exe is signed before it is embedded
rem into the 64-bit build, so the embedded copy is signed as well.
rem The same exe is both the master console and the controlled side: it runs
rem as the agent when started with deployment arguments or with an embedded
rem session config, and opens the master UI otherwise.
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

rem Build stamp: written into the exe and reported in the session handshake so
rem the controller log shows which build the target is actually running.
set "STAMP="
for /f %%i in ('powershell -NoProfile -Command "Get-Date -Format yyMMdd-HHmm"') do set "STAMP=%%i"
if not defined STAMP set "STAMP=dev"
set "LDFLAGS=-s -w -H=windowsgui -X fardesk/internal/build.Stamp=%STAMP%"

if not exist dist mkdir dist
rem Remove stale products from earlier layouts.
if exist "dist\fardesk-viewer-*.exe" del /q "dist\fardesk-viewer-*.exe"
if exist "dist\fardesk-agent-*.exe" del /q "dist\fardesk-agent-*.exe"

if not exist "internal\deploy\agentbin" mkdir "internal\deploy\agentbin"
rem Only ship the counterpart architecture; clean stale embeds first so the
rem 32-bit build below does not embed its own previous build.
if exist "internal\deploy\agentbin\*.exe" del /q "internal\deploy\agentbin\*.exe"

rem ========== Stage 2: build the 32-bit program first ==========
rem It stays slim (no embedded counterpart) and is then embedded into the
rem 64-bit build, so a 64-bit master can push to 32-bit targets.
echo === FarDesk-x86.exe windows/386 ===
set GOARCH=386
"%GO%" build -trimpath -ldflags "%LDFLAGS%" -o "dist\FarDesk-x86.exe" .\cmd\viewer
if errorlevel 1 exit /b 1
rem Sign before embedding: the 64-bit exe carries these exact bytes for download.
call :sign "dist\FarDesk-x86.exe"
if errorlevel 1 exit /b 1
copy /y "dist\FarDesk-x86.exe" "internal\deploy\agentbin\FarDesk-x86.exe" >nul
if errorlevel 1 exit /b 1

rem ========== Stage 3: build the 64-bit master (embeds the 32-bit build) ==========
echo === FarDesk.exe windows/amd64 ===
set GOARCH=amd64
"%GO%" build -trimpath -ldflags "%LDFLAGS%" -o "dist\FarDesk.exe" .\cmd\viewer
if errorlevel 1 exit /b 1
call :sign "dist\FarDesk.exe"
if errorlevel 1 exit /b 1

echo.
echo Build OK:
dir /b dist
endlocal
exit /b 0

rem ========== Sign one exe with the CN=FarDesk code-signing certificate ==========
rem The certificate lives in Cert:\CurrentUser\My; no key material or password is
rem stored in this repository. A self-signed certificate reports an untrusted
rem root on other machines, so only check that a signer certificate was attached.
:sign
powershell -NoProfile -ExecutionPolicy Bypass -Command "$ErrorActionPreference='Stop'; $p=(Resolve-Path '%~1').Path; $c=Get-ChildItem Cert:\CurrentUser\My -CodeSigningCert | Where-Object { $_.Subject -eq 'CN=FarDesk' } | Select-Object -First 1; if (-not $c) { Write-Host 'ERROR: code-signing certificate CN=FarDesk not found in Cert:\CurrentUser\My'; exit 1 }; try { $s=Set-AuthenticodeSignature -FilePath $p -Certificate $c -HashAlgorithm SHA256 -TimestampServer 'http://timestamp.digicert.com' } catch { Write-Host ('ERROR: sign failed: ' + $_.Exception.Message); exit 1 }; if (-not $s.SignerCertificate) { Write-Host ('ERROR: sign failed: ' + $s.Status + ' ' + $s.StatusMessage); exit 1 }; Write-Host ('signed: ' + $p)"
if errorlevel 1 exit /b 1
exit /b 0
