@echo off
rem FarDesk target-side preparation. Run ONCE as administrator on the controlled PC.
rem It only changes two Windows policy values; no password is created or changed.
setlocal
title FarDesk - one-time target preparation

net session >nul 2>&1
if not "%errorlevel%"=="0" (
  echo [!] Administrator privileges are required.
  echo     Right-click this file and choose "Run as administrator".
  pause
  exit /b 1
)

echo [1/2] Allow blank-password network logon ...
reg add "HKLM\SYSTEM\CurrentControlSet\Control\Lsa" /v LimitBlankPasswordUse /t REG_DWORD /d 0 /f >nul
if errorlevel 1 (
  echo [!] Failed to write HKLM\SYSTEM\CurrentControlSet\Control\Lsa
  pause
  exit /b 1
)

echo [2/2] Allow remote admin share access ...
reg add "HKLM\SOFTWARE\Microsoft\Windows\CurrentVersion\Policies\System" /v LocalAccountTokenFilterPolicy /t REG_DWORD /d 1 /f >nul
if errorlevel 1 (
  echo [!] Failed to write HKLM\SOFTWARE\Microsoft\Windows\CurrentVersion\Policies\System
  pause
  exit /b 1
)

echo.
echo Done. No reboot is required.
echo Return to the FarDesk viewer and click Connect; deployment is now automatic.
echo.
net localgroup administrators | find /i "%USERNAME%" >nul
if errorlevel 1 (
  echo [!] Warning: %USERNAME% is not in the Administrators group.
  echo     FarDesk needs an administrator account on this PC.
  echo.
)
echo To revert later:
echo   reg add "HKLM\SYSTEM\CurrentControlSet\Control\Lsa" /v LimitBlankPasswordUse /t REG_DWORD /d 1 /f
echo   reg add "HKLM\SOFTWARE\Microsoft\Windows\CurrentVersion\Policies\System" /v LocalAccountTokenFilterPolicy /t REG_DWORD /d 0 /f
echo.
pause
exit /b 0
