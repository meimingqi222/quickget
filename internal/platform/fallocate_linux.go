//go:build linux

package platform

import (
	"os"

	"golang.org/x/sys/unix"
)

// Fallocate 为文件真实预分配磁盘块（非稀疏），空间不够时返回 ENOSPC，
// 把"写到一半爆盘"提前为"开始下载就失败"。
func Fallocate(f *os.File, size int64) error {
	return unix.Fallocate(int(f.Fd()), 0, 0, size)
}
