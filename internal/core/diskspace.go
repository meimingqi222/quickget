package core

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/meimingqi222/quickget/internal/platform"
)

// DiskReserveBytes 内核为宿主系统与自身元数据（.qg.json 续传记录等）
// 预留的最低可用空间；低于它时新建下载直接拒绝。
const DiskReserveBytes uint64 = 256 << 20 // 256 MiB

// CheckSpace 校验 dir 所在文件系统的可用空间是否容得下 need 字节（外加保留空间）。
// 查不到磁盘信息时不阻塞，交给后续写盘错误兜底。
func CheckSpace(dir string, need uint64) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	_, avail, err := platform.FreeSpace(dir)
	if err != nil {
		return nil
	}
	want := need + DiskReserveBytes
	if avail >= want {
		return nil
	}
	return fmt.Errorf("磁盘空间不足：预计还需 %s，当前可用 %s", formatBytes(want), formatBytes(avail))
}

// CheckSpaceForPart 按 .part 现有体积折算真实缺口：续传时已预分配到
// 全尺寸的文件不重复计费，避免磁盘紧张时误杀本可继续的下载。
func CheckSpaceForPart(part string, total uint64) error {
	var have uint64
	if st, err := os.Stat(part); err == nil {
		// 优先按实际占用块折算：fallocate/稀疏文件与 Size 差异很大。
		if blocks, err := platform.AllocatedBytes(part); err == nil {
			have = blocks
		} else {
			have = uint64(st.Size())
		}
	}
	need := uint64(0)
	if total > have {
		need = total - have
	}
	return CheckSpace(filepath.Dir(part), need)
}

func formatBytes(n uint64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := uint64(unit), 0
	for v := n / unit; v >= unit && exp < 4; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
