@echo off
rem Double-click to install prerequisites, build, test and start NVR Viewer.
powershell -NoProfile -ExecutionPolicy Bypass -File "%~dp0build\windows\setup.ps1" %*
pause
