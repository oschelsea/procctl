// Package rollfile 按“文件名.序号.扩展名”归档文件，供受管进程的输出文件与控制器自身的日志共用。
package rollfile

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// ArchiveName 返回 path 第 index 个归档的路径：序号插在扩展名之前（stdout.log → stdout.1.log）。
func ArchiveName(path string, index int) string {
	ext := filepath.Ext(path)
	return fmt.Sprintf("%s.%d%s", strings.TrimSuffix(path, ext), index, ext)
}

// pendingName 是归档途中当前文件的临时名称。
func pendingName(path string) string { return path + ".rotating" }

// Rotate 把 path 归档为第 1 个归档：已有归档依次后移，最多保留 maxBackups 个，超出的删除。
//
// 先确认当前文件能改名，再动已有归档。当前文件被其他程序占用时（Windows 上常见，例如有人正开着它查看）
// 改名必然失败，而调用方会反复重试；若先腾位置再改名，每次重试都白白挤掉一个最旧的归档，
// 直到历史全部丢失。返回错误时内容不丢：当前文件仍在原位，已有归档至多少掉本来就该淘汰的最旧一个；
// 后移到一半留下的空位在重试时先填补，重试多少次都不会继续减少。
func Rotate(path string, maxBackups int) error {
	if maxBackups < 1 {
		maxBackups = 1
	}
	pending := pendingName(path)
	// 上次归档中断（控制器被终止等）时遗留的内容比当前文件旧，先归档它，否则会被下面的改名覆盖。
	if exists(pending) {
		if err := push(pending, path, maxBackups); err != nil {
			return fmt.Errorf("归档上次中断时遗留的 %s: %w", pending, err)
		}
	}
	if err := os.Rename(path, pending); err != nil {
		return err
	}
	if err := push(pending, path, maxBackups); err != nil {
		// 归档期间可能有其他进程新建了当前文件，不能覆盖它；内容留在 pending，下次归档时处理。
		if !exists(path) {
			if restoreErr := os.Rename(pending, path); restoreErr != nil {
				return errors.Join(err, restoreErr)
			}
		}
		return err
	}
	// 此前 maxBackups 更大时留下的多余归档。
	for index := maxBackups + 1; ; index++ {
		if err := os.Remove(ArchiveName(path, index)); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return fmt.Errorf("当前文件已归档，但未能删除多余的归档: %w", err)
		}
	}
}

// push 让 source 成为 path 的第 1 个归档。只后移到第一个空位为止；没有空位时淘汰最旧的一个。
func push(source, path string, maxBackups int) error {
	vacant := 1
	for vacant < maxBackups && exists(ArchiveName(path, vacant)) {
		vacant++
	}
	// 先删除再后移，不靠改名覆盖：Windows 上目标文件只读或正被读取时不能被改名覆盖，却可以删除。
	if err := os.Remove(ArchiveName(path, vacant)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for index := vacant - 1; index >= 1; index-- {
		if err := os.Rename(ArchiveName(path, index), ArchiveName(path, index+1)); err != nil {
			return err
		}
	}
	return os.Rename(source, ArchiveName(path, 1))
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return !errors.Is(err, fs.ErrNotExist)
}
