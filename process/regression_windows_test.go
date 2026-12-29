//go:build windows

package process

import (
	"os"
	"reflect"
	"sort"
	"testing"
	"time"
)

// 可见控制台模式下，目标进程解析到的参数必须与配置逐字一致：不粘连、不拆分，也不被 cmd 解释。
func TestVisibleConsoleArgumentsSurviveCmd(t *testing.T) {
	args := []string{`C:\my data\`, "--port", "8080", `C:\a b\%PATH%\`, `say \"hi\" \\`, `a&b\`, `100%`, `plain\`, "",
		`a"&echo injected`, `x|y>z<w`, "(p)^!", `"`, `""`, "/b", "tab\there", `中文 参数\`}
	spec, report := ioSpec(t, "dump", args...)
	requireNoError(t, runVisibleConsole(t, spec))
	if got := readReport(t, report).Args; !reflect.DeepEqual(got, args) {
		t.Fatalf("target receives %q\nwant            %q", got, args)
	}
}

// 父 PID 会过期：进程树只能包含确实由 root 及其子孙创建的进程。
func TestDescendantsAreConfirmedByCreateTime(t *testing.T) {
	children := map[int][]int{10: {11, 12, 13, 16, 17}, 13: {14, 15}, 15: {10, 13}}
	created := map[int]int64{10: 1000, 11: 500, 12: 1000, 13: 1500, 14: 1400, 15: 1600, 16: 2500, 17: 0}
	collect := func(roots ...treeMember) []int {
		pids := []int{}
		members, strangers := descendantsOf(roots, children, func(pid int) int64 { return created[pid] })
		if !strangers {
			t.Error("processes that merely share a parent PID were not reported")
		}
		for _, member := range members {
			if member.createTime != created[member.pid] {
				t.Errorf("identity of %d = %d", member.pid, member.createTime)
			}
			pids = append(pids, member.pid)
		}
		sort.Ints(pids)
		return pids
	}
	expect := func(name string, got, want []int) {
		t.Helper()
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: descendants = %v, want %v", name, got, want)
		}
	}
	root := treeMember{pid: 10, createTime: 1000}
	// 11、14 早于各自的"父进程"，是该 PID 以前的主人留下的；17 读不到创建时间，无法确认。
	expect("live root", collect(root), []int{12, 13, 15, 16})
	expect("known member as an extra root", collect(root, treeMember{pid: 13, createTime: 1500}), []int{12, 15, 16})
	expect("unknown root identity", collect(treeMember{pid: 10}), []int{})
	created[10] = 0
	expect("exited root", collect(root), []int{12, 13, 15, 16})
	created[10] = 2000
	expect("root PID reused at 2000", collect(root), []int{12, 13, 15})

	// 没有外来进程的普通进程树。
	members, strangers := descendantsOf([]treeMember{root}, map[int][]int{10: {12, 13}}, func(pid int) int64 { return map[int]int64{10: 1000, 12: 1000, 13: 1500}[pid] })
	if len(members) != 2 || strangers {
		t.Errorf("ordinary tree: %v, strangers = %v", members, strangers)
	}
}

// 用真实进程核对：父 PID 指向 root、但比 root 更早创建的进程不属于它的进程树，终止 root 时不受影响。
func TestTerminateProcessTreeSparesForeignChild(t *testing.T) {
	spec, pidFile := orphanSpec(t, "foreign-child")
	spec.Exec.Environment["GO_HELPER_ACTION"] = "spawn_child"
	handle := startIO(t, spec)
	for deadline := time.Now().Add(waitLimit); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if data, err := os.ReadFile(pidFile); err == nil && len(data) > 0 {
			break
		}
	}
	child := newTreeMember(readChildPid(t, pidFile))
	// 把该子进程当作 root 的 PID 的前一个主人留下的：root 登记为在它之后才创建。
	root := treeMember{pid: handle.PID, createTime: child.createTime + 1}
	if members, strangers := collectDescendants(root); len(members) != 0 || !strangers {
		t.Fatalf("members = %v, strangers = %v", members, strangers)
	}
	terminateProcessTree(testCtx(t, waitLimit), root, 100*time.Millisecond)
	if !child.alive() {
		t.Fatal("a process that does not belong to the tree was terminated")
	}
}
