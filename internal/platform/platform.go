package platform

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func LooksLikeDevBuild(exe string) bool {
	s := strings.ToLower(exe)
	return strings.Contains(s, `target\debug`) || strings.Contains(s, "target/debug") ||
		strings.Contains(s, `target\release`) || strings.Contains(s, "target/release") ||
		strings.Contains(s, `go-build`)
}

func UpdateBundleForExecutable(exe string) (string, bool) {
	for p := exe; ; p = filepath.Dir(p) {
		if filepath.Ext(p) == ".app" {
			return p, true
		}
		if parent := filepath.Dir(p); parent == p || p == "." {
			return "", false
		}
	}
}

func UpdateCacheDir() (string, bool) {
	root, err := os.UserConfigDir()
	if err != nil || root == "" {
		return "", false
	}
	return filepath.Join(root, "QuickGet", "update-cache"), true
}

func updateWriteProbe(target string) error {
	parent := filepath.Dir(target)
	probe := filepath.Join(parent, fmt.Sprintf(".qg-update-probe-%d", os.Getpid()))
	if err := os.WriteFile(probe, []byte("ok"), 0o600); err != nil {
		return fmt.Errorf("安装目录无写入权限 (%s): %v", parent, err)
	}
	_ = os.Remove(probe)
	return nil
}

func prepareUpdateCache() (string, error) {
	cache, ok := UpdateCacheDir()
	if !ok {
		return "", errors.New("无法获取用户缓存目录")
	}
	if err := os.MkdirAll(cache, 0o700); err != nil {
		return "", fmt.Errorf("创建更新缓存目录失败: %v", err)
	}
	return cache, nil
}

func RemoveUpdateBackup(target string, bundle bool) {
	old := target + ".old"
	info, err := os.Lstat(old)
	if err != nil || info.Mode()&os.ModeSymlink != 0 {
		return
	}
	if bundle && info.IsDir() {
		_ = os.RemoveAll(old)
	} else if !bundle && info.Mode().IsRegular() {
		_ = os.Remove(old)
	}
}

func trashPath(path string) (string, error) {
	if path == "" || strings.ContainsRune(path, 0) {
		return "", errors.New("无效路径")
	}
	p, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if _, err = os.Lstat(p); err != nil {
		return "", err
	}
	return p, nil
}

func WindowsReplaceScript(current, payload, log string, parentPID int) string {
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
	return fmt.Sprintf(`$ErrorActionPreference = 'Stop'
$exe = %s
$new = %s
$old = "$exe.old"
$log = %s
function Log($m) { Add-Content -Path $log -Value ("$(Get-Date -Format o) " + $m) }
try {
  Log "waiting for pid %d"
  Wait-Process -Id %d -ErrorAction SilentlyContinue
  Start-Sleep -Milliseconds 400
  if (Test-Path -LiteralPath $old) { Remove-Item -LiteralPath $old -Force -ErrorAction SilentlyContinue }
  Move-Item -LiteralPath $exe -Destination $old -Force
  try {
    Copy-Item -LiteralPath $new -Destination $exe -Force
    Log "copied new binary"
    Start-Process -FilePath $exe
    Log "relaunched"
  } catch {
    Log ("COPY FAILED, restoring: " + $_.Exception.Message)
    if (Test-Path -LiteralPath $exe) { Remove-Item -LiteralPath $exe -Force -ErrorAction SilentlyContinue }
    if (Test-Path -LiteralPath $old) {
      Move-Item -LiteralPath $old -Destination $exe -Force
      Start-Process -FilePath $exe
      Log "restored previous binary and relaunched"
    } else {
      Log "CRITICAL: no .old to restore"
    }
    exit 1
  }
} catch {
  Log ("FAILED: " + $_.Exception.Message)
  exit 1
}
`, quote(current), quote(payload), quote(log), parentPID, parentPID)
}

func MacosBundleReplaceScript(current, payload, log string, parentPID int) string {
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }
	return fmt.Sprintf(`#!/bin/bash
set -euo pipefail
trap '' HUP
CUR=%s
NEW=%s
OLD="${CUR}.old"
LOG=%s
log() { echo "$(date -Iseconds) $*" >> "$LOG"; }
log "waiting for pid %d"
while kill -0 %d 2>/dev/null; do sleep 0.2; done
sleep 0.3
rm -rf "$OLD"
mv "$CUR" "$OLD"
if cp -R "$NEW" "$CUR"; then
  log "replaced app bundle"
  open "$CUR"
  log "relaunched"
else
  log "COPY FAILED, restoring previous bundle"
  rm -rf "$CUR"
  mv "$OLD" "$CUR"
  open "$CUR"
  log "restored and relaunched previous bundle"
  exit 1
fi
`, quote(current), quote(payload), quote(log), parentPID, parentPID)
}
