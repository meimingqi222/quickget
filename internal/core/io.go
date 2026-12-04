package core

import (
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/google/uuid"
	"github.com/meimingqi222/quickget/internal/platform"
)

// OpenPart 打开（必要时创建）分段临时文件。各连接 goroutine 各自持有一个句柄。
func OpenPart(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	return os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
}

// Preallocate 尽量把 .part 预分配到 size。Linux 上用 fallocate 真实占块
// （ENOSPC 提前暴露且防碎片）；其余平台退化为 Truncate 稀疏占位。失败不致命。
func Preallocate(f *os.File, size uint64) {
	if size == 0 {
		return
	}
	if err := platform.Fallocate(f, int64(size)); err == nil {
		return
	}
	_ = f.Truncate(int64(size))
}

// RemovePath 删除文件或目录。不存在就算成功。
func RemovePath(path string) { _ = os.RemoveAll(path) }

func RemovePaths(paths []string) {
	for _, p := range paths {
		RemovePath(p)
	}
}

// TrashPaths 尽量送进系统废纸篓；失败再永久删除。
// 先处理文件再处理目录，避免目录因里面还有文件而删不掉。
func TrashPaths(paths []string) {
	var dirs []string
	for _, p := range paths {
		info, err := os.Stat(p)
		if err != nil {
			continue
		}
		if info.IsDir() {
			dirs = append(dirs, p)
			continue
		}
		if platform.MoveToTrash(p) != nil {
			RemovePath(p)
		}
	}
	for _, p := range dirs {
		if _, err := os.Stat(p); err != nil {
			continue
		}
		if platform.MoveToTrash(p) != nil {
			RemovePath(p)
		}
	}
}

// createTempFile 在 path 旁边建一个唯一临时文件。和目标同目录才能保证最终 rename 原子；
// O_EXCL 也防止两个下载实例共用同一个临时文件名。
func createTempFile(path string) (string, *os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", nil, err
	}
	temp := fmt.Sprintf("%s.tmp-%d-%s", path, os.Getpid(), uuid.NewString())
	f, err := os.OpenFile(temp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return "", nil, err
	}
	return temp, f, nil
}

// AtomicReplace 用 source 替换 dest，过程中不会先删掉已有的 dest。
func AtomicReplace(source, dest string) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	return replaceFile(source, dest)
}

// AtomicWrite 把内容写到唯一命名的同级临时文件，再原子发布。
func AtomicWrite(path string, data []byte) error {
	temp, f, err := createTempFile(path)
	if err != nil {
		return err
	}
	err = func() error {
		if _, err := f.Write(data); err != nil {
			f.Close()
			return err
		}
		if err := f.Sync(); err != nil {
			f.Close()
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
		return AtomicReplace(temp, path)
	}()
	if err != nil {
		_ = os.Remove(temp)
	}
	return err
}

func FinalizePart(part, dest string) error { return AtomicReplace(part, dest) }

// FinalizePartFast 在无需每次都强制 WRITE_THROUGH 刷盘的批量小文件场景下快速发布成品。
func FinalizePartFast(part, dest string) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	return replaceFileFast(part, dest)
}

// ConcatFiles 把若干段按顺序拼到 dest。HLS 用；ctrl 非空时每块拷贝前检查暂停 / 取消。
func ConcatFiles(parts []string, dest string, ctrl *Control) (uint64, error) {
	temp, out, err := createTempFile(dest)
	if err != nil {
		return 0, err
	}
	total, err := func() (uint64, error) {
		var total uint64
		buf := make([]byte, 256*1024)
		interrupted := func() bool { return ctrl != nil && ctrl.Interrupted() }
		for _, p := range parts {
			if interrupted() {
				out.Close()
				return 0, errInterrupted
			}
			f, err := os.Open(p)
			if err != nil {
				out.Close()
				return 0, err
			}
			for {
				if interrupted() {
					f.Close()
					out.Close()
					return 0, errInterrupted
				}
				n, rerr := f.Read(buf)
				if n > 0 {
					if _, err := out.Write(buf[:n]); err != nil {
						f.Close()
						out.Close()
						return 0, err
					}
					total += uint64(n)
				}
				if rerr == io.EOF {
					break
				}
				if rerr != nil {
					f.Close()
					out.Close()
					return 0, rerr
				}
			}
			f.Close()
		}
		if interrupted() {
			out.Close()
			return 0, errInterrupted
		}
		if err := out.Sync(); err != nil {
			out.Close()
			return 0, err
		}
		if err := out.Close(); err != nil {
			return 0, err
		}
		return total, AtomicReplace(temp, dest)
	}()
	if err != nil {
		_ = os.Remove(temp)
	}
	return total, err
}
