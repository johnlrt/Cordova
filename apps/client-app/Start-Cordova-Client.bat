@echo off
setlocal
chcp 65001 >nul 2>&1
title Cordova Client App (PC #3)

powershell.exe -NoProfile -ExecutionPolicy Bypass -File "%~dp0client-launcher.ps1" %*
set "EXIT_CODE=%ERRORLEVEL%"

if %EXIT_CODE% NEQ 0 (
    echo.
    echo [ERROR] Client launcher exited with code %EXIT_CODE%.
    pause
)
exit /b %EXIT_CODE%
