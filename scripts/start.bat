@echo off
chcp 65001 >nul
rem ==========================================================
rem  产品启动脚本（Windows）
rem  用法：将本脚本放在产品根目录（与 processes.yml 同级），
rem       双击或命令行执行 start.bat
rem ==========================================================
cd /d "%~dp0" || goto :no_directory

set "PROCCTL=%~dp0procctl.exe"
if exist "%PROCCTL%" goto :run
where procctl.exe >nul 2>nul || goto :no_program
set "PROCCTL=procctl.exe"

:run
"%PROCCTL%" start %*
exit /b %errorlevel%

:no_directory
echo 错误：无法切换到脚本所在目录 "%~dp0"（不支持从网络路径运行，请先映射为盘符）>&2
exit /b 1

:no_program
echo 错误：未找到 procctl.exe，请放到产品根目录或加入 PATH>&2
exit /b 1
