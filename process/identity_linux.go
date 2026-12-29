package process

import (
	"fmt"
	"os"
	"strings"
	"sync"
)

var currentBootID = sync.OnceValue(func() string {
	data, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
})

// bootRelativeCreateTime 返回以“开机标识 + 滴答数”表示的创建时间；无法读取时返回 0，由调用方退回毫秒时间戳。
func bootRelativeCreateTime(pid int) int64 {
	bootID := currentBootID()
	if bootID == "" {
		return 0
	}
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0
	}
	ticks, ok := parseStartTicks(string(stat))
	if !ok {
		return 0
	}
	return bootIdentity(bootID, ticks)
}
