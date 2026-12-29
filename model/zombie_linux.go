package model

import (
	"os"
	"strconv"
)

// IsZombie 判断进程是否已经退出、只是还没有被父进程回收。
//
// 僵尸进程不占端口和文件，也无法再被终止，但仍然占着 PID、能接收信号。孤儿进程通常由 init 立即回收；
// 容器中的 1 号进程往往不做这件事（procctl 自己、sleep、tail -f 等），它们就会一直留着。
func IsZombie(pid int) bool {
	if pid <= 0 {
		return false
	}
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	return err == nil && statShowsExited(string(stat))
}
