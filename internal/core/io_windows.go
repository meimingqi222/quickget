package core

import (
	"errors"
	"os"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var procReplaceFileW = windows.NewLazySystemDLL("kernel32.dll").NewProc("ReplaceFileW")

const replacefileWriteThrough = 0x1

// replaceFile 在目标已存在时用 ReplaceFileW，否则用 MoveFileExW。杀毒软件或索引服务
// 短暂占用文件时会返回共享冲突，这几类错误重试几次再放弃。
func replaceFile(source, dest string) error {
	return replaceFileWithFlags(source, dest, true)
}

func replaceFileFast(source, dest string) error {
	return replaceFileWithFlags(source, dest, false)
}

func replaceFileWithFlags(source, dest string, writeThrough bool) error {
	src, err := windows.UTF16PtrFromString(source)
	if err != nil {
		return err
	}
	dst, err := windows.UTF16PtrFromString(dest)
	if err != nil {
		return err
	}
	var replaceFlags uintptr
	var moveFlags uint32 = windows.MOVEFILE_REPLACE_EXISTING
	if writeThrough {
		replaceFlags = replacefileWriteThrough
		moveFlags |= windows.MOVEFILE_WRITE_THROUGH
	}
	var last error
	for attempt := range 5 {
		if _, statErr := os.Stat(dest); statErr == nil {
			r, _, e := procReplaceFileW.Call(uintptr(unsafe.Pointer(dst)), uintptr(unsafe.Pointer(src)), 0, replaceFlags, 0, 0)
			if r != 0 {
				return nil
			}
			last = e
		} else if e := windows.MoveFileEx(src, dst, moveFlags); e == nil {
			return nil
		} else {
			last = e
		}
		if !transientReplaceError(last) || attempt == 4 {
			break
		}
		time.Sleep(time.Duration(20*(attempt+1)) * time.Millisecond)
	}
	if last == nil {
		last = errors.New("Windows 文件替换失败")
	}
	return &os.LinkError{Op: "replace", Old: source, New: dest, Err: last}
}

func transientReplaceError(err error) bool {
	var errno windows.Errno
	if !errors.As(err, &errno) {
		return false
	}
	switch errno {
	case windows.ERROR_ACCESS_DENIED,
		windows.ERROR_SHARING_VIOLATION,
		windows.ERROR_LOCK_VIOLATION,
		windows.ERROR_BUSY,
		windows.ERROR_UNABLE_TO_REMOVE_REPLACED,
		windows.ERROR_UNABLE_TO_MOVE_REPLACEMENT:
		return true
	}
	return false
}
