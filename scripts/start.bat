@echo off
chcp 65001 >nul
rem ==========================================================
rem  产品启动脚本（Windows）
rem  用法：将本脚本放在产品根目录（与 processes.yml 同级），
rem       双击或命令行执行 start.bat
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

"%PROCCTL%" start %*
exit /b %errorlevel%