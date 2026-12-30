package process

import (
	"crypto/sha256"
	"encoding/binary"
	"runtime"
	"strconv"
	"strings"

	gopsprocess "github.com/shirou/gopsutil/v4/process"
)

// 进程身份 = PID + 创建时间。PID 会被系统复用，而同一 PID 上创建时间也相同的只可能是当初那个进程。
//
// 创建时间必须在进程的整个生命周期内不变。Windows 与 macOS 报告的是进程创建时记下的时刻，满足这一点；
// Linux 只提供“开机后第几个时钟滴答”，按墙上时钟换算要加上开机时刻，而开机时刻是用当前系统时钟反推的：
// 系统时钟一旦被校正（开机后才完成对时、虚拟机恢复后校时、手工改时间），同一个进程换算出来的创建时间就变了，
// 会被当成“PID 已被复用”，从此停不掉，也不会被清理。因此 Linux 上用不受时钟影响的“开机标识 + 滴答数”。

// bootIdentityFlag 标记以“开机标识 + 滴答数”表示的创建时间；毫秒时间戳远小于它。
const bootIdentityFlag = int64(1) << 62

const (
	bootTickBits = 36 // 滴答数每秒 100 个，36 位可以表示二十年以上
	bootHashBits = 26
)

// bootIdentity 把开机标识与启动后的滴答数合成为一个创建时间：同一次开机内按先后可比较，不同次开机互不相同。
func bootIdentity(bootID string, ticks uint64) int64 {
	digest := sha256.Sum256([]byte(bootID))
	hash := binary.BigEndian.Uint64(digest[:8]) >> (64 - bootHashBits)
	return bootIdentityFlag | int64(hash<<bootTickBits) | int64(ticks&(1<<bootTickBits-1))
}

func isBootIdentity(createTime int64) bool { return createTime&bootIdentityFlag != 0 }

// parseStartTicks 从 /proc/<pid>/stat 的内容中取出进程启动时的滴答数（第 22 个字段）。
// 第 2 个字段是括号中的命令名，可以包含空格和括号，因此从最后一个右括号之后开始数。
func parseStartTicks(stat string) (uint64, bool) {
	end := strings.LastIndexByte(stat, ')')
	if end < 0 {
		return 0, false
	}
	fields := strings.Fields(stat[end+1:]) // 从第 3 个字段开始
	if len(fields) < 20 {
		return 0, false
	}
	ticks, err := strconv.ParseUint(fields[19], 10, 64)
	return ticks, err == nil
}

// processCreateTime 返回进程的创建时间；进程不存在或无法读取时返回 0。
// 只用来确认身份和比较先后，不能当作时间戳使用（见 bootIdentity）。
func processCreateTime(pid int) int64 {
	if pid <= 0 {
		return 0
	}
	if identity := bootRelativeCreateTime(pid); identity != 0 {
		return identity
	}
	return wallClockCreateTime(pid)
}

// wallClockCreateTime 返回以毫秒时间戳表示的进程创建时间；进程不存在或无法读取时返回 0。
func wallClockCreateTime(pid int) int64 {
	proc, err := gopsprocess.NewProcess(int32(pid))
	if err != nil {
		return 0
	}
	createTime, err := proc.CreateTime()
	if err != nil || createTime <= 0 {
		return createTimeWithoutAccess(pid)
	}
	return createTime
}

// CreateTimeMillis 返回以毫秒时间戳表示的进程创建时间；进程不存在或无法读取时返回 0。
// 用于和文件中记录的时刻比较先后；确认进程身份要用注册表（见 PidRegistry）。
func CreateTimeMillis(pid int) int64 {
	if pid <= 0 {
		return 0
	}
	return wallClockCreateTime(pid)
}

// currentCreateTime 返回 pid 当前的创建时间，表示方式与 recorded 一致，供两者比较：
// 早期版本在 Linux 上登记的是毫秒时间戳，升级后仍要能认出它们。
func currentCreateTime(pid int, recorded int64) int64 {
	current := processCreateTime(pid)
	if isBootIdentity(current) && !isBootIdentity(recorded) {
		return wallClockCreateTime(pid)
	}
	return current
}

// sameCreateTime 判断登记的创建时间与当前读取到的是否属于同一个进程。
// 只有 Linux 上的毫秒时间戳需要容差：它由取整到秒的开机时刻换算，同一个进程前后两次读取可能相差 1 秒。
func sameCreateTime(recorded, actual int64) bool {
	delta := recorded - actual
	if delta < 0 {
		delta = -delta
	}
	if runtime.GOOS == "linux" && !isBootIdentity(recorded) && !isBootIdentity(actual) {
		return delta <= 2000
	}
	return delta == 0
}
