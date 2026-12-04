package cli

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/meimingqi222/quickget/internal/core"
)

// captchaPrompter 负责把网盘验证码挑战变成终端可操作的图片与输入提示。
type captchaPrompter struct {
	in       io.Reader
	out      io.Writer
	imageDir string
}

func (p captchaPrompter) prompt(ce *core.CaptchaError, shareURL, cookies, ua string) (string, error) {
	if path, err := p.saveImage(ce, shareURL, cookies, ua); err == nil {
		fmt.Fprintf(p.out, "验证码图片已保存：%s\n", path)
	} else {
		fmt.Fprintf(p.out, "验证码图片获取失败：%v\n", err)
	}
	fmt.Fprint(p.out, "请输入验证码：")
	line, err := bufio.NewReader(p.in).ReadString('\n')
	if err != nil && len(line) == 0 {
		return "", fmt.Errorf("读取验证码失败：%w", err)
	}
	answer := strings.TrimSpace(line)
	if answer == "" {
		return "", fmt.Errorf("验证码不能为空")
	}
	return answer, nil
}

func (p captchaPrompter) saveImage(ce *core.CaptchaError, shareURL, cookies, ua string) (string, error) {
	if ce == nil || strings.TrimSpace(ce.ImgURL) == "" {
		return "", fmt.Errorf("挑战未提供验证码图片地址")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ce.ImgURL, nil)
	if err != nil {
		return "", err
	}
	if ua != "" {
		req.Header.Set("User-Agent", ua)
	}
	if cookies != "" {
		req.Header.Set("Cookie", core.MergedShareCookies(shareURL, cookies))
	}
	resp, err := (&http.Client{Timeout: 20 * time.Second}).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	ext := ".jpg"
	switch strings.ToLower(resp.Header.Get("Content-Type")) {
	case "image/png":
		ext = ".png"
	case "image/gif":
		ext = ".gif"
	case "image/webp":
		ext = ".webp"
	}
	dir := strings.TrimSpace(p.imageDir)
	if dir == "" {
		dir = os.TempDir()
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	file, err := os.CreateTemp(dir, "quickget-captcha-*"+ext)
	if err != nil {
		return "", err
	}
	path := file.Name()
	if _, err := io.Copy(file, io.LimitReader(resp.Body, 4<<20)); err != nil {
		_ = file.Close()
		_ = os.Remove(path)
		return "", err
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(path)
		return "", err
	}
	return filepath.Clean(path), nil
}
