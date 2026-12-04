//go:build !windows

package platform

import "syscall"

// FreeSpace 返回 path 所在文件系统的总空闲与当前用户可用字节数。
func FreeSpace(path string) (free uint64, available uint64, err error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return 0, 0, err
	}
	blockSize := uint64(stat.Bsize)
	return stat.Bfree * blockSize, stat.Bavail * blockSize, nil
}

// AllocatedBytes 返回文件实际占用的磁盘块字节数；稀疏文件远小于其 Size。
func AllocatedBytes(path string) (uint64, error) {
	var st syscall.Stat_t
	if err := syscall.Stat(path, &st); err != nil {
		return 0, err
	}
	return uint64(st.Blocks) * 512, nil
}
