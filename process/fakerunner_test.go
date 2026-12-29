package process

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"procctl/config"
)

// fakeRunner 在内存中模拟进程：不创建操作系统进程，退出时机与退出码由测试决定。
// 重启策略、依赖编排等只取决于"何时启动、以什么码退出"的逻辑用它验证，既快又没有时序抖动。
type fakeRunner struct {
	mu        sync.Mutex
	events    []string
	live      map[string]*fakeInstance
	startErr  func(name string, generation uint64) error
	onStart   func(name string, generation uint64) (exitCode int, exitNow bool)
	terminate func(name string) error
	// graceful 在 terminate 之前执行，代表优雅停止的过程；ctx 被取消即优雅停止被中断、改为强制终止。
	graceful func(ctx context.Context, name string) error
}

type fakeInstance struct {
	exit chan int
	once sync.Once
}

func (i *fakeInstance) finish(code int) { i.once.Do(func() { i.exit <- code }) }

func newFakeRunner() *fakeRunner { return &fakeRunner{live: map[string]*fakeInstance{}} }

func (r *fakeRunner) record(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, fmt.Sprintf(format, args...))
}

func (r *fakeRunner) Start(spec config.ProcessSpec, generation uint64) (*ProcessHandle, error) {
	if r.startErr != nil {
		if err := r.startErr(spec.Name, generation); err != nil {
			return nil, err
		}
	}
	instance := &fakeInstance{exit: make(chan int, 1)}
	handle := &ProcessHandle{Generation: generation, PID: nonexistentPID, done: make(chan struct{})}
	// 占住 waitOnce 直到实例"退出"：Supervisor 调用的 Wait 会一直阻塞到那时，与真实进程一致。
	occupied := make(chan struct{})
	go handle.waitOnce.Do(func() {
		close(occupied)
		code := <-instance.exit
		handle.waitResult = ProcessExit{Code: code}
		if code != 0 {
			handle.waitResult.Err = fmt.Errorf("exit status %d", code)
		}
		close(handle.done)
	})
	<-occupied
	r.mu.Lock()
	r.events = append(r.events, "start "+spec.Name)
	r.live[spec.Name] = instance
	r.mu.Unlock()
	if r.onStart != nil {
		if code, exitNow := r.onStart(spec.Name, generation); exitNow {
			instance.finish(code)
		}
	}
	return handle, nil
}

func (r *fakeRunner) Terminate(ctx context.Context, spec config.ProcessSpec, _ *ProcessHandle) error {
	r.record("stop %s", spec.Name)
	if r.graceful != nil {
		if err := r.graceful(ctx, spec.Name); err != nil {
			return err
		}
	}
	if r.terminate != nil {
		if err := r.terminate(spec.Name); err != nil {
			return err
		}
	}
	r.exit(spec.Name, 1)
	return nil
}

// exit 让 name 当前的实例以 code 退出。
func (r *fakeRunner) exit(name string, code int) {
	r.mu.Lock()
	instance := r.live[name]
	r.mu.Unlock()
	if instance != nil {
		instance.finish(code)
	}
}

func (r *fakeRunner) log() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.events, ", ")
}

func (r *fakeRunner) started(name string) bool {
	return strings.Contains(", "+r.log()+",", ", start "+name+",")
}

func (r *fakeRunner) resetLog() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = nil
}

// probeFunc 用函数实现 HealthProber；spec.Address 用作进程标识。
type probeFunc func(spec config.HealthSpec) error

func (f probeFunc) Probe(_ context.Context, spec config.HealthSpec) error { return f(spec) }

func fakeSpec(name string, dependencies ...string) config.ProcessSpec {
	return config.ProcessSpec{
		Name: name, Enabled: true, AutoStart: true, Dependencies: dependencies,
		Exec: config.ExecSpec{Command: "fake"},
		Restart: config.RestartSpec{
			Policy: config.RestartOnFailure, MaxAttempts: -1, InitialDelay: 5 * time.Millisecond,
			MaxDelay: 5 * time.Millisecond, Multiplier: 1, ResetAfter: time.Hour,
		},
		Health:   config.HealthSpec{Type: config.HealthDisabled},
		Shutdown: config.ShutdownSpec{Timeout: time.Second},
	}
}

func fakeHealth(id string) config.HealthSpec {
	return config.HealthSpec{
		Type: config.HealthTCP, Address: id + ":1", Interval: 5 * time.Millisecond, Timeout: time.Second, FailureThreshold: 3,
	}
}

func testCtx(t *testing.T, timeout time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	t.Cleanup(cancel)
	return ctx
}

func fakeSupervisor(t *testing.T, spec config.ProcessSpec, runner *fakeRunner, prober HealthProber) *ProcessSupervisor {
	t.Helper()
	s := NewProcessSupervisor(spec, runner, prober, nil)
	t.Cleanup(func() {
		runner.mu.Lock()
		runner.terminate = nil
		runner.mu.Unlock()
		if err := s.Close(testCtx(t, 10*time.Second)); err != nil {
			t.Errorf("close %s: %v", spec.Name, err)
		}
	})
	return s
}

// fakeController 用 fakeRunner 替换控制器内的全部 supervisor。
func fakeController(t *testing.T, runner *fakeRunner, prober HealthProber, specs ...config.ProcessSpec) *Controller {
	t.Helper()
	c, err := NewController(specs, nil)
	if err != nil {
		t.Fatal(err)
	}
	c.newSupervisor = func(spec config.ProcessSpec) *ProcessSupervisor {
		return NewProcessSupervisor(spec, runner, prober, nil)
	}
	for name, spec := range c.specs {
		if err := c.supervisors[name].Close(testCtx(t, 5*time.Second)); err != nil {
			t.Fatal(err)
		}
		c.supervisors[name] = c.newSupervisor(spec)
	}
	t.Cleanup(func() { c.Shutdown(testCtx(t, 20*time.Second)) })
	return c
}

func requireAllOK(t *testing.T, results []ProcessOperationResult) {
	t.Helper()
	for _, result := range results {
		if result.Err != nil {
			t.Fatalf("%s: %v", result.Name, result.Err)
		}
	}
}

var errFakeStart = errors.New("无法创建进程")
