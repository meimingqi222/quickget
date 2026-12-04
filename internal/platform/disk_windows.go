//go:build windows

package platform

import (
	"syscall"
	"unsafe"
)

// FreeSpace 通过 GetDiskFreeSpaceExW 查询 path 所在卷的剩余空间。
func FreeSpace(path string) (free uint64, available uint64, err error) {
	kernel32 := syscall.NewLazyDLL("kernel32.dll")
	proc := kernel32.NewProc("GetDiskFreeSpaceExW")
	ptr, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return 0, 0, err
	}
	var avail, total, totalFree uint64
	r1, _, e1 := proc.Call(
		uintptr(unsafe.Pointer(ptr)),
		uintptr(unsafe.Pointer(&avail)),
		uintptr(unsafe.Pointer(&total)),
		uintptr(unsafe.Pointer(&totalFree)),
	)
	if r1 == 0 {
		return 0, 0, e1
	}
	return totalFree, avail, nil
}

// AllocatedBytes 用 GetCompressedFileSizeW 返回文件实际占用的字节数；
// 对普通文件等价于磁盘占用（含稀疏/压缩折算）。
func AllocatedBytes(path string) (uint64, error) {
	kernel32 := syscall.NewLazyDLL("kernel32.dll")
	proc := kernel32.NewProc("GetCompressedFileSizeW")
	ptr, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	var high uint32
	low, _, e1 := proc.Call(
		uintptr(unsafe.Pointer(ptr)),
		uintptr(unsafe.Pointer(&high)),
	)
	if low == 0xFFFFFFFF {
		return 0, e1
	}
	return uint64(high)<<32 | uint64(low), nil
}
