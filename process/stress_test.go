package process

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"procctl/config"
)

// exclusiveRunner 检查同一进程的两个实例从不同时存在。
type exclusiveRunner struct {
	*fakeRunner
	mu       sync.Mutex
	last     map[string]*ProcessHandle
	overlaps atomic.Int32
	starts   atomic.Int32
}

func (r *exclusiveRunner) Start(spec config.ProcessSpec, generation uint64) (*ProcessHandle, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if previous := r.last[spec.Name]; previous != nil {
		select {
		case <-previous.Done():
		default:
			r.overlaps.Add(1)
		}
	}
	handle, err := r.fakeRunner.Start(spec, generation)
	if err == nil {
		r.last[spec.Name] = handle
		r.starts.Add(1)
	}
	return handle, err
}

func newExclusiveRunner(startFailure, stopFailure float64) *exclusiveRunner {
	runner := &exclusiveRunner{fakeRunner: newFakeRunner(), last: map[string]*ProcessHandle{}}
	runner.startErr = func(string, uint64) error {
		if rand.Float64() < startFailure {
			return errFakeStart
		}
		return nil
	}
	runner.terminate = func(string) error {
		time.Sleep(time.Duration(rand.Intn(3)) * time.Millisecond)
		if rand.Float64() < stopFailure {
			return errors.New("无法终止")
		}
		return nil
	}
	return runner
}

func (r *exclusiveRunner) verify(t *testing.T) {
	t.Helper()
	if n := r.overlaps.Load(); n > 0 {
		t.Errorf("%d starts happened while the previous instance was still running", n)
	}
	if r.starts.Load() < 20 {
		t.Errorf("only %d starts, the test exercised almost nothing", r.starts.Load())
	}
}

const stressDuration = 1500 * time.Millisecond

// 任意交错的启动、停止、重启、崩溃、启动失败、停止失败与健康状态变化之下：
// 每个请求都有答复、同一时刻至多一个实例，并且最后仍能正常启动和停止。
func TestSupervisorUnderRandomOperations(t *testing.T) {
	for _, policy := range []config.RestartPolicy{config.RestartOnFailure, config.RestartAlways, config.RestartNever} {
		for _, healthy := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/health=%v", policy, !healthy), func(t *testing.T) {
				t.Parallel()
				runner := newExclusiveRunner(0.1, 0.1)
				spec := fakeSpec("app")
				spec.Restart.Policy = policy
				var prober HealthProber
				if !healthy {
					spec.Health = fakeHealth("app")
					spec.Health.FailureThreshold = 1
					prober = probeFunc(func(config.HealthSpec) error {
						if rand.Intn(4) == 0 {
							return errors.New("unhealthy")
						}
						return nil
					})
				}
				s := NewProcessSupervisor(spec, runner, prober, nil)
				t.Cleanup(func() { _ = s.Close(testCtx(t, 10*time.Second)) })

				operations := map[string]func(context.Context) error{"start": s.Start, "stop": s.Stop, "restart": s.Restart}
				deadline := time.Now().Add(stressDuration)
				var wg sync.WaitGroup
				for name, operation := range operations {
					for range 2 {
						wg.Go(func() {
							for time.Now().Before(deadline) {
								ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
								if err := operation(ctx); errors.Is(err, context.DeadlineExceeded) {
									t.Errorf("%s was never answered; state %+v", name, s.Snapshot())
								}
								cancel()
								time.Sleep(time.Duration(rand.Intn(4)) * time.Millisecond)
							}
						})
					}
				}
				wg.Go(func() {
					for time.Now().Before(deadline) {
						runner.exit("app", rand.Intn(2))
						time.Sleep(time.Duration(rand.Intn(10)) * time.Millisecond)
					}
				})
				wg.Wait()

				// 停止偶尔会按设定失败，重试后必须能停下。
				ctx := testCtx(t, 20*time.Second)
				for s.Stop(ctx) != nil && ctx.Err() == nil {
				}
				if got := s.Snapshot(); got.Phase != PhaseStopped || got.PID > 0 || got.DesiredState != DesiredDown {
					t.Errorf("state after the final stop = %+v", got)
				}
				for s.Start(ctx) != nil && ctx.Err() == nil {
				}
				if got := s.Snapshot(); got.DesiredState != DesiredUp || got.Generation == 0 {
					t.Errorf("state after the final start = %+v", got)
				}
				runner.verify(t)
			})
		}
	}
}

// 控制器层：全局操作、单进程操作与配置重载并发执行时没有死锁，依赖顺序始终成立，关闭后不留实例。
func TestControllerUnderRandomOperations(t *testing.T) {
	runner := newExclusiveRunner(0.05, 0.05)
	specs := []config.ProcessSpec{fakeSpec("db"), fakeSpec("cache", "db"), fakeSpec("api", "db", "cache"), fakeSpec("web", "api")}
	c, err := NewController(specs, nil)
	if err != nil {
		t.Fatal(err)
	}
	c.newSupervisor = func(spec config.ProcessSpec) *ProcessSupervisor {
		return NewProcessSupervisor(spec, runner, nil, nil)
	}
	for name, spec := range c.specs {
		_ = c.supervisors[name].Close(testCtx(t, 5*time.Second))
		c.supervisors[name] = c.newSupervisor(spec)
	}

	names := []string{"db", "cache", "api", "web"}
	check := func(operation string, ctx context.Context, results []ProcessOperationResult) {
		for _, result := range results {
			if errors.Is(result.Err, context.DeadlineExceeded) {
				t.Errorf("%s %s was never answered: %v", operation, result.Name, result.Err)
			}
		}
		if ctx.Err() != nil {
			t.Errorf("%s used up its budget", operation)
		}
	}
	single := func(operation string, ctx context.Context, err error) {
		check(operation, ctx, []ProcessOperationResult{{Err: err}})
	}
	operations := map[string]func(context.Context){
		"start":     func(ctx context.Context) { single("start", ctx, c.StartProcess(ctx, names[rand.Intn(4)])) },
		"stop":      func(ctx context.Context) { single("stop", ctx, c.StopProcess(ctx, names[rand.Intn(4)])) },
		"restart":   func(ctx context.Context) { single("restart", ctx, c.RestartProcess(ctx, names[rand.Intn(4)])) },
		"start-all": func(ctx context.Context) { check("start-all", ctx, c.StartAll(ctx)) },
		"stop-all":  func(ctx context.Context) { check("stop-all", ctx, c.StopAll(ctx)) },
		"reload": func(ctx context.Context) {
			next := make([]config.ProcessSpec, 0, len(specs))
			for _, spec := range specs {
				if spec.Name == "web" && rand.Intn(3) == 0 {
					continue
				}
				if rand.Intn(3) == 0 {
					spec.DisplayName = fmt.Sprint("v", rand.Intn(100))
				}
				next = append(next, spec)
			}
			if _, err := c.Reload(ctx, next); err != nil && errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("reload: %v", err)
			}
		},
		"snapshots": func(context.Context) { _ = c.Snapshots() },
	}
	deadline := time.Now().Add(2 * stressDuration)
	var wg sync.WaitGroup
	for _, operation := range operations {
		wg.Go(func() {
			for time.Now().Before(deadline) {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				operation(ctx)
				cancel()
				time.Sleep(time.Duration(rand.Intn(8)) * time.Millisecond)
			}
		})
	}
	wg.Go(func() {
		for time.Now().Before(deadline) {
			runner.exit(names[rand.Intn(4)], 1)
			time.Sleep(time.Duration(rand.Intn(15)) * time.Millisecond)
		}
	})
	wg.Wait()

	runner.fakeRunner.mu.Lock()
	runner.terminate, runner.startErr = nil, nil
	runner.fakeRunner.mu.Unlock()
	ctx := testCtx(t, 30*time.Second)
	requireAllOK(t, c.StopAll(ctx))
	runner.resetLog()
	if _, err := c.Reload(ctx, specs); err != nil {
		t.Fatal(err)
	}
	requireAllOK(t, c.StartAll(ctx))
	log := ", " + runner.log() + ","
	for _, pair := range [][2]string{{"db", "cache"}, {"cache", "api"}, {"api", "web"}} {
		before, after := strings.Index(log, ", start "+pair[0]+","), strings.Index(log, ", start "+pair[1]+",")
		if before < 0 || after < before {
			t.Errorf("%s must start before %s: %s", pair[0], pair[1], log)
		}
	}
	c.Shutdown(ctx)
	for name, handle := range runner.last {
		select {
		case <-handle.Done():
		default:
			t.Errorf("%s is still running after shutdown", name)
		}
	}
	runner.verify(t)
}
