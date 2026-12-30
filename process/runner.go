package process

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"procctl/config"
	"procctl/internal/rollfile"
)

type ProcessExit struct {
	Code int
	Err  error
}

// ProcessHandle 代表一个已启动的进程实例。退出确认以 cmd.Wait 的结果为准，
// 避免通过 PID 存活轮询在 PID 复用时误判或误杀无关进程。
type ProcessHandle struct {
	Generation uint64
	PID        int
	// createTime 是操作系统报告的主进程创建时间，与 PID 一起构成进程身份；0 表示启动时未能读取。
	createTime int64
	cmd        *exec.Cmd
	closers    []io.Closer
	waitOnce   sync.Once
	waitResult ProcessExit
	done       chan struct{}
}

// Done 返回进程退出后关闭的通道，是判断实例是否已退出的唯一权威信号。
func (h *ProcessHandle) Done() <-chan struct{} { return h.done }

func (h *ProcessHandle) Wait() ProcessExit {
	h.waitOnce.Do(func() {
		err := h.cmd.Wait()
		for _, closer := range h.closers {
			if closer != nil {
				_ = closer.Close()
			}
		}
		code := 0
		if err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				code = ee.ExitCode()
			} else {
				code = -1
			}
		}
		h.waitResult = ProcessExit{Code: code, Err: err}
		close(h.done)
	})
	return h.waitResult
}

type ProcessRunner interface {
	Start(spec config.ProcessSpec, generation uint64) (*ProcessHandle, error)
	Terminate(ctx context.Context, spec config.ProcessSpec, handle *ProcessHandle) error
}

type OSProcessRunner struct {
	// registry 用来登记正在执行的 shutdown.command；nil 表示不登记。
	registry *PidRegistry
}

func NewOSProcessRunner() *OSProcessRunner { return &OSProcessRunner{} }

func (r *OSProcessRunner) Start(spec config.ProcessSpec, generation uint64) (*ProcessHandle, error) {
	if spec.Exec.VisibleConsole && runtime.GOOS == "windows" {
		if strings.ContainsAny(spec.Exec.Command, "\r\n") {
			return nil, fmt.Errorf("可见控制台模式禁止命令包含换行符")
		}
		for _, arg := range spec.Exec.Args {
			if strings.ContainsAny(arg, "\r\n") {
				return nil, fmt.Errorf("可见控制台模式禁止参数包含换行符")
			}
		}
		// start 找不到命令时弹出对话框，一直等人点击；外层 cmd 不退出，看上去就像进程正在运行。
		if _, err := findVisibleCommand(spec); err != nil {
			return nil, err
		}
	}
	args := buildSpecCommand(spec)
	if len(args) == 0 || strings.TrimSpace(args[0]) == "" {
		return nil, fmt.Errorf("启动命令为空")
	}
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir = spec.Exec.WorkingDir
	cmd.Env = mergeEnvironment(spec.Exec.Environment)
	setupSysProcAttr(cmd, spec.Exec.VisibleConsole)
	configureVisibleConsoleCommandLine(cmd, spec)
	if !spec.Exec.VisibleConsole {
		configureBatchCommandLine(cmd, spec.Exec.Args)
	}
	// 可见控制台模式由 cmd /c start 创建真实子进程控制台；外层包装进程
	// 的输出不参与显示，避免守护进程的 NUL 句柄覆盖真实控制台输出。
	closers := configureSpecOutput(cmd, spec.Output, spec.Exec.VisibleConsole)
	if err := cmd.Start(); err != nil {
		closeClosers(closers)
		return nil, err
	}
	handle := &ProcessHandle{
		Generation: generation,
		PID:        cmd.Process.Pid,
		createTime: processCreateTime(cmd.Process.Pid),
		cmd:        cmd,
		closers:    closers,
		done:       make(chan struct{}),
	}
	// 保证 Done 通道一定会在进程退出时关闭，即使调用方不主动调用 Wait。
	go handle.Wait()
	return handle, nil
}

func (r *OSProcessRunner) Terminate(ctx context.Context, spec config.ProcessSpec, handle *ProcessHandle) error {
	if handle == nil || handle.PID <= 0 {
		return nil
	}
	if handleExited(handle) {
		return nil
	}
	// shutdown.timeout 是留给实例优雅退出的总时长：配置了 shutdown.command 时由命令执行及其后的
	// 等待共用；未配置时在发出终止信号后等待同样的时长，到期仍未退出才强制终止。
	signalGrace := spec.Shutdown.Timeout
	if spec.Shutdown.Command != "" {
		gracefulDeadline := time.Now().Add(spec.Shutdown.Timeout)
		shutdownCtx, cancel := context.WithTimeout(ctx, spec.Shutdown.Timeout)
		requested := runShutdownCommand(shutdownCtx, spec, r.registry)
		cancel()
		if requested {
			if waitHandleExit(ctx, handle, time.Until(gracefulDeadline)) {
				return nil
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			// 命令阶段已用完优雅时长：发出终止信号后只保留固定的短宽限。
			signalGrace = postCommandSignalGrace
		} else {
			if err := ctx.Err(); err != nil {
				return err
			}
			// 关闭请求没有发出，继续等实例自行退出只会白等：
			// 与未配置 shutdown.command 一样，把优雅时长留给终止信号之后。
			if signalGrace = time.Until(gracefulDeadline); signalGrace < postCommandSignalGrace {
				signalGrace = postCommandSignalGrace
			}
		}
	}

	treeCtx, stopTreeWait := treeWaitContext(ctx, handle, leftoverTreeGrace)
	terminateProcessTree(treeCtx, treeMember{pid: handle.PID, createTime: handle.createTime}, signalGrace)
	stopTreeWait()
	if handleExited(handle) {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if waitHandleExit(ctx, handle, 5*time.Second) {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return fmt.Errorf("进程树在强制终止后仍存活: pid=%d", handle.PID)
}

// runShutdownCommand 执行 shutdown.command 并等待其结束，返回关闭请求是否可能已经送达。
// 只有命令根本没能运行（不存在、无执行权限等）时才返回 false。执行期间登记在 registry 中（可以为 nil）。
func runShutdownCommand(ctx context.Context, spec config.ProcessSpec, registry *PidRegistry) bool {
	cmd := exec.CommandContext(ctx, spec.Shutdown.Command, spec.Shutdown.Args...)
	cmd.Dir = spec.Exec.WorkingDir
	cmd.Env = mergeEnvironment(spec.Exec.Environment)
	// 显式置 nil 由 os/exec 直接绑定 NUL/devnull，避免创建管道导致孙进程继承后阻塞 Wait
	cmd.Stdout = nil
	cmd.Stderr = nil
	prepareHelperCommand(cmd)
	configureBatchCommandLine(cmd, spec.Shutdown.Args)
	// 关闭命令常是脚本，真正发出请求的是它调用的 curl 等客户端：只终止脚本本身，客户端会继续运行，
	// 可能在新实例启动之后才把关闭请求发出去。
	cmd.Cancel = func() error {
		forceKillTree(cmd.Process.Pid)
		return nil
	}
	err := cmd.Start()
	if err == nil {
		registry.RecordShutdownCommand(spec.Name, cmd.Process.Pid)
		err = cmd.Wait()
		registry.RemoveShutdownCommand(spec.Name, cmd.Process.Pid)
	}
	if err == nil {
		return true
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		// 实例已经退出（或控制器正在关闭），没有必要再等：继续运行的关闭命令可能误伤随后启动的新实例。
		slog.Info("实例已退出，不再等待 shutdown.command 结束", "name", spec.Name, "command", spec.Shutdown.Command)
		return true
	}
	if ctx.Err() != nil {
		slog.Warn("shutdown.command 未在限定时间内结束", "name", spec.Name, "command", spec.Shutdown.Command, "err", ctx.Err())
		return true
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		// 命令运行了但以非零状态结束。有些关闭方式本来就如此（例如请求发出后服务端立即断开连接），
		// 不能据此认定关闭请求没有送达，仍按正常流程等待实例退出。
		slog.Warn("shutdown.command 以非零状态结束，仍按 shutdown.timeout 等待实例退出",
			"name", spec.Name, "command", spec.Shutdown.Command, "exitCode", exitErr.ExitCode())
		return true
	}
	slog.Warn("shutdown.command 无法执行，跳过等待，直接发送终止信号",
		"name", spec.Name, "command", spec.Shutdown.Command, "err", err)
	return false
}

func handleExited(handle *ProcessHandle) bool {
	select {
	case <-handle.Done():
		return true
	default:
		return false
	}
}

// waitHandleExit 等待实例退出确认；退出以 cmd.Wait 为准，不依赖 PID 存活状态。
func waitHandleExit(ctx context.Context, handle *ProcessHandle, timeout time.Duration) bool {
	if timeout <= 0 {
		return handleExited(handle)
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-handle.Done():
		return true
	case <-ctx.Done():
		return false
	case <-timer.C:
		return false
	}
}

// visibleConsoleTitle 返回可见控制台的安全窗口标题，剥离换行与引号/百分号等 cmd 元字符。
func visibleConsoleTitle(spec config.ProcessSpec) string {
	title := spec.DisplayName
	if title == "" {
		title = spec.Name
	}
	title = strings.NewReplacer("\r", "", "\n", "", "\"", "'", "%", "_").Replace(title)
	return title
}

// buildSpecCommand 返回启动命令及其参数，用于启动和计算登记指纹。Windows 可见控制台模式下，
// 实际执行的命令行由 configureVisibleConsoleCommandLine 另行构造；这里的形式参与指纹计算，不能随意改动，
// 否则升级后无法识别早期版本登记的实例。
func buildSpecCommand(spec config.ProcessSpec) []string {
	command := spec.Exec.Command
	if spec.Exec.VisibleConsole && runtime.GOOS == "windows" {
		// 与 Java 版保持一致：由 start 创建真实的可见控制台，/wait 让
		// 外层 cmd 持续等待真实进程。批处理文件额外使用 cmd /c call，
		// 确保脚本结束后窗口也退出，从而能立即触发自动重启。
		prefix := []string{"cmd", "/d", "/c", "start", "/wait", visibleConsoleTitle(spec)}
		batch := launchesBatch(spec)
		if batch {
			prefix = append(prefix, "cmd", "/d", "/c", "call")
		}
		result := append(append(prefix, command), spec.Exec.Args...)
		if batch {
			// cmd /c call 在子进程被外部强制关闭时可能仍返回 0；
			// 追加失败哨兵，让 on-failure 策略能识别为异常退出。
			result = append(result, "&", "exit", "/b", "1")
		}
		return result
	}
	return append([]string{command}, spec.Exec.Args...)
}

// quoteCmdArg 为 Windows cmd 参数转义工具，供可见控制台命令行构建使用。
// 在 cmd.exe 解析规则中：双引号内 ^ 不起转义作用，反而会把引号闭合；
// 因此使用 "" 保持成对引号闭合，并用 "^%" 阻断环境变量展开，同时剔除换行符。
func quoteCmdArg(arg string) string {
	cleaned := strings.NewReplacer("\r", "", "\n", "").Replace(arg)
	cleaned = strings.ReplaceAll(cleaned, "\"", "\"\"")
	cleaned = strings.ReplaceAll(cleaned, "%", "\"^%\"")
	return "\"" + cleaned + "\""
}

func isBatchCommand(command string) bool {
	ext := strings.ToLower(filepath.Ext(strings.TrimSpace(command)))
	return ext == ".cmd" || ext == ".bat"
}

// launchesBatch 判断可见控制台模式下 start 实际运行的是不是批处理。
// 命令可以省略扩展名：npm、mvn 等按 PATHEXT 找到的是 .cmd。start 直接运行批处理时用的是 cmd /K，
// 脚本结束后窗口也不关闭，控制器就永远得不到它退出的消息。
func launchesBatch(spec config.ProcessSpec) bool {
	if isBatchCommand(spec.Exec.Command) {
		return true
	}
	resolved, err := findVisibleCommand(spec)
	return err == nil && isBatchCommand(resolved)
}

// findVisibleCommand 返回可见控制台模式下 start 实际运行的文件，查找顺序与它一致：先工作目录，再 PATH。
func findVisibleCommand(spec config.ProcessSpec) (string, error) {
	command := strings.TrimSpace(spec.Exec.Command)
	if !filepath.IsAbs(command) {
		if resolved, err := exec.LookPath(filepath.Join(spec.Exec.WorkingDir, command)); err == nil {
			return resolved, nil
		}
	}
	return exec.LookPath(command)
}

func mergeEnvironment(overrides map[string]string) []string {
	base := os.Environ()
	if len(overrides) == 0 {
		return base
	}
	windows := runtime.GOOS == "windows"
	index := func(key string) string {
		if windows {
			return strings.ToUpper(key)
		}
		return key
	}
	values := make(map[string]string, len(base)+len(overrides))
	display := make(map[string]string, len(values))
	for _, item := range base {
		// Windows 用 "=C:=C:\dir" 这样的变量记录各盘的当前目录，变量名本身以等号开头。
		pos := strings.IndexByte(item, '=')
		if windows && pos == 0 {
			pos = strings.IndexByte(item[1:], '=') + 1
		}
		if pos < 0 || (windows && pos == 0) {
			continue
		}
		key := item[:pos]
		idx := index(key)
		display[idx] = key
		values[idx] = item[pos+1:]
	}
	overrideKeys := make(map[string]string, len(overrides))
	for key, value := range overrides {
		idx := index(key)
		if existing, ok := overrideKeys[idx]; ok && existing != key {
			// Windows 下环境变量键不区分大小写：overrides 内部仅大小写不同的重复键，
			// 后写入者覆盖前者，最终结果受 map 迭代顺序影响，属配置错误。
			slog.Warn("环境变量键仅大小写不同，后者将覆盖前者", "previous", existing, "current", key)
		}
		overrideKeys[idx] = key
		display[idx] = key
		values[idx] = value
	}
	result := make([]string, 0, len(values))
	for idx, value := range values {
		result = append(result, display[idx]+"="+value)
	}
	sort.Strings(result)
	return result
}

func configureSpecOutput(cmd *exec.Cmd, output config.OutputSpec, visibleConsole bool) []io.Closer {
	if visibleConsole && runtime.GOOS == "windows" {
		// 外层 cmd 的输出按 Java 版处理为丢弃（置 nil 由 os/exec 绑定 NUL，不建立管道）；
		// start 创建的真实子进程会获得自己的控制台标准句柄。
		cmd.Stdout = nil
		cmd.Stderr = nil
		return nil
	}
	if !output.Redirect {
		cmd.Stdout = nil
		cmd.Stderr = nil
		return nil
	}
	var closers []io.Closer
	// 未配置路径或文件无法打开时必须返回 nil 接口，由 os/exec 直接绑定空设备。
	// 不能返回 io.Discard：os/exec 会为非 *os.File 的 writer 建立管道和拷贝协程，
	// cmd.Wait 要等管道写端全部关闭才返回；只要实例留下一个继承了该句柄的子进程，
	// 主进程退出就永远得不到确认，Supervisor 既不会记录退出也不会重启。
	open := func(path string) io.Writer {
		if path == "" {
			return nil
		}
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			slog.Warn("创建输出目录失败，该路输出将被丢弃", "path", path, "err", err)
			return nil
		}
		if err := rotateOutputFile(path, output.MaxSize, output.MaxBackups); err != nil {
			// 归档失败不影响启动：继续追加到原文件，不丢输出。
			slog.Warn("归档输出文件失败，继续追加到原文件", "path", path, "err", err)
		}
		file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
		if err != nil {
			slog.Warn("打开输出文件失败，该路输出将被丢弃", "path", path, "err", err)
			return nil
		}
		closers = append(closers, file)
		return file
	}
	cmd.Stdout = open(output.StdoutFile)
	if output.RedirectErrorToStdout {
		cmd.Stderr = cmd.Stdout
	} else {
		cmd.Stderr = open(output.StderrFile)
	}
	return closers
}

// rotateOutputFile 在实例启动前归档已达到 maxSize 的输出文件：当前文件成为第 1 个归档，
// 已有归档依次后移，超出 maxBackups 的删除。maxSize 为 0 表示不归档。
//
// 归档只发生在启动实例时。输出文件由受管进程直接持有（不经控制器转发，控制器崩溃或重启不影响
// 受管进程的输出），运行期间控制器无法替它切换文件。
func rotateOutputFile(path string, maxSize int64, maxBackups int) error {
	if maxSize <= 0 {
		return nil
	}
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if info.IsDir() || info.Size() < maxSize {
		return nil
	}
	if err := rollfile.Rotate(path, maxBackups); err != nil {
		return err
	}
	slog.Info("输出文件已归档", "path", path, "size", info.Size(), "archive", rollfile.ArchiveName(path, 1))
	return nil
}

func closeClosers(closers []io.Closer) {
	for _, closer := range closers {
		if closer != nil {
			_ = closer.Close()
		}
	}
}
