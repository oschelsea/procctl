@echo off
chcp 65001 >nul
rem 产品重启脚本（Windows）：先优雅停止再启动
cd /d "%~dp0" || goto :no_directory

set "PROCCTL=%~dp0procctl.exe"
if exist "%PROCCTL%" goto :run
where procctl.exe >nul 2>nul || goto :no_program
set "PROCCTL=procctl.exe"

:run
"%PROCCTL%" restart %*
exit /b %errorlevel%

:no_directory
echo 错误：无法切换到脚本所在目录 "%~dp0"（不支持从网络路径运行，请先映射为盘符）>&2
exit /b 1

:no_program
echo 错误：未找到 procctl.exe，请放到产品根目录或加入 PATH>&2
exit /b 1
