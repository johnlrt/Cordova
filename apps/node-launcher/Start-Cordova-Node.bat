@echo off
setlocal
chcp 65001 >nul 2>&1
title Cordova GPU Node Launcher (PC #2 - RTX 3050)

powershell.exe -NoProfile -ExecutionPolicy Bypass -File "%~dp0node-launcher.ps1" %*
set "EXIT_CODE=%ERRORLEVEL%"

if %EXIT_CODE% NEQ 0 (
    echo.
    echo [ERROR] Node launcher exited with code %EXIT_CODE%.
    pause
)
exit /b %EXIT_CODE%
