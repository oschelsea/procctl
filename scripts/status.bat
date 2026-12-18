@echo off
chcp 65001 >nul
rem 产品状态查询脚本（Windows）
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

"%PROCCTL%" status %*
exit /b %errorlevel%