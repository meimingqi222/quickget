//go:build !linux

package platform

import (
	"errors"
	"os"
)

// Fallocate 非 Linux 平台暂无真正的块预分配实现，返回不支持；
// 调用方回退到 Truncate（稀疏）即可。
func Fallocate(f *os.File, size int64) error {
	return errors.New("fallocate unsupported on this platform")
}
