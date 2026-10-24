//go:build baidureverse

package main

// 启用百度 sharedownload 逆向解析。需先拉取私有 submodule（private/），再用
// `go build -tags baidureverse` 构建。
import _ "github.com/meimingqi222/quickget/private/baidureverse"
