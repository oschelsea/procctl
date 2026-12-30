package control

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/gofrs/flock"
	gopsprocess "github.com/shirou/gopsutil/v4/process"

	"procctl/config"
	"procctl/internal/app"
	"procctl/internal/localrpc"
	"procctl/internal/platform"
	"procctl/internal/service"
	"procctl/model"
	"procctl/process"
)

// 以下时限在测试中可缩短。
var (
	startWaitTimeout = 60 * time.Second
	// lockSettleTimeout 实例锁被占用、却还看不出占用者是谁时的等待时限。通常很快就有结果：
	// 可能是刚开始启动、尚未提供 RPC 的控制器，可能是正要退出的控制器，也可能是另一条命令正在离线清理。
	lockSettleTimeout = 10 * time.Second
	// stopWaitTimeout 等待控制器退出的时限。必须大于控制器自身的优雅关闭预算，
	// 否则关闭仍在正常进行时 stop 就会报超时；余量覆盖取消启动编排、停止 RPC 等收尾耗时。
	stopWaitTimeout = app.ShutdownBudget + time.Minute
)

func printStatusTable(st *localrpc.StatusPayload) {
	fmt.Printf("控制器: PID %d, 阶段: %s, 更新时间: %s, schema=%d\n",
		st.ControllerPID, st.State, st.UpdatedAt.Format(time.RFC3339), st.SchemaVersion)
	fmt.Printf("配置文件: %s\n", st.ConfigFile)
	for _, snapshot := range st.Processes {
		printProcessLine(snapshot)
	}
}

func printProcessLine(snapshot process.ProcessSnapshot) {
	fmt.Printf("  %-24s %-18s desired=%-4s health=%-10s pid=%-8d generation=%-4d restarts=%-4d",
		snapshot.Name, snapshot.Phase, snapshot.DesiredState, snapshot.Health,
		snapshot.PID, snapshot.Generation, snapshot.RestartCount)
	if snapshot.LastError != "" {
		fmt.Printf(" error=%q", snapshot.LastError)
	}
	fmt.Println()
}

// rpcCall 向运行中的控制器发出一次本机 RPC 请求；测试中可替换。
var rpcCall = func(dir, method, name string, timeout time.Duration) (localrpc.Response, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return localrpc.Call(ctx, dir, localrpc.Request{Method: method, Name: name})
}

// rpcDeniedMessage 是本机 RPC 因权限不足而无法连接时给出的说明。
//
// 端点只允许控制器的运行身份（以及 Windows 上的 SYSTEM、Administrators）访问。产品登记为系统服务后，
// 从没有提升权限的终端执行命令就会被拒绝。这不是“控制器未运行”，更不是“失去响应”：
// 按那两种情况处理，只会建议用户去清理或强制终止一个运行正常的控制器。
//
// 措辞不断言它一定在运行：Unix 上控制器崩溃后留下的套接字文件同样会拒绝其他用户，从这里分辨不出来。
const rpcDeniedMessage = "当前用户没有权限连接控制器的本机 RPC，无法查询或操作它：控制器由其他用户或以更高的权限运行" +
	"（例如登记为系统服务后由服务管理器启动）。请以同一用户、管理员或 root 身份执行本命令"

// rpcDenied 判断 RPC 调用的错误是否表示权限不足。
func rpcDenied(err error) bool { return errors.Is(err, fs.ErrPermission) }

// unavailableMessage 说明为什么得不到控制器的应答；err 是 RPC 失败的原因。
//
// 得不到应答有几种截然不同的情形，处置也不同：没有权限；没有运行（可以 start）；正在启动或关闭（稍等）；
// 在运行却不应答（前台交互模式，或失去响应）。一律说成“未运行”，会让人再去启动一个控制器。
func unavailableMessage(dir string, err error) string {
	if rpcDenied(err) {
		return rpcDeniedMessage
	}
	reason := ""
	// 没有监听者就是下面要说明的情形本身；其他原因（例如管道由另一个用户创建）必须原样说出来。
	if err != nil && !localrpc.NotListening(err) {
		reason = fmt.Sprintf("（%v）", err)
	}
	locked, lockErr := probeInstanceLock(dir)
	if lockErr != nil {
		return fmt.Sprintf("无法判断进程控制器是否在运行，打不开实例锁: %v；请以启动它的用户、管理员或 root 身份执行本命令%s", lockErr, reason)
	}
	if !locked {
		return "进程控制器未运行，可用 start 启动" + reason
	}
	recorded := unresponsiveControllerStatus(dir)
	if recorded == nil {
		return "实例锁被占用，但还没有控制器应答：它可能刚开始启动，或另一条 procctl 命令正在清理遗留进程，请稍后重试" + reason
	}
	switch recorded.State {
	case "STARTING":
		return fmt.Sprintf("控制器（PID %d）正在启动，尚未应答本机 RPC，请稍后重试%s", recorded.ControllerPID, reason)
	case "STOPPING":
		return fmt.Sprintf("控制器（PID %d）正在关闭，不再接受请求%s", recorded.ControllerPID, reason)
	default:
		return fmt.Sprintf("控制器（PID %d）正在运行，但没有响应本机 RPC：前台交互模式不提供 RPC，请在它的终端中操作；"+
			"若不是交互模式，说明它已失去响应，可用 stop --force 强制终止%s", recorded.ControllerPID, reason)
	}
}

// controllerDenied 探测数据目录中是否有一个因权限不足而无法连接的控制器。
func controllerDenied(dir string) bool {
	_, err := rpcCall(dir, "ping", "", 2*time.Second)
	return rpcDenied(err)
}

// lookupServiceRegistration 查询当前产品目录是否已登记为开机自启服务；测试中可替换。
var lookupServiceRegistration = func() (service.Registration, bool) {
	return service.LookupRegistration("")
}

// serviceManagedMessage 在当前产品目录已登记为系统服务时，返回拒绝由 CLI 自行拉起后台控制器的说明。
//
// start 与 restart 拉起的是脱离终端的独立守护进程。产品登记为服务后，这样拉起的控制器不受
// 服务管理器（SCM/systemd）管理：服务显示为已停止，实际却有一个以当前用户身份运行的控制器占着
// 实例锁，开机自启、崩溃自愈和 systemctl/net 的启停都会失效。因此这里不再拉起，改为提示正确的入口。
func serviceManagedMessage(operation string) (string, bool) {
	registration, managed := lookupServiceRegistration()
	if !managed {
		return "", false
	}
	hint := registration.StartHint
	if operation == "restart" {
		hint = registration.RestartHint
	}
	return fmt.Sprintf("错误：当前产品目录已登记为系统服务 %s，后台控制器应由服务管理器启动，procctl %s 不会自行拉起控制器。\n"+
		"请改用：%s\n"+
		"若当前运行的控制器不是由该服务启动的，请先执行 procctl stop 再启动服务；如需恢复手动管理，请先执行 procctl uninstall。",
		registration.Name, operation, hint), true
}

// start / restart 的退出码。2 保留给命令行用法错误（见 main）。
const (
	// ExitOK 控制器已运行，且所有应运行的进程均已就绪。
	ExitOK = 0
	// ExitError 控制器未能启动：配置无效、控制器进程早退、RPC 不可用等。
	ExitError = 1
	// ExitProcessesNotReady 控制器已运行、启动编排已结束，但仍有应运行的进程未就绪
	// （启动失败、等待重试或健康检查未通过）。控制器会继续按重启策略处理它们。
	ExitProcessesNotReady = 3
	// ExitStillStarting 控制器已运行，但等待时限内启动编排仍未结束（进程还在等待依赖或健康检查）。
	ExitStillStarting = 4
)

// notReadyProcesses 返回应处于运行状态但尚未就绪的进程描述。
// 未启用的、以及期望状态为 DOWN 的进程（autoStart: false，或一次性任务正常结束）不算在内。
func notReadyProcesses(st *localrpc.StatusPayload) []string {
	var pending []string
	for _, snapshot := range st.Processes {
		if !snapshot.Enabled || snapshot.DesiredState != process.DesiredUp || snapshot.Ready() {
			continue
		}
		state := string(snapshot.Phase)
		if snapshot.Phase == process.PhaseRunning {
			state += "/" + string(snapshot.Health)
		}
		pending = append(pending, fmt.Sprintf("%s(%s)", snapshot.Name, state))
	}
	return pending
}

// startOutcome 根据控制器状态给出 start 的退出码与结论。
func startOutcome(st *localrpc.StatusPayload) (int, string) {
	pending := notReadyProcesses(st)
	switch {
	case st.State == "STOPPING":
		return ExitError, "控制器正在关闭"
	case st.State == "STARTING":
		return ExitStillStarting, fmt.Sprintf("控制器已启动，但启动编排尚未完成，%d 个进程仍未就绪: %s",
			len(pending), strings.Join(pending, ", "))
	case len(pending) > 0:
		return ExitProcessesNotReady, fmt.Sprintf("控制器已启动，但 %d 个进程未就绪: %s",
			len(pending), strings.Join(pending, ", "))
	default:
		return ExitOK, "进程控制器已启动，所有应运行的进程均已就绪"
	}
}

// reportStartOutcome 输出结论与状态表并返回退出码；非零结论写到 stderr。
func reportStartOutcome(st *localrpc.StatusPayload) int {
	code, message := startOutcome(st)
	if code == ExitOK {
		fmt.Println(message)
	} else {
		fmt.Fprintln(os.Stderr, message)
	}
	printStatusTable(st)
	return code
}

// validateConfigFile 在本进程内加载并校验配置。后台控制器脱离终端运行，配置有误时它只能把原因写进日志
// 然后退出；提前在这里校验，错误才能直接显示给执行命令的人。
func validateConfigFile(configFile string) error {
	_, err := app.LoadConfig(configFile)
	return err
}

func RunStartOperation(configFile, dir string) int {
	status, err := queryControllerStatus(dir)
	if status != nil {
		fmt.Println("控制器已在运行")
		return reportStartOutcome(status)
	}
	if rpcDenied(err) {
		fmt.Fprintln(os.Stderr, "错误："+rpcDeniedMessage)
		return ExitError
	}
	if message, managed := serviceManagedMessage("start"); managed {
		fmt.Fprintln(os.Stderr, message)
		return ExitError
	}
	// 实例锁被占用时再拉起一个控制器只会立即退出。正在启动的除外：等它就绪即可，见下面的循环。
	if status := unresponsiveControllerStatus(dir); status != nil && status.State != "STARTING" && instanceLocked(dir) {
		if status.State == "STOPPING" {
			fmt.Fprintf(os.Stderr, "错误：控制器（PID %d）正在关闭，请等它退出后再启动\n", status.ControllerPID)
		} else {
			fmt.Fprintln(os.Stderr, "错误：未启动新的控制器："+unavailableMessage(dir, err))
		}
		return ExitError
	}
	if err := validateConfigFile(configFile); err != nil {
		fmt.Fprintf(os.Stderr, "错误：配置文件 %s 无效，未启动控制器: %v\n", configFile, err)
		return ExitError
	}
	self, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, "错误：无法定位当前可执行文件:", err)
		return 1
	}
	// 用 --config 传递：配置文件恰好与某个操作同名（如 start）时，作为位置参数会被当成操作。
	cmd := platform.NewDetachedCommand(self, "--config", configFile, "--daemon")
	// 置 nil 由 os/exec 直接绑定 OS 的空设备，避免 Unix 下父进程退出关闭管道导致子进程触发 SIGPIPE
	cmd.Stdout = nil
	cmd.Stderr = nil
	if err := cmd.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "错误：启动控制器失败:", err)
		return 1
	}
	daemonPID := cmd.Process.Pid
	// 异步回收子进程并实时感知早退，防止 Unix 上僵尸进程仍被 IsPidAlive 判定为存活
	exitCh := make(chan error, 1)
	go func() {
		exitCh <- cmd.Wait()
	}()
	fmt.Printf("正在启动进程控制器（PID: %d）...\n", daemonPID)
	slog.Info("已启动后台控制器，正在等待受管进程就绪", "controllerPid", daemonPID, "configFile", configFile)
	deadline := time.Now().Add(startWaitTimeout)
	var last *localrpc.StatusPayload
	var exitErr error
	var exitedAt time.Time // 本次拉起的控制器退出的时刻；零值表示仍在运行
	progress := newStartProgressReporter()
	for time.Now().Before(deadline) {
		if exitedAt.IsZero() {
			select {
			case exitErr = <-exitCh:
				exitedAt = time.Now()
			default:
				if !model.IsPidAlive(daemonPID) {
					exitedAt = time.Now()
				}
			}
		}
		// 自己拉起的控制器没能取得实例锁，可能是另一条 start（或服务管理器）抢先启动了一个：
		// 产品正在启动，等它就绪，而不是报告失败。
		if !exitedAt.IsZero() && !anotherControllerStarting(dir, exitedAt) {
			// 刚才还在启动的那个控制器不提供 RPC（前台交互模式）：原因是它占着实例锁，日志里看不出来。
			if unresponsiveControllerStatus(dir) != nil && instanceLocked(dir) {
				fmt.Fprintln(os.Stderr, "错误：未能启动新的控制器："+unavailableMessage(dir, nil))
				return ExitError
			}
			fmt.Fprintln(os.Stderr, controllerExitedMessage(exitErr))
			return ExitError
		}
		response, err := rpcCall(dir, "status", "", time.Second)
		if err == nil && response.OK && response.Status != nil {
			last = response.Status
			progress.Report(last)
			if last.State != "STARTING" {
				return reportStartOutcome(last)
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	if last != nil {
		fmt.Fprintf(os.Stderr, "等待 %s 后启动编排仍未完成；控制器会继续在后台启动，可用 procctl status 查看进展\n", startWaitTimeout)
		return reportStartOutcome(last)
	}
	fmt.Fprintf(os.Stderr, "错误：等待控制器 RPC 就绪超时，请查看日志 %s\n", app.LogFilePath())
	return ExitError
}

// anotherControllerStarting 判断实例锁是否由另一个正在启动的控制器持有。since 是本次拉起的控制器退出的时刻。
func anotherControllerStarting(dir string, since time.Time) bool {
	if runningControllerStatus(dir) != nil {
		return true
	}
	if !instanceLocked(dir) {
		return false
	}
	// 已经在运行却不应答 RPC 的（前台交互模式，或失去响应），等多久也不会就绪。
	if recorded := unresponsiveControllerStatus(dir); recorded != nil {
		return recorded.State == "STARTING"
	}
	return time.Since(since) < lockSettleTimeout
}

// controllerExitedMessage 说明后台控制器在就绪之前就退出了。exitErr 为其退出状态（未知时为 nil）。
func controllerExitedMessage(exitErr error) string {
	message := "错误：控制器进程启动后随即退出"
	if exitErr != nil {
		message += "（" + exitErr.Error() + "）"
	}
	return message + "，请查看日志 " + app.LogFilePath()
}

type startProgressReporter struct {
	connected bool
	states    map[string]string
}

func newStartProgressReporter() *startProgressReporter {
	return &startProgressReporter{states: make(map[string]string)}
}

// Report 只输出状态发生变化的进程，避免 RPC 轮询和健康检查产生重复日志。
func (r *startProgressReporter) Report(st *localrpc.StatusPayload) {
	if !r.connected {
		r.connected = true
		enabled := 0
		for _, snapshot := range st.Processes {
			if snapshot.Enabled {
				enabled++
			}
		}
		slog.Info("已连接进程控制器", "controllerPid", st.ControllerPID, "configured", len(st.Processes), "enabled", enabled)
	}
	changed := false
	ready := 0
	failed := 0
	total := 0
	for _, snapshot := range st.Processes {
		if !snapshot.Enabled {
			continue
		}
		total++
		if snapshot.Ready() {
			ready++
		}
		if snapshot.Phase == process.PhaseFailed || snapshot.Phase == process.PhaseStopFailed {
			failed++
		}
		signature := fmt.Sprintf("%s|%s|%s|%d|%d|%d|%s", snapshot.Phase, snapshot.Health, snapshot.DesiredState, snapshot.PID, snapshot.Generation, snapshot.RestartCount, snapshot.LastError)
		if r.states[snapshot.Name] == signature {
			continue
		}
		r.states[snapshot.Name] = signature
		changed = true
		logStartProcessState(snapshot)
	}
	if changed {
		slog.Info("启动进度", "ready", ready, "total", total, "pending", total-ready-failed, "failed", failed)
	}
}

func logStartProcessState(snapshot process.ProcessSnapshot) {
	attrs := []any{
		"name", snapshot.Name,
		"displayName", snapshot.DisplayName,
		"phase", snapshot.Phase,
		"health", snapshot.Health,
		"pid", snapshot.PID,
		"restarts", snapshot.RestartCount,
	}
	if snapshot.LastError != "" {
		attrs = append(attrs, "err", snapshot.LastError)
	}
	switch snapshot.Phase {
	case process.PhaseStopped:
		slog.Info("进程等待启动调度", attrs...)
	case process.PhaseWaitingDependency:
		slog.Info("进程正在等待依赖", attrs...)
	case process.PhaseStarting:
		slog.Info("进程正在启动", attrs...)
	case process.PhaseRunning:
		if snapshot.Ready() {
			slog.Info("进程已就绪", attrs...)
		} else {
			slog.Info("进程已运行，等待健康检查", attrs...)
		}
	case process.PhaseBackoff:
		slog.Warn("进程启动失败，等待自动重试", attrs...)
	case process.PhaseFailed, process.PhaseStopFailed:
		slog.Error("进程启动失败", attrs...)
	case process.PhaseStopping:
		slog.Info("进程正在停止", attrs...)
	default:
		slog.Info("进程状态更新", attrs...)
	}
}

// runningControllerStatus 查询运行中控制器的状态；控制器未运行或 RPC 不可用时返回 nil。
func runningControllerStatus(dir string) *localrpc.StatusPayload {
	status, _ := queryControllerStatus(dir)
	return status
}

// queryControllerStatus 与 runningControllerStatus 相同，另返回查询失败的原因，供调用方区分权限不足（见 rpcDenied）。
func queryControllerStatus(dir string) (*localrpc.StatusPayload, error) {
	response, err := rpcCall(dir, "status", "", 2*time.Second)
	if err != nil {
		return nil, err
	}
	if !response.OK || response.Status == nil {
		return nil, fmt.Errorf("状态查询失败: %s", response.Error)
	}
	return response.Status, nil
}

// instanceLocked 判断实例锁是否被占用，即本数据目录是否有控制器（或离线清理）正在运行。无法确认时返回 false。
func instanceLocked(dir string) bool {
	locked, err := probeInstanceLock(dir)
	return err == nil && locked
}

// probeInstanceLock 与 instanceLocked 相同，另返回无法确认的原因。
// 以只读方式打开锁文件：没有数据目录写权限的用户同样能看出控制器在运行；锁文件不存在时不创建它，此时没有控制器在运行。
func probeInstanceLock(dir string) (bool, error) {
	lock := flock.New(filepath.Join(dir, app.LockFileName), flock.SetFlag(os.O_RDONLY))
	acquired, err := lock.TryLock()
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if acquired {
		_ = lock.Unlock()
	}
	return !acquired, nil
}

// unresponsiveControllerStatus 在控制器持有实例锁却不应答 RPC 时（正在关闭、失去响应，或是不提供 RPC 的前台交互模式），
// 从它写下的 status.json 得到 PID 与配置文件；无法确认时返回 nil。
func unresponsiveControllerStatus(dir string) *localrpc.StatusPayload {
	recorded := app.ReadControllerStatus(dir)
	if recorded == nil || recorded.ControllerPid <= 0 || recorded.State == "STOPPED" {
		return nil
	}
	// 写下这份状态的进程必然早于它创建；晚于它创建的，是 PID 被复用后的另一个进程。
	createTime := process.CreateTimeMillis(recorded.ControllerPid)
	if createTime == 0 || createTime > recorded.UpdatedAt.Add(2*time.Second).UnixMilli() {
		return nil
	}
	return &localrpc.StatusPayload{ControllerPID: recorded.ControllerPid, State: recorded.State, ConfigFile: recorded.ConfigFile}
}

// effectiveConfigFile 决定 stop/restart 实际使用的配置文件。
//
// 命令行显式指定的配置文件始终优先；未指定时沿用运行中控制器加载的那一份。
// 控制器可能是用非默认配置启动的（procctl start custom.yml），之后不带参数执行 stop --force 或
// restart 时若改用默认配置，就会按另一份进程清单清理遗留进程，或把产品重启成另一套配置。
// 第二个返回值表示采用的是控制器的配置而非命令行给出的。
func effectiveConfigFile(cliConfig string, explicit bool, status *localrpc.StatusPayload) (string, bool) {
	if explicit || status == nil || status.ConfigFile == "" || sameFilePath(status.ConfigFile, cliConfig) {
		return cliConfig, false
	}
	return status.ConfigFile, true
}

// offlineCleanupConfig 决定控制器未运行时按哪份配置清理遗留进程；第二个返回值表示采用的是上次控制器的配置。
//
// 控制器没有正常停下来（崩溃、被强制结束、断电）时，遗留的是它启动的进程，同样应沿用它的配置：
// 默认配置可能是另一份进程清单，也可能根本不存在，那样一个遗留进程都清理不了。
// 正常停止的控制器没有留下什么，仅在默认配置不存在时才沿用。
func offlineCleanupConfig(cliConfig string, explicit bool, dir string) (string, bool) {
	recorded := app.ReadControllerStatus(dir)
	if explicit || recorded == nil || !isFile(recorded.ConfigFile) || (recorded.State == "STOPPED" && isFile(cliConfig)) {
		return cliConfig, false
	}
	return effectiveConfigFile(cliConfig, explicit, &localrpc.StatusPayload{ConfigFile: recorded.ConfigFile})
}

func isFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func sameFilePath(a, b string) bool {
	if abs, err := filepath.Abs(a); err == nil {
		a = abs
	}
	if abs, err := filepath.Abs(b); err == nil {
		b = abs
	}
	a, b = filepath.Clean(a), filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// locateController 确定数据目录中的控制器。locked 为 false 表示没有控制器在运行。
// responsive 表示它应答本机 RPC；否则 status 来自状态文件（见 unresponsiveControllerStatus），无法确认时为 nil。
func locateController(dir string) (status *localrpc.StatusPayload, responsive, locked bool) {
	for deadline := time.Now().Add(lockSettleTimeout); ; time.Sleep(200 * time.Millisecond) {
		var err error
		if status, err = queryControllerStatus(dir); status != nil {
			return status, true, true
		}
		if rpcDenied(err) {
			return nil, false, instanceLocked(dir) // 再等也不会有权限，由调用方说明
		}
		if !instanceLocked(dir) {
			return nil, false, false
		}
		status = unresponsiveControllerStatus(dir)
		if status != nil && status.State != "STARTING" || !time.Now().Before(deadline) {
			return status, false, true
		}
	}
}

// controllerStopping 判断没能送达关闭请求的控制器是否本来就在关闭（或已经退出）：
// 查询状态之后它可能恰好开始关闭并停止了 RPC。
func controllerStopping(dir string, pid int) bool {
	if !model.IsPidAlive(pid) {
		return true
	}
	recorded := app.ReadControllerStatus(dir)
	return recorded != nil && recorded.ControllerPid == pid && (recorded.State == "STOPPING" || recorded.State == "STOPPED")
}

// RunStopOperation 停止控制器及全部受管进程。configExplicit 表示 configFile 是否由用户在命令行显式指定。
func RunStopOperation(configFile string, configExplicit bool, dir string, force bool) int {
	// 指定的配置文件决定清理哪些遗留进程，不能等控制器停下之后才发现它无效。
	// 更常见的是把进程名当成了参数（procctl stop web）：那只想停一个进程，不能把整个产品停掉。
	if configExplicit {
		if err := validateConfigFile(configFile); err != nil {
			fmt.Fprintf(os.Stderr, "错误：配置文件 %s 无效，未停止任何进程: %v\n如果只想停止单个受管进程，请使用 procctl ctl stop <进程名>\n", configFile, err)
			return ExitError
		}
	}
	return stopController(configFile, configExplicit, dir, force)
}

func stopController(configFile string, configExplicit bool, dir string, force bool) int {
	status, responsive, locked := locateController(dir)
	// 连不上不一定是没有运行或失去响应：没有权限时两者都不是，清理和强制终止也都做不了。
	if (!locked || !responsive) && controllerDenied(dir) {
		fmt.Fprintln(os.Stderr, "错误："+rpcDeniedMessage)
		return ExitError
	}
	if !locked {
		fmt.Println("控制器未运行，清理可能残留的进程...")
		cleanupConfig, recorded := offlineCleanupConfig(configFile, configExplicit, dir)
		if recorded {
			fmt.Printf("未指定配置文件，按上次控制器使用的配置清理: %s\n", cleanupConfig)
		}
		return runCleanupLocked(cleanupConfig, dir)
	}
	if !responsive {
		stopping := status != nil && status.State == "STOPPING"
		switch {
		case !force && !stopping:
			fmt.Fprintln(os.Stderr, "错误：控制器仍在运行，但没有响应本机 RPC（前台交互模式不提供 RPC，请在它的终端中退出）；可使用 --force 强制终止")
			return ExitError
		case !force:
			// 另一次 stop 或终止信号已经触发关闭，RPC 随关闭流程停止服务：等它做完，而不是报告失去响应。
			fmt.Printf("控制器（PID %d）正在关闭，等待它退出...\n", status.ControllerPID)
			if !waitControllerExit(status.ControllerPID) {
				fmt.Fprintln(os.Stderr, "错误：等待控制器退出超时，可使用 --force")
				return ExitError
			}
			return finishStop(status, configFile, configExplicit, dir)
		case status == nil:
			fmt.Fprintln(os.Stderr, "错误：控制器仍在运行且没有响应本机 RPC，但无法从状态文件确认它的 PID，拒绝强制终止")
			return ExitError
		}
		fmt.Fprintln(os.Stderr, "控制器没有响应本机 RPC，强制终止")
		return killController(status, configFile, configExplicit, dir)
	}
	pid := status.ControllerPID
	response, err := rpcCall(dir, "shutdown", "", 5*time.Second)
	shutdownRequested := err == nil && response.OK
	if err != nil {
		shutdownRequested = controllerStopping(dir, pid)
	}
	if !shutdownRequested {
		if !force {
			if err != nil {
				fmt.Fprintln(os.Stderr, "错误：请求关闭失败:", err)
			} else {
				fmt.Fprintln(os.Stderr, "错误：请求关闭失败:", response.Error)
			}
			return 1
		}
		fmt.Fprintln(os.Stderr, "关闭请求失败，改为强制终止")
	} else {
		if waitControllerExit(pid) {
			return finishStop(status, configFile, configExplicit, dir)
		}
		if !force {
			fmt.Fprintln(os.Stderr, "错误：等待控制器退出超时，可使用 --force")
			return 1
		}
	}
	return killController(status, configFile, configExplicit, dir)
}

// waitControllerExit 等待正在关闭的控制器退出，超过 stopWaitTimeout 返回 false。
func waitControllerExit(pid int) bool {
	for deadline := time.Now().Add(stopWaitTimeout); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		if !model.IsPidAlive(pid) {
			return true
		}
	}
	return false
}

// finishStop 在控制器退出后核对受管进程是否都已退出：控制器可能在关闭途中被强制结束，也可能有进程没能停下来。
// 登记仍在 PID 注册表中的继续清理，不能只凭控制器已退出就报告成功。
func finishStop(status *localrpc.StatusPayload, configFile string, configExplicit bool, dir string) int {
	survivors := process.NewPidRegistry(filepath.Join(dir, app.PidRegistryFileName)).Survivors()
	if len(survivors) == 0 {
		fmt.Println("控制器及受管进程已停止")
		return ExitOK
	}
	fmt.Fprintf(os.Stderr, "控制器已退出，但仍有受管进程在运行，继续清理: %s\n", strings.Join(survivors, ", "))
	cleanupConfig, _ := effectiveConfigFile(configFile, configExplicit, status)
	return runCleanupLocked(cleanupConfig, dir)
}

// killController 确认身份后强制终止控制器，再按它实际加载的配置清理受管进程。
func killController(status *localrpc.StatusPayload, configFile string, configExplicit bool, dir string) int {
	pid := status.ControllerPID
	cleanupConfig, fromController := effectiveConfigFile(configFile, configExplicit, status)
	// 读不到可执行文件也可能是它刚刚退出（例如同时执行的另一条 stop --force 先终止了它），那就直接清理。
	if !sameExecutable(pid) && model.IsPidAlive(pid) {
		fmt.Fprintln(os.Stderr, "错误：控制器 PID 身份校验失败（该进程不是本程序，或当前用户无权查看它），拒绝强制终止")
		return 1
	}
	// 控制器死后受管进程全靠这份配置清理：配置有误时先终止它，只会留下一批无人看管的进程。
	if err := validateConfigFile(cleanupConfig); err != nil {
		fmt.Fprintf(os.Stderr, "错误：清理受管进程要用的配置文件 %s 无效，未强制终止控制器: %v\n请先修正它，或用 procctl stop <配置文件> --force 指定一份有效的配置\n", cleanupConfig, err)
		return ExitError
	}
	if registration, managed := lookupServiceRegistration(); managed {
		fmt.Fprintf(os.Stderr, "注意：当前产品目录已登记为系统服务 %s，服务管理器会把被强制终止的控制器重新拉起；要让它保持停止，请执行 %s\n",
			registration.Name, registration.StopHint)
	}
	if target, err := os.FindProcess(pid); err == nil {
		_ = target.Kill()
	}
	for deadline := time.Now().Add(5 * time.Second); model.IsPidAlive(pid) && time.Now().Before(deadline); {
		time.Sleep(100 * time.Millisecond)
	}
	if fromController {
		fmt.Printf("未指定配置文件，按控制器运行时使用的配置清理受管进程: %s\n", cleanupConfig)
	}
	return runCleanupLocked(cleanupConfig, dir)
}

func RunStatusOperation(dir string) int {
	response, err := rpcCall(dir, "status", "", 3*time.Second)
	if err != nil {
		fmt.Fprintln(os.Stderr, "错误："+unavailableMessage(dir, err))
		if rpcDenied(err) {
			return 1
		}
		if legacy := app.ReadControllerStatus(dir); legacy != nil {
			fmt.Printf("最后监控快照: state=%s updatedAt=%s\n", legacy.State, legacy.UpdatedAt.Format(time.RFC3339))
		}
		return 1
	}
	if !response.OK || response.Status == nil {
		fmt.Fprintln(os.Stderr, "状态查询失败:", response.Error)
		return 1
	}
	printStatusTable(response.Status)
	return 0
}

// RunRestartOperation 重启控制器。configExplicit 表示 configFile 是否由用户在命令行显式指定。
func RunRestartOperation(configFile string, configExplicit bool, dir string, force bool) int {
	// 必须在停止之前判断：若先停止再发现不能自行拉起，产品会被留在停止状态。
	if message, managed := serviceManagedMessage("restart"); managed {
		fmt.Fprintln(os.Stderr, message)
		return 1
	}
	// 同样必须在停止之前确定：控制器退出后就无从得知它用的是哪份配置。
	status, _, _ := locateController(dir)
	effective, fromController := effectiveConfigFile(configFile, configExplicit, status)
	if fromController {
		fmt.Printf("未指定配置文件，沿用控制器当前使用的配置: %s\n", effective)
	}
	// 配置有误时不能先停后启：停下来之后起不来，产品就被留在停止状态。
	if err := validateConfigFile(effective); err != nil {
		fmt.Fprintf(os.Stderr, "错误：配置文件 %s 无效，未执行重启，当前运行状态保持不变: %v\n", effective, err)
		return ExitError
	}
	if code := stopController(effective, true, dir, force); code != 0 {
		return code
	}
	return RunStartOperation(effective, dir)
}

// cleanupSpecs 按配置和 PID 注册表清理遗留的受管进程；测试中可替换。
var cleanupSpecs = func(registry *process.PidRegistry, specs []config.ProcessSpec) {
	process.NewProcessCleaner(registry).CleanupSpecs(specs)
}

func runCleanupLocked(configFile, dir string) int {
	lock := flock.New(filepath.Join(dir, app.LockFileName))
	// 另一条命令可能正在清理，或只是在探测实例锁：稍等它结束。
	ctx, cancel := context.WithTimeout(context.Background(), lockSettleTimeout)
	defer cancel()
	locked, err := lock.TryLockContext(ctx, 100*time.Millisecond)
	if err != nil || !locked {
		// 等到超时说明锁一直被占用；其他错误（如无权打开锁文件）要把原因说出来。
		if err != nil && !errors.Is(err, context.DeadlineExceeded) {
			fmt.Fprintln(os.Stderr, "错误：无法获取实例锁:", err)
		} else {
			fmt.Fprintln(os.Stderr, "错误：控制器仍在运行或无法获取实例锁")
		}
		return 1
	}
	defer func() { _ = lock.Unlock() }()
	cfg, err := app.LoadConfig(configFile)
	if err != nil {
		fmt.Fprintln(os.Stderr, "错误：加载配置失败，无法清理 "+configFile+":", err)
		return 1
	}
	registry := process.NewPidRegistry(filepath.Join(dir, app.PidRegistryFileName))
	cleanupSpecs(registry, cfg.Specs)
	if survivors := registry.Survivors(); len(survivors) > 0 {
		fmt.Fprintf(os.Stderr, "错误：以下受管进程未能终止: %s\n若它们由其他用户或以更高的权限启动，请以同一用户、管理员或 root 身份再次执行本命令\n", strings.Join(survivors, ", "))
		return ExitError
	}
	return ExitOK
}

func sameExecutable(pid int) bool {
	proc, err := gopsprocess.NewProcess(int32(pid))
	if err != nil {
		return false
	}
	target, err := proc.Exe()
	if err != nil {
		return false
	}
	self, err := os.Executable()
	if err != nil {
		return false
	}
	targetAbs, _ := filepath.Abs(target)
	selfAbs, _ := filepath.Abs(self)
	if resolved, err := filepath.EvalSymlinks(targetAbs); err == nil {
		targetAbs = resolved
	}
	if resolved, err := filepath.EvalSymlinks(selfAbs); err == nil {
		selfAbs = resolved
	}
	targetClean := filepath.Clean(targetAbs)
	selfClean := filepath.Clean(selfAbs)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(targetClean, selfClean)
	}
	return targetClean == selfClean
}
