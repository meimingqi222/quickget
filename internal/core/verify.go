package core

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// SHA256 计算文件摘要，供外部自动化与发布方给出的校验值比对。
func SHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.CopyBuffer(h, f, make([]byte, 256*1024)); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func VerifySHA256(path, expected string) error {
	expected = strings.ToLower(strings.TrimSpace(expected))
	if _, err := hex.DecodeString(expected); err != nil || len(expected) != 64 {
		return errors.New("SHA-256 必须是 64 位十六进制字符串")
	}
	actual, err := SHA256(path)
	if err != nil {
		return err
	}
	if actual != expected {
		return fmt.Errorf("SHA-256 不匹配：实际 %s", actual)
	}
	return nil
}

// readAt 读取 offset 处最多 n 字节；越过文件尾或什么都没读到时返回 nil。
func readAt(path string, offset uint64, n int) []byte {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || offset >= uint64(info.Size()) {
		return nil
	}
	buf := make([]byte, n)
	got, _ := f.ReadAt(buf, int64(offset))
	if got == 0 {
		return nil
	}
	return buf[:got]
}

func isAllZero(buf []byte) bool {
	if len(buf) == 0 {
		return false
	}
	for _, b := range buf {
		if b != 0 {
			return false
		}
	}
	return true
}

func looksZipLocal(buf []byte) bool { return bytes.HasPrefix(buf, []byte("PK\x03\x04")) }

func filenameLooksZip(name string) bool { return strings.HasSuffix(strings.ToLower(name), ".zip") }

// zipHasEOCD 只扫文件尾部：zip 中央目录在末尾，注释最长 64KB。
func zipHasEOCD(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.Size() < 22 {
		return false
	}
	take := min(info.Size(), 65_535+22+256)
	buf := make([]byte, take)
	n, _ := f.ReadAt(buf, info.Size()-take)
	return bytes.Contains(buf[:n], []byte("PK\x05\x06"))
}

// trustedDone 对照磁盘，把续传里「声称已写完」但实际是空洞的段打回 0。
func trustedDone(path string, start, done uint64, inspectZipHeader bool) uint64 {
	if done == 0 || !exists(path) {
		return 0
	}
	head := readAt(path, start, 32)
	if head == nil {
		return 0
	}
	if inspectZipHeader && start == 0 && !looksZipLocal(head) {
		return 0
	}
	if isAllZero(head) {
		// 文件开头全零几乎一定是预分配空洞，不能当已完成。
		if start == 0 {
			return 0
		}
		if mid := readAt(path, start+done/2, 32); mid == nil || isAllZero(mid) {
			return 0
		}
	}
	return done
}

func verifyFinished(path string, expectedSize uint64, filename string) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("读不到成品：%v", err)
	}
	if expectedSize > 0 && uint64(info.Size()) < expectedSize {
		return fmt.Errorf("文件长度不足：已有 %d，应为 %d", info.Size(), expectedSize)
	}
	head := readAt(path, 0, 4)
	if filenameLooksZip(filename) || looksZipLocal(head) {
		if !looksZipLocal(head) {
			return errors.New("文件开头不是 zip（常见原因：分段空洞，预分配的零把开头占了）")
		}
		if !zipHasEOCD(path) {
			return errors.New("zip 目录缺失，文件不完整，不会改成成品名")
		}
	}
	if isAllZero(head) {
		return errors.New("文件开头全是空字节，不能当完成品")
	}
	return nil
}
