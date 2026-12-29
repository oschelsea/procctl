<#
procctl Windows 服务的一次性真实验证脚本，需要管理员权限。

它会用当前源码构建 procctl，在 C:\Windows\Temp\procctl-verify-<随机> 下建立临时产品目录，
登记一个临时的 Windows 服务，依次检查：
  1. 在中文目录下安装并启动服务，受管 HTTP 程序可访问且健康检查通过
  2. 强行结束控制器后，系统自动重新拉起服务
  3. 从另一个同名目录执行 uninstall 会被拒绝，原服务不受影响
  4. 停止并卸载服务，不残留服务和进程

无论成功、失败还是按 Ctrl+C，结束前都会删除临时服务、临时进程和临时目录。
如果窗口被直接关掉而来不及清理，重新运行一次即可：开始时会先清掉上次的残留。
只处理登记命令或程序路径位于上述临时目录内的服务和进程，不会碰其他服务和进程。

结果同时写入 <项目>\logs\verify-windows-service.log。
退出码：0 全部通过；1 有检查失败或清理不完整；2 条件不满足，未做任何改动。
#>
$ErrorActionPreference = 'Stop'

$repo = Split-Path -Parent $PSScriptRoot
$resultFile = Join-Path $repo 'logs\verify-windows-service.log'
$tempParent = Join-Path $env:SystemRoot 'Temp'
$rootPattern = '^' + [regex]::Escape($tempParent) + '\\procctl-verify-[0-9a-f]{8}$'
$scExe = Join-Path $env:SystemRoot 'System32\sc.exe'
$productName = '验证产品'
$transcript = New-Object 'System.Collections.Generic.List[string]'

# ---- 输出 ----

function Write-Line([string]$Text = '', [string]$Color = 'Gray') {
    $transcript.Add($Text)
    Write-Host $Text -ForegroundColor $Color
}

function Save-Result {
    try {
        [void][IO.Directory]::CreateDirectory((Split-Path -Parent $resultFile))
        [IO.File]::WriteAllLines($resultFile, $transcript, (New-Object Text.UTF8Encoding $true))
        Write-Host "结果已写入 $resultFile"
    } catch {
        Write-Host "结果文件写入失败: $($_.Exception.Message)" -ForegroundColor Yellow
    }
}

# ---- 通用 ----

function Test-Administrator {
    $identity = [Security.Principal.WindowsIdentity]::GetCurrent()
    (New-Object Security.Principal.WindowsPrincipal $identity).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
}

# 在限定时间内反复执行条件，返回它是否成立。
function Test-Eventually([int]$WaitSeconds, [scriptblock]$WaitCondition) {
    $waitClock = [Diagnostics.Stopwatch]::StartNew()
    while ($true) {
        if (& $WaitCondition) { return $true }
        if ($waitClock.Elapsed.TotalSeconds -ge $WaitSeconds) { return $false }
        Start-Sleep -Milliseconds 300
    }
}

function Assert-That([bool]$Condition, [string]$Message) {
    if (-not $Condition) { throw $Message }
}

# 运行命令并取回退出码与输出。procctl 输出固定为 UTF-8，与控制台代码页无关。
function Invoke-Tool([string]$File, [string]$Arguments, [string]$Directory, [int]$TimeoutSeconds = 60) {
    $info = New-Object Diagnostics.ProcessStartInfo $File, $Arguments
    $info.WorkingDirectory = $Directory
    $info.UseShellExecute = $false
    $info.CreateNoWindow = $true
    $info.RedirectStandardOutput = $true
    $info.RedirectStandardError = $true
    $info.StandardOutputEncoding = [Text.Encoding]::UTF8
    $info.StandardErrorEncoding = [Text.Encoding]::UTF8
    $process = [Diagnostics.Process]::Start($info)
    $stdout = $process.StandardOutput.ReadToEndAsync()
    $stderr = $process.StandardError.ReadToEndAsync()
    if (-not $process.WaitForExit($TimeoutSeconds * 1000)) {
        $process.Kill()
        throw "命令超过 $TimeoutSeconds 秒没有结束: $File $Arguments"
    }
    [pscustomobject]@{ Code = $process.ExitCode; Output = ($stdout.Result + $stderr.Result).Trim() }
}

# 控制器会以改名方式替换这些文件，读取时不能阻止它。
function Read-SharedText([string]$Path) {
    $share = [IO.FileShare]::ReadWrite -bor [IO.FileShare]::Delete
    $stream = New-Object IO.FileStream $Path, ([IO.FileMode]::Open), ([IO.FileAccess]::Read), $share
    try {
        (New-Object IO.StreamReader $stream, ([Text.Encoding]::UTF8)).ReadToEnd()
    } finally {
        $stream.Dispose()
    }
}

# ---- 服务与进程（只认临时目录内的） ----

function Get-OwnServices([string]$Root) {
    Get-CimInstance Win32_Service |
        Where-Object { $_.PathName -and $_.PathName.IndexOf("$Root\", [StringComparison]::OrdinalIgnoreCase) -ge 0 } |
        Select-Object Name, State, StartMode, ProcessId, PathName
}

function Get-OwnProcesses([string]$Root) {
    Get-CimInstance Win32_Process |
        Where-Object { $_.ExecutablePath -and $_.ExecutablePath.StartsWith("$Root\", [StringComparison]::OrdinalIgnoreCase) } |
        Select-Object ProcessId, Name, ExecutablePath
}

function Start-OwnService([string]$Name) {
    $result = Invoke-Tool $scExe "start $Name" $env:SystemRoot
    Assert-That ($result.Code -eq 0) "启动服务 $Name 失败（sc 退出码 $($result.Code)）"
}

function Stop-OwnService([string]$Name) {
    (Invoke-Tool $scExe "stop $Name" $env:SystemRoot).Code
}

function Remove-OwnService([string]$Name) {
    (Invoke-Tool $scExe "delete $Name" $env:SystemRoot).Code
}

function Stop-OwnProcess([int]$ProcessId) {
    [void](Invoke-Tool (Join-Path $env:SystemRoot 'System32\taskkill.exe') "/F /PID $ProcessId" $env:SystemRoot)
}

function Invoke-Procctl([string]$Directory, [string]$Arguments) {
    Invoke-Tool (Join-Path $Directory 'procctl.exe') $Arguments $Directory
}

# 服务以系统账户运行，临时目录只允许系统与管理员访问，避免其他用户替换其中的程序。
function Protect-Root([string]$Root) {
    $icacls = Join-Path $env:SystemRoot 'System32\icacls.exe'
    $result = Invoke-Tool $icacls "`"$Root`" /inheritance:r /grant *S-1-5-18:(OI)(CI)F *S-1-5-32-544:(OI)(CI)F" $env:SystemRoot
    Assert-That ($result.Code -eq 0) "设置临时目录权限失败（icacls 退出码 $($result.Code)）"
}

# 删除 Root 对应的临时服务、进程和目录，返回没能清理掉的内容。
function Clear-Environment([string]$Root) {
    if ($Root -notmatch $rootPattern) { throw "拒绝清理非本脚本创建的目录: $Root" }
    foreach ($service in @(Get-OwnServices $Root)) {
        # 先正常停止，让控制器自己关闭受管进程；再删除登记，之后系统就不会再把它拉起来。
        if ($service.State -ne 'Stopped') {
            [void](Stop-OwnService $service.Name)
            [void](Test-Eventually 40 { -not (Get-OwnServices $Root | Where-Object { $_.State -ne 'Stopped' }) })
        }
        [void](Remove-OwnService $service.Name)
    }
    [void](Test-Eventually 30 {
        foreach ($item in @(Get-OwnProcesses $Root)) { Stop-OwnProcess $item.ProcessId }
        -not (Get-OwnProcesses $Root) -and -not (Get-OwnServices $Root)
    })
    [void](Test-Eventually 10 {
        if (Test-Path -LiteralPath $Root) { Remove-Item -LiteralPath $Root -Recurse -Force -ErrorAction SilentlyContinue }
        -not (Test-Path -LiteralPath $Root)
    })
    foreach ($service in @(Get-OwnServices $Root)) { "服务 $($service.Name)（管理员执行 sc.exe delete $($service.Name)；若提示已标记删除，关闭「服务」窗口即可）" }
    foreach ($item in @(Get-OwnProcesses $Root)) { "进程 $($item.Name) pid=$($item.ProcessId)" }
    if (Test-Path -LiteralPath $Root) { "目录 $Root" }
}

# 找出以前中断的运行留下的临时目录：既看目录，也看仍然登记着的服务。
function Get-LeftoverRoots {
    $roots = @(Get-ChildItem -LiteralPath $tempParent -Directory -Filter 'procctl-verify-*' -ErrorAction SilentlyContinue | ForEach-Object { $_.FullName })
    $inPath = [regex]::Escape($tempParent) + '\\procctl-verify-[0-9a-f]{8}(?=\\)'
    foreach ($service in @(Get-OwnServices $tempParent)) {
        $match = [regex]::Match($service.PathName, $inPath, 'IgnoreCase')
        if ($match.Success) { $roots += $match.Value }
    }
    $roots | Where-Object { $_ -match $rootPattern } | Sort-Object -Unique
}

# ---- 验证用的产品 ----

$appSource = @'
package main

import (
	"fmt"
	"log"
	"net/http"
	"os"
)

func main() {
	http.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "ok") })
	http.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintf(w, "pid=%d", os.Getpid()) })
	log.Printf("listening on %s, pid=%d", os.Args[1], os.Getpid())
	log.Fatal(http.ListenAndServe(os.Args[1], nil))
}
'@

function New-Product([string]$Directory, [string]$Binaries, [int]$Port) {
    [void][IO.Directory]::CreateDirectory($Directory)
    Copy-Item -LiteralPath (Join-Path $Binaries 'procctl.exe'), (Join-Path $Binaries 'httpapp.exe') -Destination $Directory
    $config = @"
version: 2
processes:
  - name: web
    exec: {command: '$Directory\httpapp.exe', args: ['127.0.0.1:$Port']}
    restart: {policy: on-failure, initialDelay: 1s}
    health: {type: http, address: '127.0.0.1:$Port', path: /health, initialDelay: 500ms, interval: 1s, timeout: 2s, failureThreshold: 5}
    output: {redirect: true, stdoutFile: logs/web.log, redirectErrorToStdout: true}
    shutdown: {timeout: 2s}
"@
    [IO.File]::WriteAllText((Join-Path $Directory 'processes.yml'), $config, (New-Object Text.UTF8Encoding $false))
}

function Get-FreePort {
    $listener = New-Object Net.Sockets.TcpListener ([Net.IPAddress]::Loopback), 0
    $listener.Start()
    try { $listener.LocalEndpoint.Port } finally { $listener.Stop() }
}

# 直接访问受管 HTTP 程序，返回它报告的 PID；访问不到时返回 0。
function Get-AppPid([int]$Port) {
    try {
        $request = [Net.WebRequest]::Create("http://127.0.0.1:$Port/")
        $request.Proxy = $null
        $request.Timeout = 2000
        $response = $request.GetResponse()
        try { $body = (New-Object IO.StreamReader $response.GetResponseStream()).ReadToEnd() } finally { $response.Close() }
        if ($body -match '^pid=(\d+)$') { return [int]$Matches[1] }
    } catch { }
    0
}

# 按 procctl 的规则计算目录名对应的服务名：目录名全为中文时是 procctl-product-<摘要前 8 位>。
function Get-ExpectedServiceName([string]$BaseName) {
    $sha = [Security.Cryptography.SHA256]::Create()
    $digest = -join ($sha.ComputeHash([Text.Encoding]::UTF8.GetBytes($BaseName.ToLowerInvariant())) | ForEach-Object { $_.ToString('x2') })
    'procctl-product-' + $digest.Substring(0, 8)
}

# 等待服务、控制器快照、健康检查和实际 HTTP 响应相互一致，返回两个 PID。
# NotServicePid 用于强行结束控制器之后，要求看到的是新的控制器。
function Wait-Healthy([int]$Seconds = 60, [int]$NotServicePid = 0) {
    $clock = [Diagnostics.Stopwatch]::StartNew()
    while ($true) {
        $service = @(Get-OwnServices $ctx.Root)[0]
        $appPid = Get-AppPid $ctx.Port
        $entry = $null
        $controllerPid = 0
        try {
            $status = Read-SharedText (Join-Path $ctx.Product 'data\status.json') | ConvertFrom-Json
            $controllerPid = [int]$status.controllerPid
            $entry = $status.processes | Where-Object { $_.name -eq 'web' }
        } catch { }
        if ($service -and $service.State -eq 'Running' -and $service.ProcessId -ne $NotServicePid -and
            $controllerPid -eq $service.ProcessId -and $entry -and $entry.status -eq 'RUNNING' -and
            $entry.health -eq 'HEALTHY' -and $appPid -gt 0 -and $entry.pid -eq $appPid) {
            return [pscustomobject]@{ ServicePid = [int]$service.ProcessId; AppPid = $appPid }
        }
        if ($clock.Elapsed.TotalSeconds -ge $Seconds) {
            $seen = if ($service) { "服务=$($service.State) pid=$($service.ProcessId)" } else { '服务不存在' }
            $seen += "，快照中的控制器 pid=$controllerPid"
            if ($entry) { $seen += "，web=$($entry.status)/$($entry.health) pid=$($entry.pid) $($entry.lastError)" }
            throw "$Seconds 秒内没有恢复到正常运行：$seen，HTTP 响应 pid=$appPid"
        }
        Start-Sleep -Milliseconds 300
    }
}

# 每项检查都从“服务正常运行”开始，这样前一项失败不会连累后一项。
function Confirm-Running {
    $service = @(Get-OwnServices $ctx.Root)[0]
    Assert-That ([bool]$service) '临时服务已经不存在，无法继续这项检查'
    if ($service.State -eq 'Stopped') { Start-OwnService $service.Name }
    Wait-Healthy
}

# ---- 四项检查 ----

$checks = @(
    @{
        Name = '中文目录下安装并启动服务，HTTP 可访问，健康检查通过'
        Body = {
            $installed = Invoke-Procctl $ctx.Product 'install'
            Assert-That ($installed.Code -eq 0) "install 返回 $($installed.Code)：$($installed.Output)"
            $service = @(Get-OwnServices $ctx.Root)
            Assert-That ($service.Count -eq 1) "install 报告成功，但系统中登记了 $($service.Count) 个对应的服务"
            $expected = Get-ExpectedServiceName $productName
            Assert-That ($service[0].Name -eq $expected) "服务名是 $($service[0].Name)，应为 $expected"
            Assert-That ($service[0].StartMode -eq 'Auto') "启动类型是 $($service[0].StartMode)，应为自动"
            Write-Line "      服务名 $expected，启动类型为自动"
            Start-OwnService $expected
            $running = Wait-Healthy
            $status = Invoke-Procctl $ctx.Product 'status'
            Assert-That ($status.Code -eq 0) "服务运行时 procctl status 返回 $($status.Code)：$($status.Output)"
            Write-Line "      控制器 pid=$($running.ServicePid)，HTTP 程序 pid=$($running.AppPid)，端口 $($ctx.Port)"
        }
    },
    @{
        Name = '强行结束控制器后，系统自动拉起服务'
        Body = {
            $before = Confirm-Running
            $controller = @(Get-OwnProcesses $ctx.Root | Where-Object { $_.ProcessId -eq $before.ServicePid })
            Assert-That ($controller.Count -eq 1 -and $controller[0].Name -eq 'procctl.exe') "pid=$($before.ServicePid) 不是本次的控制器，不予结束"
            $clock = [Diagnostics.Stopwatch]::StartNew()
            Stop-OwnProcess $before.ServicePid
            Assert-That (Test-Eventually 10 { -not (Get-OwnProcesses $ctx.Root | Where-Object { $_.ProcessId -eq $before.ServicePid }) }) '控制器没有被结束'
            $after = Wait-Healthy 90 $before.ServicePid
            Assert-That ($after.AppPid -ne $before.AppPid) "HTTP 程序仍是旧实例 pid=$($before.AppPid)，没有被新控制器接管"
            $apps = @(Get-OwnProcesses $ctx.Root | Where-Object { $_.Name -eq 'httpapp.exe' })
            Assert-That ($apps.Count -eq 1) "恢复后有 $($apps.Count) 个 HTTP 程序实例，应为 1 个"
            Write-Line ("      {0:N1} 秒后恢复：控制器 {1} -> {2}，HTTP 程序 {3} -> {4}" -f $clock.Elapsed.TotalSeconds, $before.ServicePid, $after.ServicePid, $before.AppPid, $after.AppPid)
        }
    },
    @{
        Name = '从另一个同名目录执行 uninstall 被拒绝，原服务不受影响'
        Body = {
            $before = Confirm-Running
            $rejected = Invoke-Procctl $ctx.Twin 'uninstall'
            Assert-That ($rejected.Code -eq 1) "uninstall 返回 $($rejected.Code)，应为 1：$($rejected.Output)"
            Assert-That ($rejected.Output.IndexOf($ctx.Product, [StringComparison]::OrdinalIgnoreCase) -ge 0) "拒绝信息里没有给出服务所属的目录：$($rejected.Output)"
            $after = Wait-Healthy 15
            Assert-That ($after.ServicePid -eq $before.ServicePid -and $after.AppPid -eq $before.AppPid) '原服务或 HTTP 程序被重启过'
            Write-Line "      $($rejected.Output)"
        }
    },
    @{
        Name = '停止并卸载服务，不残留服务和进程'
        Body = {
            [void](Confirm-Running)
            $name = @(Get-OwnServices $ctx.Root)[0].Name
            $code = Stop-OwnService $name
            Assert-That ($code -eq 0) "停止服务失败（sc 退出码 $code）"
            Assert-That (Test-Eventually 60 { @(Get-OwnServices $ctx.Root)[0].State -eq 'Stopped' }) '60 秒内服务没有停止'
            $left = @(Get-OwnProcesses $ctx.Root)
            Assert-That ($left.Count -eq 0) "服务停止后仍有进程：$(($left | ForEach-Object { "$($_.Name) pid=$($_.ProcessId)" }) -join '，')"
            # 首次失败的自动重启间隔是 5 秒，等过这段时间才能确认正常停止没有被当成崩溃。
            Start-Sleep -Seconds 8
            Assert-That (@(Get-OwnServices $ctx.Root)[0].State -eq 'Stopped') '正常停止后服务又被系统拉起'
            $removed = Invoke-Procctl $ctx.Product 'uninstall'
            Assert-That ($removed.Code -eq 0) "uninstall 返回 $($removed.Code)：$($removed.Output)"
            Assert-That (Test-Eventually 10 { -not (Get-OwnServices $ctx.Root) }) "uninstall 报告成功，但服务 $name 仍然存在"
            Assert-That (-not (Get-OwnProcesses $ctx.Root)) '卸载后仍有进程'
            Write-Line "      $($removed.Output)"
        }
    }
)

# 检查失败时把现场记录下来，因为临时目录随后会被删除。
function Write-Diagnostics {
    foreach ($relative in 'logs\procctl.log', 'logs\web.log', 'data\status.json') {
        $path = Join-Path $ctx.Product $relative
        if (Test-Path -LiteralPath $path) {
            Write-Line "      ---- $relative（末尾 30 行）" 'DarkGray'
            try {
                foreach ($line in @((Read-SharedText $path).TrimEnd() -split "`r?`n" | Select-Object -Last 30)) { Write-Line "      $line" 'DarkGray' }
            } catch { Write-Line "      读取失败: $($_.Exception.Message)" 'DarkGray' }
        }
    }
}

# ---- 主流程 ----

if (-not (Test-Administrator)) {
    Write-Host '需要管理员权限，未做任何改动。请在「以管理员身份运行」的 PowerShell 中重新执行。' -ForegroundColor Yellow
    exit 2
}
$go = Get-Command go.exe -ErrorAction SilentlyContinue | Select-Object -First 1
if (-not $go -or -not (Test-Path -LiteralPath (Join-Path $repo 'go.mod'))) {
    Write-Host "找不到 go 命令，或 $repo 不是 procctl 源码目录，未做任何改动。" -ForegroundColor Yellow
    exit 2
}

$root = Join-Path $tempParent ('procctl-verify-' + [guid]::NewGuid().ToString('N').Substring(0, 8))
# 两个目录的最后一级同名，因此对应同一个服务名。
$ctx = @{ Root = $root; Product = "$root\甲\$productName"; Twin = "$root\乙\$productName"; Port = 0 }
$results = @($checks | ForEach-Object { '未执行' })
$failure = ''
$cleaned = $false

try {
    Write-Line "procctl Windows 服务验证  $(Get-Date -Format 'yyyy-MM-dd HH:mm:ss')" 'Cyan'
    foreach ($old in @(Get-LeftoverRoots)) {
        Write-Line "清理上次中断留下的 $old"
        $remaining = @(Clear-Environment $old)
        if ($remaining.Count) { throw "上次的残留没有清理干净：$($remaining -join '；')" }
    }

    Write-Line "临时目录 $root"
    [void][IO.Directory]::CreateDirectory($root)
    Protect-Root $root
    $bin = Join-Path $root 'bin'
    [void][IO.Directory]::CreateDirectory($bin)
    [IO.File]::WriteAllText("$bin\httpapp.go", $appSource, (New-Object Text.UTF8Encoding $false))
    Write-Line '用当前源码构建…'
    foreach ($build in @(
            @{ Arguments = "build -buildvcs=false -o `"$bin\procctl.exe`" ."; Directory = $repo },
            @{ Arguments = "build -o `"$bin\httpapp.exe`" httpapp.go"; Directory = $bin })) {
        $built = Invoke-Tool $go.Source $build.Arguments $build.Directory 600
        Assert-That ($built.Code -eq 0) "构建失败：$($built.Output)"
    }
    $ctx.Port = Get-FreePort
    New-Product $ctx.Product $bin $ctx.Port
    New-Product $ctx.Twin $bin $ctx.Port

    for ($i = 0; $i -lt $checks.Count; $i++) {
        Write-Line "[$($i + 1)/$($checks.Count)] $($checks[$i].Name)" 'White'
        try {
            & $checks[$i].Body
            $results[$i] = '通过'
            Write-Line '      通过' 'Green'
        } catch {
            $results[$i] = '失败'
            Write-Line "      失败：$($_.Exception.Message)" 'Red'
            Write-Diagnostics
            # 服务没能装好并运行时，后面三项没有意义。
            if ($i -eq 0) { break }
        }
    }
} catch {
    $failure = $_.Exception.Message
    Write-Line "验证中断：$failure" 'Red'
} finally {
    Write-Line '清理临时服务、进程和目录…'
    try {
        $remaining = @(Clear-Environment $root)
        $cleaned = $remaining.Count -eq 0
        if ($cleaned) { Write-Line '清理完成，没有残留' 'Green' }
        foreach ($item in $remaining) { Write-Line "没有清理掉：$item" 'Red' }
    } catch {
        Write-Line "清理出错：$($_.Exception.Message)" 'Red'
    }
    Write-Line ''
    for ($i = 0; $i -lt $checks.Count; $i++) { Write-Line "$($results[$i])  $($checks[$i].Name)" }
    Save-Result
}

if ($cleaned -and -not $failure -and -not ($results | Where-Object { $_ -ne '通过' })) { exit 0 }
exit 1
