// Package atomicfile 提供数据目录中 JSON 文件的原子替换。
package atomicfile

import (
	"os"
	"runtime"
	"time"
)

const (
	replaceAttempts = 15
	replaceInterval = 20 * time.Millisecond
)

// Write 原子替换 path 的内容：先写同目录的临时文件再改名，读取方不会看到写了一半的文件。
//
// Windows 上目标文件正被其他程序打开（监控采集状态、杀毒软件扫描）时改名会被拒绝。
// 这种占用通常转瞬即逝，因此短暂重试；直接放弃会让磁盘上的内容停留在旧状态。
func Write(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0644); err != nil {
		return err
	}
	err := os.Rename(tmp, path)
	for attempt := 1; err != nil && runtime.GOOS == "windows" && attempt < replaceAttempts; attempt++ {
		time.Sleep(replaceInterval)
		err = os.Rename(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp)
	}
	return err
}
