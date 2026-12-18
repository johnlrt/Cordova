@echo off
setlocal
set "ROOT=%~dp0.."
set "NODE_EXE="

if defined CORDOVA_NODE_BIN (
  if exist "%CORDOVA_NODE_BIN%" (
    set "NODE_EXE=%CORDOVA_NODE_BIN%"
  )
)
if "%NODE_EXE%"=="" (
  if exist "%~dp0cordova-node.exe" (
    set "NODE_EXE=%~dp0cordova-node.exe"
  ) else if exist "%ROOT%\release\node\cordova-node.exe" (
    set "NODE_EXE=%ROOT%\release\node\cordova-node.exe"
  ) else if exist "%ROOT%\node\target\release\cordova-node.exe" (
    set "NODE_EXE=%ROOT%\node\target\release\cordova-node.exe"
  )
)

if "%NODE_EXE%"=="" (
  echo [ERROR] cordova-node.exe not found in fixed locations or CORDOVA_NODE_BIN.
  echo Build it with: cargo build --release --locked -p cordova-node
  pause
  exit /b 1
)

echo Starting %NODE_EXE% ...
"%NODE_EXE%" %*
if %ERRORLEVEL% NEQ 0 (
  echo.
  echo [ERROR] cordova-node.exe exited with code %ERRORLEVEL%.
  pause
  exit /b %ERRORLEVEL%
)
