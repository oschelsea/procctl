package process

import (
	"os"
	"testing"
)

// 创建时间取自开机后的滴答数，与墙上时钟无关：系统对时之后仍能认出此前启动的进程。
func TestCreateTimeDoesNotDependOnTheClock(t *testing.T) {
	if currentBootID() == "" {
		t.Skip("无法读取 boot_id")
	}
	if own := processCreateTime(os.Getpid()); !isBootIdentity(own) || own != processCreateTime(os.Getpid()) {
		t.Errorf("create time = %d", own)
	}
}
