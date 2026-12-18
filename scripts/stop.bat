@echo off
chcp 65001 >nul
rem ==========================================================
rem  产品停止脚本（Windows）
rem  优雅停止进程控制器及其管理的所有进程；
rem  超时未退出时可执行: stop.bat --force
rem ==========================================================
cd /d "%~dp0"

set "PROCCTL=%~dp0procctl.exe"
if not exist "%PROCCTL%" (
    where procctl.exe >nul 2>nul
    if errorlevel 1 (
        echo 错误：未找到 procctl.exe，请放到产品根目录或加入 PATH
        exit /b 1
    )
    set "PROCCTL=procctl.exe"
)

"%PROCCTL%" stop %*
exit /b %errorlevel%