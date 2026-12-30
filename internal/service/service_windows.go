//go:build windows

package service

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"

	"procctl/internal/app"
)

// serviceHeartbeatInterval 启动、停止期间向服务管理器上报进度的间隔；测试中可缩短。
var serviceHeartbeatInterval = 5 * time.Second

// exitInitFailed 控制器初始化失败时报告给服务管理器的退出码。
const exitInitFailed = 1

// procctlServiceHandler 实现 Windows 服务的生命周期回调。
// 服务启动后先初始化控制器运行期，再异步拉起受管进程；收到停止/关机请求时执行优雅关闭。
type procctlServiceHandler struct {
	// initialize 创建控制器运行期，失败时自行记录日志并释放资源。
	//
	// 必须在连接服务管理器之后执行：服务进程启动后 30 秒内没有连接服务管理器就会被判定为启动失败并终止。
	initialize func() (*app.ControllerRuntime, error)

	rt  *app.ControllerRuntime
	err error
}

func (h *procctlServiceHandler) Execute(args []string, r <-chan svc.ChangeRequest, statuses chan<- svc.Status) (bool, uint32) {
	// 同时接受预关机通知：普通的关机通知只留给服务几秒（WaitToKillServiceTimeout），
	// 上报进度也不能延长，受管进程来不及优雅停止；预关机阶段可以等到 preshutdownTimeout。
	const cmdsAccepted = svc.AcceptStop | svc.AcceptShutdown | svc.AcceptPreShutdown

	runWithHeartbeat(svc.StartPending, func() { h.rt, h.err = h.initialize() }, r, statuses)
	if h.err != nil {
		return true, exitInitFailed
	}
	go h.rt.StartProcesses()
	statuses <- svc.Status{State: svc.Running, Accepts: cmdsAccepted}

	for {
		select {
		case <-h.rt.ShutdownRequests():
			runWithHeartbeat(svc.StopPending, h.rt.DoShutdown, r, statuses)
			return false, 0
		case c := <-r:
			switch c.Cmd {
			case svc.Interrogate:
				statuses <- c.CurrentStatus
			case svc.Stop, svc.Shutdown, svc.PreShutdown:
				runWithHeartbeat(svc.StopPending, h.rt.DoShutdown, r, statuses)
				return false, 0
			default:
				statuses <- c.CurrentStatus
			}
		}
	}
}

// runWithHeartbeat 执行 work，期间以 state（StartPending 或 StopPending）定期递增 CheckPoint 上报 SCM，
// 防止清理遗留进程、多进程优雅关闭超过 Windows 默认 20~30s 服务控制超时被强杀。
func runWithHeartbeat(state svc.State, work func(), r <-chan svc.ChangeRequest, statuses chan<- svc.Status) {
	const waitHintMs = 30000
	var checkPoint uint32 = 1
	statuses <- svc.Status{State: state, CheckPoint: checkPoint, WaitHint: waitHintMs}

	done := make(chan struct{})
	go func() {
		defer close(done)
		work()
	}()

	ticker := time.NewTicker(serviceHeartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
			checkPoint++
			statuses <- svc.Status{State: state, CheckPoint: checkPoint, WaitHint: waitHintMs}
		case c := <-r:
			if c.Cmd == svc.Interrogate {
				statuses <- svc.Status{State: state, CheckPoint: checkPoint, WaitHint: waitHintMs}
			}
		}
	}
}

// RunService 以 Windows 服务模式运行控制器。
// workdir 为产品根目录，服务启动器通常从 System32 等目录启动，主流程已先切换到该目录。
func RunService(configFile, workdir string) int {
	dir := workdir
	if dir == "" {
		if wd, err := os.Getwd(); err == nil {
			dir = wd
		}
	}
	dir = filepath.Clean(dir)

	dataDir := filepath.Join(dir, "data")
	if err := os.MkdirAll(dataDir, 0755); err != nil {
		slog.Error("无法创建数据目录", "dir", dataDir, "err", err)
		return 1
	}

	lock, err := app.AcquireInstanceLock(dataDir)
	if err != nil {
		slog.Error("获取进程锁失败", "err", err)
		return 1
	}
	defer func() { _ = lock.Unlock() }()
	app.OwnLogFile()

	handler := &procctlServiceHandler{initialize: func() (*app.ControllerRuntime, error) {
		return initializeServiceRuntime(configFile, dataDir)
	}}
	runErr := svc.Run(productServiceName(dir), handler)
	if runErr != nil {
		slog.Error("Windows 服务运行失败", "err", runErr)
	}
	if handler.rt != nil {
		handler.rt.DoShutdown()
	}
	if runErr != nil || handler.err != nil {
		return 1
	}
	return 0
}

// initializeServiceRuntime 创建控制器运行期并启动本机 RPC。
func initializeServiceRuntime(configFile, dataDir string) (*app.ControllerRuntime, error) {
	rt, err := app.NewControllerRuntime(configFile, dataDir)
	if err != nil {
		slog.Error("启动控制器服务失败", "err", err)
		return nil, err
	}
	if err := rt.StartRPC(dataDir); err != nil {
		slog.Error("启动本机 RPC 服务失败", "err", err)
		rt.DoShutdown()
		return nil, err
	}
	return rt, nil
}

// LookupRegistration 查询 workdir（为空时取当前目录）是否已通过 install 登记为 Windows 服务。
// 只申请查询权限，不需要管理员身份；无法确认时返回 false。
func LookupRegistration(workdir string) (Registration, bool) {
	absDir, err := resolveProductDir(workdir)
	if err != nil {
		return Registration{}, false
	}
	serviceName, err := findOwnService(absDir, func(name string) (string, bool, error) {
		commandLine, ok := queryServiceCommandLine(name)
		if !ok {
			return "", false, nil
		}
		dir, _ := workdirFromServiceCommandLine(commandLine)
		return dir, true, nil
	})
	if err != nil {
		return Registration{}, false
	}
	return Registration{
		Name:        serviceName,
		StartHint:   "net start " + serviceName,
		StopHint:    "net stop " + serviceName,
		RestartHint: fmt.Sprintf("net stop %s，然后 net start %s（PowerShell 可用 Restart-Service %s）", serviceName, serviceName, serviceName),
	}, true
}

// queryServiceCommandLine 返回服务登记的启动命令行；服务不存在或无权查询时返回 false。
// 不使用 mgr.Connect 与 Mgr.OpenService：它们申请完全控制权限，非管理员会被拒绝。
func queryServiceCommandLine(serviceName string) (string, bool) {
	namePtr, err := windows.UTF16PtrFromString(serviceName)
	if err != nil {
		return "", false
	}
	scm, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return "", false
	}
	defer windows.CloseServiceHandle(scm)
	handle, err := windows.OpenService(scm, namePtr, windows.SERVICE_QUERY_CONFIG)
	if err != nil {
		return "", false
	}
	s := &mgr.Service{Name: serviceName, Handle: handle}
	defer s.Close()
	cfg, err := s.Config()
	if err != nil {
		return "", false
	}
	return cfg.BinaryPathName, true
}

// registeredOwner 通过已连接的服务管理器查询服务登记的产品目录，供安装与卸载使用。
func registeredOwner(m *mgr.Mgr) serviceOwner {
	return func(name string) (string, bool, error) {
		s, err := m.OpenService(name)
		if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
			return "", false, nil
		}
		if err != nil {
			return "", false, err
		}
		defer s.Close()
		cfg, err := s.Config()
		if err != nil {
			return "", true, err
		}
		dir, _ := workdirFromServiceCommandLine(cfg.BinaryPathName)
		return dir, true, nil
	}
}

// workdirFromServiceCommandLine 从 install 登记的服务命令行中取出 --workdir 指向的产品目录。
func workdirFromServiceCommandLine(commandLine string) (string, bool) {
	args, err := windows.DecomposeCommandLine(commandLine)
	if err != nil {
		return "", false
	}
	for i, arg := range args {
		if arg == "--workdir" && i+1 < len(args) {
			return args[i+1], args[i+1] != ""
		}
		if value, ok := strings.CutPrefix(arg, "--workdir="); ok {
			return value, value != ""
		}
	}
	return "", false
}

// serviceFailureResetPeriod 服务连续正常运行多久后，服务管理器把失败计数清零。
const serviceFailureResetPeriod = time.Hour

// serviceRecoveryActions 控制器进程异常退出（崩溃、被强制结束）后服务管理器执行的恢复动作，
// 作用与 systemd 单元中的 Restart=on-failure 相同。
//
// 没有恢复策略时，控制器一旦崩溃服务就停在“已停止”，受管进程也不再有人看管，直到下次开机。
// 依次对应第 1、2 次失败；失败次数超过列表长度时服务管理器重复最后一项，即此后每分钟重试一次。
// 控制器启动后初始化失败（配置无效、RPC 端点被占用等）同样按失败处理，见 RunInstallOperation。
// 通过 net stop / procctl stop 正常停止的服务不算失败，不会被重新拉起。
func serviceRecoveryActions() []mgr.RecoveryAction {
	return []mgr.RecoveryAction{
		{Type: mgr.ServiceRestart, Delay: 5 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 30 * time.Second},
		{Type: mgr.ServiceRestart, Delay: time.Minute},
	}
}

// preshutdownTimeout 系统关机时服务管理器最多等待服务停止多久。必须超过优雅关闭的总预算；
// 不设置时系统默认只等 10 秒。
const preshutdownTimeout = app.ShutdownBudget + 30*time.Second

// setPreshutdownTimeout 登记 preshutdownTimeout。mgr 包没有封装这项配置。
func setPreshutdownTimeout(handle windows.Handle) error {
	// 对应 SERVICE_PRESHUTDOWN_INFO，单位毫秒。
	info := struct{ timeout uint32 }{uint32(preshutdownTimeout / time.Millisecond)}
	return windows.ChangeServiceConfig2(handle, windows.SERVICE_CONFIG_PRESHUTDOWN_INFO, (*byte)(unsafe.Pointer(&info)))
}

// connectFailedMessage 说明连接服务管理器失败的原因。登记和删除服务需要完全控制权限，只有提升后的管理员才有。
func connectFailedMessage(err error) string {
	message := fmt.Sprintf("错误：连接 Windows 服务管理器失败: %v", err)
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		message += "\n登记和删除系统服务需要管理员权限，请在“以管理员身份运行”的终端中执行本命令"
	}
	return message
}

// RunInstallOperation 注册 Windows 开机自启服务。
func RunInstallOperation(configFile, workdir string) int {
	dir := workdir
	if dir == "" {
		if wd, err := os.Getwd(); err == nil {
			dir = wd
		}
	}
	dir = filepath.Clean(dir)

	absDir, err := filepath.Abs(dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "错误：无法获取产品目录:", err)
		return 1
	}
	absConfig, err := filepath.Abs(configFile)
	if err != nil {
		fmt.Fprintln(os.Stderr, "错误：无法获取配置文件路径:", err)
		return 1
	}
	if dirInfo, statErr := os.Stat(absDir); statErr != nil || !dirInfo.IsDir() {
		fmt.Fprintln(os.Stderr, "错误：产品目录不存在或不是目录:", absDir)
		return 1
	}
	if cfgInfo, statErr := os.Stat(absConfig); statErr != nil || cfgInfo.IsDir() {
		fmt.Fprintln(os.Stderr, "错误：配置文件不存在或不是有效文件:", absConfig)
		return 1
	}

	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, "错误：无法定位当前可执行文件:", err)
		return 1
	}
	exe, err = filepath.Abs(exe)
	if err != nil {
		fmt.Fprintln(os.Stderr, "错误：无法定位当前可执行文件:", err)
		return 1
	}

	serviceName := productServiceName(absDir)
	args := []string{"--service", "--workdir", absDir, "--config", absConfig}

	m, err := mgr.Connect()
	if err != nil {
		fmt.Fprintln(os.Stderr, connectFailedMessage(err))
		return 1
	}
	defer m.Disconnect()

	if existing, err := findOwnService(absDir, registeredOwner(m)); err == nil {
		fmt.Printf("服务已存在: %s\n", existing)
		return 1
	} else if !errors.Is(err, errServiceNotFound) {
		fmt.Fprintln(os.Stderr, "错误：无法使用服务名 "+serviceName+":", err)
		return 1
	}

	s, err := m.CreateService(serviceName, exe, mgr.Config{
		DisplayName: "procctl: " + filepath.Base(absDir),
		Description: "Process controller for product directory: " + absDir,
		StartType:   mgr.StartAutomatic,
	}, args...)
	if err != nil {
		fmt.Fprintln(os.Stderr, "错误：创建 Windows 服务失败:", err)
		return 1
	}
	defer s.Close()

	// 恢复策略设置失败不影响服务本身可用，只是失去异常退出后的自动拉起，提示后继续。
	recoveryConfigured := true
	err = s.SetRecoveryActions(serviceRecoveryActions(), uint32(serviceFailureResetPeriod/time.Second))
	if err == nil {
		// 初始化失败时服务会报告错误后正常停止，而不是进程崩溃；默认只有崩溃才执行恢复动作。
		err = s.SetRecoveryActionsOnNonCrashFailures(true)
	}
	if err != nil {
		recoveryConfigured = false
		fmt.Fprintln(os.Stderr, "警告：设置服务故障恢复策略失败，控制器异常退出后不会被自动重启:", err)
	}

	if err := setPreshutdownTimeout(s.Handle); err != nil {
		fmt.Fprintln(os.Stderr, "警告：设置关机等待时间失败，系统关机时受管进程可能来不及优雅停止:", err)
	}

	fmt.Printf("已安装开机自启服务: %s\n", serviceName)
	fmt.Printf("产品目录: %s\n", absDir)
	fmt.Printf("配置文件: %s\n", absConfig)
	if recoveryConfigured {
		fmt.Println("故障恢复: 控制器异常退出后由服务管理器自动重启")
	}
	fmt.Println("可使用以下命令启动/停止/查询服务：")
	fmt.Printf("  net start %s\n", serviceName)
	fmt.Printf("  net stop %s\n", serviceName)
	fmt.Printf("  sc query %s\n", serviceName)
	return 0
}

// uninstallStopTimeout 卸载时等待服务停止的时长：服务停止期间要优雅关闭全部受管进程。
const uninstallStopTimeout = app.ShutdownBudget + time.Minute

// serviceStopPollInterval 等待服务停止时查询状态的间隔；测试中可缩短。
var serviceStopPollInterval = 250 * time.Millisecond

// controllableService 是停止服务所需的操作，由 *mgr.Service 实现。
type controllableService interface {
	Control(svc.Cmd) (svc.Status, error)
	Query() (svc.Status, error)
}

// stopService 停止服务并等到它确实停止。返回 nil 表示服务没有在运行。
func stopService(s controllableService, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for requested := false; ; time.Sleep(serviceStopPollInterval) {
		if !requested {
			_, err := s.Control(svc.Stop)
			switch {
			case err == nil:
				requested = true
			case errors.Is(err, windows.ERROR_SERVICE_NOT_ACTIVE):
				return nil
			case errors.Is(err, windows.ERROR_SERVICE_CANNOT_ACCEPT_CTRL):
				// 正在启动或已经在停止：继续等待，启动完成后再次请求停止。
			default:
				return err
			}
		}
		status, err := s.Query()
		if err != nil {
			return fmt.Errorf("查询服务状态失败: %w", err)
		}
		if status.State == svc.Stopped {
			return nil
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("服务在 %s 内没有停止", timeout)
		}
	}
}

// RunUninstallOperation 卸载 Windows 开机自启服务。
func RunUninstallOperation(workdir string) int {
	dir := workdir
	if dir == "" {
		if wd, err := os.Getwd(); err == nil {
			dir = wd
		}
	}
	dir = filepath.Clean(dir)

	absDir, err := filepath.Abs(dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "错误：无法获取产品目录:", err)
		return 1
	}

	m, err := mgr.Connect()
	if err != nil {
		fmt.Fprintln(os.Stderr, connectFailedMessage(err))
		return 1
	}
	defer m.Disconnect()

	// 只卸载登记给本目录的服务：另一个同名目录的产品会使用同一个服务名。
	serviceName, err := findOwnService(absDir, registeredOwner(m))
	if err != nil {
		fmt.Fprintln(os.Stderr, "错误：未卸载任何服务:", err)
		return 1
	}
	s, err := m.OpenService(serviceName)
	if err != nil {
		fmt.Fprintln(os.Stderr, "错误：打开服务失败:", err)
		return 1
	}
	defer s.Close()

	// 服务停止之后才删除：删除运行中的服务只会留下“标记为删除”的登记，控制器与受管进程照常运行，
	// 却会被报告为已卸载。
	if err := stopService(s, uninstallStopTimeout); err != nil {
		fmt.Fprintf(os.Stderr, "错误：停止服务 %s 失败，未卸载: %v\n", serviceName, err)
		return 1
	}
	if err := s.Delete(); err != nil {
		fmt.Fprintln(os.Stderr, "错误：删除 Windows 服务失败:", err)
		return 1
	}

	fmt.Printf("已卸载开机自启服务: %s\n", serviceName)
	return 0
}
