package process

import (
	"context"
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

type OSProcessRunner struct{}

func NewOSProcessRunner() *OSProcessRunner { return &OSProcessRunner{} }

func (r *OSProcessRunner) Start(spec config.ProcessSpec, generation uint64) (*ProcessHandle, error) {
	args := buildSpecCommand(spec)
	if len(args) == 0 || strings.TrimSpace(args[0]) == "" {
		return nil, fmt.Errorf("启动命令为空")
	}
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir = spec.Exec.WorkingDir
	cmd.Env = mergeEnvironment(spec.Exec.Environment)
	setupSysProcAttr(cmd)
	closers := configureSpecOutput(cmd, spec.Output)
	if err := cmd.Start(); err != nil {
		closeClosers(closers)
		return nil, err
	}
	handle := &ProcessHandle{
		Generation: generation,
		PID:        cmd.Process.Pid,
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
	if spec.Shutdown.Command != "" {
		gracefulDeadline := time.Now().Add(spec.Shutdown.Timeout)
		shutdownCtx, cancel := context.WithTimeout(ctx, spec.Shutdown.Timeout)
		cmd := exec.CommandContext(shutdownCtx, spec.Shutdown.Command, spec.Shutdown.Args...)
		cmd.Dir = spec.Exec.WorkingDir
		cmd.Env = mergeEnvironment(spec.Exec.Environment)
		cmd.Stdout = io.Discard
		cmd.Stderr = io.Discard
		_ = cmd.Run()
		cancel()
		if waitHandleExit(ctx, handle, time.Until(gracefulDeadline)) {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}

	killProcessTreeByPid(handle.PID)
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

func buildSpecCommand(spec config.ProcessSpec) []string {
	command := spec.Exec.Command
	if spec.Exec.VisibleConsole && runtime.GOOS == "windows" {
		title := spec.DisplayName
		if title == "" {
			title = spec.Name
		}
		result := []string{"cmd", "/c", "start", "/wait", "\"" + title + "\"", quoteCmdArg(command)}
		for _, arg := range spec.Exec.Args {
			result = append(result, quoteCmdArg(arg))
		}
		return result
	}
	return append([]string{command}, spec.Exec.Args...)
}

// quoteCmdArg 为 cmd /c start 命令行中的命令/参数加引号并转义内部引号，
// 防止参数中的 & | < > 等字符被 cmd 二次解释导致命令注入或参数解析错乱。
// 注意：cmd 中 %VAR% 环境变量展开在引号内仍会生效，属 cmd 固有语义。
func quoteCmdArg(arg string) string {
	return "\"" + strings.ReplaceAll(arg, "\"", "^\"") + "\""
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
		pos := strings.IndexByte(item, '=')
		if pos < 0 {
			continue
		}
		key := item[:pos]
		idx := index(key)
		display[idx] = key
		values[idx] = item[pos+1:]
	}
	for key, value := range overrides {
		idx := index(key)
		if existing, ok := display[idx]; ok && existing != key {
			// Windows 下环境变量键不区分大小写：仅大小写不同的重复键，
			// 后写入者覆盖前者，最终结果受 map 迭代顺序影响，属配置错误。
			slog.Warn("环境变量键仅大小写不同，后者将覆盖前者", "previous", existing, "current", key)
		}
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

func configureSpecOutput(cmd *exec.Cmd, output config.OutputSpec) []io.Closer {
	if !output.Redirect {
		cmd.Stdout = io.Discard
		cmd.Stderr = io.Discard
		return nil
	}
	var closers []io.Closer
	open := func(path string) io.Writer {
		if path == "" {
			return io.Discard
		}
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			slog.Warn("创建输出目录失败", "path", path, "err", err)
			return io.Discard
		}
		file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
		if err != nil {
			slog.Warn("打开输出文件失败", "path", path, "err", err)
			return io.Discard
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

func closeClosers(closers []io.Closer) {
	for _, closer := range closers {
		if closer != nil {
			_ = closer.Close()
		}
	}
}
