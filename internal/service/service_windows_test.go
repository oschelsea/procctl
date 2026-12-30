//go:build windows

package service

import (
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc/mgr"
)

// serviceCommandLine 按 mgr.CreateService 的方式拼出服务登记的命令行。
func serviceCommandLine(exe string, args ...string) string {
	line := syscall.EscapeArg(exe)
	for _, arg := range args {
		line += " " + syscall.EscapeArg(arg)
	}
	return line
}

func TestWorkdirFromServiceCommandLine(t *testing.T) {
	for _, dir := range []string{`D:\products\app`, `D:\my products\app one`} {
		line := serviceCommandLine(dir+`\procctl.exe`, "--service", "--workdir", dir, "--config", dir+`\processes.yml`)
		got, ok := workdirFromServiceCommandLine(line)
		if !ok || got != dir {
			t.Fatalf("workdirFromServiceCommandLine(%q) = %q, %v; want %q", line, got, ok, dir)
		}
	}
	if got, ok := workdirFromServiceCommandLine(`"C:\x\procctl.exe" --service --workdir=D:\app`); !ok || got != `D:\app` {
		t.Fatalf("--workdir=value form = %q, %v", got, ok)
	}
	if _, ok := workdirFromServiceCommandLine(`C:\Windows\System32\svchost.exe -k netsvcs -p`); ok {
		t.Fatal("a service that is not a procctl product service has no product directory")
	}
}

// 查询只申请只读权限：对系统自带服务应能读到命令行，对不存在的服务返回 false。
func TestQueryServiceCommandLine(t *testing.T) {
	if _, ok := queryServiceCommandLine("procctl-no-such-service-for-test"); ok {
		t.Fatal("a non-existent service must not be reported as registered")
	}
	line, ok := queryServiceCommandLine("EventLog")
	if !ok {
		t.Skip("当前环境无权查询系统服务配置")
	}
	if !strings.Contains(strings.ToLower(line), "svchost") {
		t.Fatalf("EventLog command line = %q, want svchost", line)
	}
}

func TestLookupRegistrationForUnregisteredDirectory(t *testing.T) {
	if registration, ok := LookupRegistration(t.TempDir()); ok {
		t.Fatalf("temporary directory should not be registered as a service: %+v", registration)
	}
}

// 恢复动作必须全部是“重启服务”：列表用尽后服务管理器会重复最后一项，
// 其中任何一项是 NoAction 都会让控制器在若干次失败后不再被拉起。
func TestServiceRecoveryActionsAlwaysRestart(t *testing.T) {
	actions := serviceRecoveryActions()
	if len(actions) == 0 {
		t.Fatal("no recovery actions configured")
	}
	var previous time.Duration
	for i, action := range actions {
		if action.Type != mgr.ServiceRestart {
			t.Fatalf("action %d is not a service restart: %+v", i, action)
		}
		if action.Delay <= 0 || action.Delay < previous {
			t.Fatalf("action %d delay %s should be positive and not shorter than the previous one (%s)", i, action.Delay, previous)
		}
		previous = action.Delay
	}
	if serviceFailureResetPeriod < actions[len(actions)-1].Delay {
		t.Fatalf("failure count would reset (%s) before the last retry delay (%s) elapses", serviceFailureResetPeriod, previous)
	}
}

// 安装与卸载据此判断服务名是否已被占用：只有确实不存在才能当作可用，无权查看不能当成不存在。
func TestRegisteredOwnerDistinguishesMissingFromInaccessible(t *testing.T) {
	handle, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		t.Skip("当前环境无权连接服务管理器")
	}
	m := &mgr.Mgr{Handle: handle}
	defer m.Disconnect()
	owner := registeredOwner(m)
	if dir, exists, err := owner("procctl-no-such-service-for-test"); dir != "" || exists || err != nil {
		t.Errorf("missing service = %q, %v, %v", dir, exists, err)
	}
	// 非管理员打不开系统服务，得到错误；管理员能读到它的命令行，其中没有产品目录。
	if dir, exists, err := owner("EventLog"); dir != "" || (!exists && err == nil) {
		t.Errorf("system service = %q, %v, %v", dir, exists, err)
	}
}

// 登记和删除服务需要管理员权限：只显示系统的“拒绝访问”，看不出该怎么办。
func TestConnectFailedMessage(t *testing.T) {
	if got := connectFailedMessage(windows.ERROR_ACCESS_DENIED); !strings.Contains(got, "以管理员身份运行") {
		t.Errorf("message = %q", got)
	}
	if got := connectFailedMessage(windows.ERROR_SERVICE_DISABLED); strings.Contains(got, "管理员") || !strings.Contains(got, windows.ERROR_SERVICE_DISABLED.Error()) {
		t.Errorf("message = %q", got)
	}
}
