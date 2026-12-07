//go:build baiduprobe

package main

// 转存 + locatedownload（车道 A）探针实现。
//
// 依据官方客户端（libkernel.dylib）与 RE 结论：
//  1. locatedownload 的 path= 必须是"自己网盘里的路径"，分享路径会被 31023 拒；
//  2. psign 在 sk 缺失时客户端会整段跳过（日志 "skip psign, no param ... or no psign sk"），
//     所以先验证"不带 psign 的自有路径 locatedownload"是否可用；
//  3. 转存用 /share/transfer（clienttype=0，带 sekey=解码后的 BDCLND）。
//
// 探针只打印 errno / 主机名 / 路径形状，不打印 Cookie、dlink 与签名材料。

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// createDir 在自己网盘建目录；已存在时百度会 errno=0 但建出带时间后缀的副本，
// 所以调用方应先用 api/list 检查存在性。
func (c *channel) createDir(ctx context.Context, dir, bdstoken string) (int64, error) {
	q := url.Values{}
	q.Set("a", "commit")
	q.Set("channel", "chunlei")
	q.Set("web", "1")
	q.Set("app_id", baiduID)
	q.Set("clienttype", "0")
	if bdstoken != "" {
		q.Set("bdstoken", bdstoken)
	}
	body := "path=" + url.QueryEscape(dir) + "&isdir=1&size&block_list=%5B%5D&method=post&dataType=json"
	v, text, err := c.do(ctx, http.MethodPost, panHost+"/api/create?"+encodeForm(q), body, clientUA, "https://yun.baidu.com/disk/main", c.cookie)
	if err != nil {
		return -1, fmt.Errorf("%w（%s）", err, truncate(text))
	}
	return jsonErrno(v), nil
}

// dirExists 用 api/list 判断目录是否存在（errno 0=存在，-9=不存在）。
func (c *channel) dirExists(ctx context.Context, dir string) (bool, int64, error) {
	q := url.Values{}
	q.Set("dir", dir)
	q.Set("order", "time")
	q.Set("desc", "1")
	q.Set("num", "1")
	q.Set("page", "1")
	q.Set("web", "1")
	q.Set("app_id", baiduID)
	q.Set("clienttype", "0")
	v, text, err := c.do(ctx, http.MethodGet, panHost+"/api/list?"+encodeForm(q), "", clientUA, "https://yun.baidu.com/disk/main", c.cookie)
	if err != nil {
		return false, -1, fmt.Errorf("%w（%s）", err, truncate(text))
	}
	errno := jsonErrno(v)
	return errno == 0, errno, nil
}

// ensureDirs 依次确保目录存在（父目录必须先生成）。
func (c *channel) ensureDirs(ctx context.Context, dirs []string, bdstoken string) error {
	for _, dir := range dirs {
		ok, errno, err := c.dirExists(ctx, dir)
		if err != nil {
			return err
		}
		if ok {
			continue
		}
		if errno == 0 {
			continue
		}
		if e, cerr := c.createDir(ctx, dir, bdstoken); cerr != nil {
			return cerr
		} else if e != 0 {
			return fmt.Errorf("api/create %s：errno=%d", dir, e)
		}
	}
	return nil
}

// transferFile 转存单个 fsid 到 dir，返回转存后的自有路径。
// 响应结构：{"errno":0,"extra":{"list":[{"from_fs_id":..,"to":..}]}}
func (c *channel) transferFile(ctx context.Context, shareID, uk, sekey, dir, fsID, bdstoken string) (string, int64, error) {
	q := url.Values{}
	q.Set("shareid", shareID)
	q.Set("from", uk)
	q.Set("channel", "chunlei")
	q.Set("sekey", sekey)
	q.Set("ondup", "newcopy")
	q.Set("web", "1")
	q.Set("app_id", baiduID)
	q.Set("clienttype", "0")
	if bdstoken != "" {
		q.Set("bdstoken", bdstoken)
	}
	body := "fsidlist=" + url.QueryEscape("["+fsID+"]") + "&path=" + url.QueryEscape(dir)
	v, text, err := c.do(ctx, http.MethodPost, panHost+"/share/transfer?"+encodeForm(q), body, clientUA, panHost+"/", c.cookie)
	if err != nil {
		return "", -1, fmt.Errorf("%w（%s）", err, truncate(text))
	}
	errno := jsonErrno(v)
	if errno != 0 {
		return "", errno, nil
	}
	extra, _ := v["extra"].(map[string]any)
	list, _ := extra["list"].([]any)
	for _, raw := range list {
		m, _ := raw.(map[string]any)
		if to := asString(m["to"]); to != "" {
			return to, 0, nil
		}
	}
	return "", 0, errors.New("share/transfer 响应里没有 to 路径")
}

// locateOwn 用"自己网盘路径"调 locatedownload，不带 psign（客户端在无 sk 时也会跳过 psign）。
func (c *channel) locateOwn(ctx context.Context, ownPath string) (locateResult, error) {
	q := url.Values{}
	q.Set("app_id", baiduID)
	q.Set("method", "locatedownload")
	q.Set("check_blue", "1")
	q.Set("es", "1")
	q.Set("esl", "1")
	q.Set("path", ownPath)
	q.Set("ver", "4.0")
	q.Set("dtype", "1")
	q.Set("err_ver", "1.0")
	q.Set("eck", "1")
	q.Set("vip", "0")
	q.Set("clienttype", "9")
	q.Set("channel", clientChannel)
	q.Set("devuid", c.id.DevUID)
	q.Set("deviceid", c.id.DeviceID)
	q.Set("version", p2pVersion)
	q.Set("version_app", clientVersion)
	v, text, err := c.do(ctx, http.MethodPost, pcsHost+"/rest/2.0/pcs/file?"+encodeForm(q), "", pcsUA, panHost+"/", c.cookie)
	if err != nil {
		return locateResult{}, fmt.Errorf("%w（%s）", err, truncate(text))
	}
	res := locateResult{Errno: jsonErrno(v), Raw: v}
	if res.Errno < 0 {
		res.Errno = jsonErrnoKey(v, "error_code")
	}
	for _, key := range []string{"urls", "bakurls"} {
		list, _ := v[key].([]any)
		var out []string
		for _, raw := range list {
			switch x := raw.(type) {
			case string:
				out = append(out, x)
			case map[string]any:
				out = append(out, asString(x["url"]))
			}
		}
		if key == "urls" {
			res.URLs = out
		} else {
			res.BakURLs = out
		}
	}
	res.EncryptKey = asString(v["encrypt_key"])
	return res, nil
}

// deletePath 递归删除自己网盘里的路径（探针收尾，避免在账号里留垃圾）。
func (c *channel) deletePath(ctx context.Context, path, bdstoken string) (int64, error) {
	q := url.Values{}
	q.Set("opera", "delete")
	q.Set("async", "0")
	q.Set("onnest", "fail")
	q.Set("channel", "chunlei")
	q.Set("clienttype", "0")
	q.Set("web", "1")
	q.Set("app_id", baiduID)
	if bdstoken != "" {
		q.Set("bdstoken", bdstoken)
	}
	body := "filelist=" + url.QueryEscape("["+strconv.Quote(path)+"]")
	v, text, err := c.do(ctx, http.MethodPost, panHost+"/api/filemanager?"+encodeForm(q), body, clientUA, panHost+"/", c.cookie)
	if err != nil {
		return -1, fmt.Errorf("%w（%s）", err, truncate(text))
	}
	return jsonErrno(v), nil
}

// runTransferFlow 跑完整车道 A：取身份 → 建临时目录 → 转存最小文件 → locatedownload → 清理。
func runTransferFlow(ctx context.Context, ch *channel, shareURL, listSurl string, items []clientItem, shareID, uk, bdstoken string) {
	if shareID == "" || uk == "" {
		fmt.Println("[T0] 缺少 shareid/uk，无法转存")
		return
	}
	sekey := ch.bdclndDecoded()
	fmt.Printf("[T0] sekey(BDCLND) 可用=%v，bdstoken=%v\n", sekey != "", bdstoken != "")

	// 选最小的普通文件，减少账号暂时占用。
	var target *clientItem
	for i := range items {
		if items[i].IsDir || items[i].Dlink == "" {
			continue
		}
		if target == nil || items[i].Size < target.Size {
			target = &items[i]
		}
	}
	if target == nil {
		fmt.Println("[T0] 没有可转存的文件")
		return
	}
	fmt.Printf("[T1] 目标：%s（%.1f MB）\n", target.Name, float64(target.Size)/1024/1024)

	dir := "/QuickGet/probe-" + strconv.FormatInt(time.Now().Unix(), 10)
	if err := ch.ensureDirs(ctx, []string{"/QuickGet", "/QuickGet/tmp", dir}, bdstoken); err != nil {
		fmt.Printf("[T2] 建目录失败：%v\n", err)
		return
	}
	fmt.Printf("[T2] 临时目录就绪：%s\n", dir)

	to, terrno, terr := ch.transferFile(ctx, shareID, uk, sekey, dir, target.FsID, bdstoken)
	if terr != nil {
		fmt.Printf("[T3] share/transfer 请求失败：%v\n", terr)
	} else if terrno != 0 {
		fmt.Printf("[T3] share/transfer：errno=%d ✗（130=容量不足，-33=需要提取码，-9=文件不存在）\n", terrno)
	} else {
		fmt.Printf("[T3] share/transfer：ok 转存路径=%s\n", shortPath(to))
	}

	if to != "" {
		loc, lerr := ch.locateOwn(ctx, to)
		if lerr != nil {
			fmt.Printf("[T4] locatedownload(自有路径, 无 psign)：✗ %v\n", lerr)
		} else {
			host := ""
			for _, u := range loc.URLs {
				if hu, uerr := url.Parse(u); uerr == nil && hu.Host != "" {
					host = hu.Host
					break
				}
			}
			fmt.Printf("[T4] locatedownload(自有路径, 无 psign)：errno=%d urls=%d bakurls=%d encrypt_key=%v host=%s\n",
				loc.Errno, len(loc.URLs), len(loc.BakURLs), loc.EncryptKey != "", host)
			if len(loc.URLs) > 0 {
				fmt.Println("    ✅ 车道 A 打通：转存 → locatedownload（无需 psign）→ 拿到 CDN 直链")
				// 数据面实测矩阵：UA × Cookie 组合，找出 CDN 到底认哪一个。
				fmt.Println("[T4b] 数据面 Range 实测（1MB）：")
				cookieAll := ch.cookie
				cookieBduss := bdussOnly(cookieAll)
				type try struct {
					name, ua, cookie string
				}
				tries := []try{
					{"P2SP-UA/无Cookie", pcsUA, ""},
					{"P2SP-UA/BDUSS", pcsUA, cookieBduss},
					{"P2SP-UA/全Cookie", pcsUA, cookieAll},
					{"安卓UA/无Cookie", baiduPCSUA, ""},
					{"空UA/无Cookie", "", ""},
				}
				for _, t := range tries {
					status, got, head, body, rerr := rangeTestTry(ctx, loc.URLs[0], shareURL, t.ua, t.cookie, 1<<20)
					if rerr != nil {
						fmt.Printf("    %-20s ✗ %v\n", t.name, rerr)
						continue
					}
					extra := ""
					if status != 200 && status != 206 {
						extra = " body=" + firstJSONError(body)
					}
					fmt.Printf("    %-20s HTTP %d %d字节 首字节=%x%s\n", t.name, status, got, head, extra)
					if status == 200 || status == 206 {
						break
					}
					time.Sleep(400 * time.Millisecond)
				}
			}
		}
	}

	// 收尾：删掉本次探针建的临时目录（含转存文件）。
	if errno, err := ch.deletePath(ctx, dir, bdstoken); err != nil {
		fmt.Printf("[T5] 清理失败：%v（请到网盘手动删除 %s）\n", err, dir)
	} else if errno != 0 {
		fmt.Printf("[T5] 清理 errno=%d（请到网盘手动删除 %s）\n", errno, dir)
	} else {
		fmt.Println("[T5] 临时目录已删除")
	}
}

// bdclndDecoded 取 Cookie 里 BDCLND 的百分号解码值（即 share/transfer 的 sekey）。
func (c *channel) bdclndDecoded() string {
	for _, pair := range strings.Split(c.cookie, ";") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(pair), "BDCLND="); ok {
			if dec, err := url.QueryUnescape(v); err == nil {
				return dec
			}
			return v
		}
	}
	return ""
}

// shortPath 只保留末段：转存路径属于账号内目录结构，连本地调试都不整段打印。
func shortPath(p string) string {
	if i := strings.LastIndexByte(p, '/'); i >= 0 && i+1 < len(p) {
		return "…/" + p[i+1:]
	}
	return p
}
