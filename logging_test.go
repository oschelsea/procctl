package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestSizeRollingWriter(t *testing.T) {
	dir := t.TempDir()
	w := newSizeRollingWriter(dir, "test", 100, 3)

	// 写入 5 个 80 字节的块，应触发 4 次滚动
	for i := 0; i < 5; i++ {
		line := fmt.Sprintf("%02d-%s\n", i, string(make([]byte, 76)))
		if _, err := w.Write([]byte(line)); err != nil {
			t.Fatalf("写入失败: %v", err)
		}
	}

	if err := w.Close(); err != nil {
		t.Fatalf("关闭日志写入器失败: %v", err)
	}

	// 当前文件应包含最后一块
	current, err := os.ReadFile(filepath.Join(dir, "test.log"))
	if err != nil {
		t.Fatalf("读取当前日志失败: %v", err)
	}
	if len(current) != 80 {
		t.Errorf("当前文件长度 = %d, 期望 80", len(current))
	}

	// 归档文件应为 .1/.2/.3，最旧的 .4 应被删除
	for i := 1; i <= 3; i++ {
		p := filepath.Join(dir, fmt.Sprintf("test.%d.log", i))
		if _, err := os.Stat(p); err != nil {
			t.Errorf("归档文件 %s 不存在: %v", p, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "test.4.log")); !os.IsNotExist(err) {
		t.Error("最旧的归档文件 test.4.log 应已被删除")
	}
}
