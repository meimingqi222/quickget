#!/bin/bash
# macOS 代码签名 + 公证脚本
#
# 用法：
#   ./scripts/sign-and-notarize.sh <path-to.app> <developer-id> <apple-id> <team-id> <notarytool-password>

set -euo pipefail

APP_PATH="${1:?用法: $0 <path-to.app> <developer-id> <apple-id> <team-id> <notarytool-password>}"
DEVELOPER_ID="${2:?需要 Developer ID 证书名}"
APPLE_ID="${3:?需要 Apple ID}"
TEAM_ID="${4:?需要 Team ID}"
NOTARY_PASSWORD="${5:?需要 App-Specific Password}"

echo "==> 1/5 代码签名: $APP_PATH"
codesign --force --options runtime --timestamp --sign "$DEVELOPER_ID" "$APP_PATH/Contents/MacOS/quickget"
codesign --force --options runtime --timestamp --sign "$DEVELOPER_ID" "$APP_PATH"
codesign --verify --deep --strict --verbose=2 "$APP_PATH"

SUBMIT_DIR="$(mktemp -d)"
trap 'rm -rf "$SUBMIT_DIR"' EXIT
SUBMIT_ZIP="$SUBMIT_DIR/$(basename "$APP_PATH" .app).zip"

echo "==> 2/5 打包公证提交用 zip"
ditto -c -k --keepParent "$APP_PATH" "$SUBMIT_ZIP"

echo "==> 3/5 提交公证并等待结果"
xcrun notarytool submit "$SUBMIT_ZIP" \
    --apple-id "$APPLE_ID" \
    --team-id "$TEAM_ID" \
    --password "$NOTARY_PASSWORD" \
    --wait

echo "==> 4/5 Staple 公证票据"
xcrun stapler staple "$APP_PATH"

echo "==> 5/5 验证"
xcrun stapler validate "$APP_PATH"
spctl --assess --type execute --verbose=2 "$APP_PATH"

echo "==> 完成: $APP_PATH 已签名并公证"
