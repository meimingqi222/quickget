//go:build baiduprobe

package main

// baiduprobe 是百度网盘"原生客户端通道"探针（P0），用于在不改生产链路的前提下验证：
//
//	verify(clienttype=8) → share/list(clienttype=8，是否直接带 dlink)
//	→ locatedownload(clienttype=9，是否返回 urls/bakurls，是否加密) → Range 实测
//
// 它只打印诊断结论：errno、条目数、直链主机、HTTP 状态、字节数。
// **不打印 Cookie、不打印直链 query（含 sign）**，符合 AGENTS.md 的安全边界。
//
// 用法：
//
//	baiduprobe -creds /tmp/credentials.json -master-key "$BAIDU_SHARE_MASTER_KEY" \
//	           -share-url 'https://pan.baidu.com/s/xxxx?pwd=abcd'
//	baiduprobe -cookie-file ~/cookie.txt -share-url '...'   # 本地调试可用明文 Cookie 文件
//
// 注意：-cookie-file 仅用于本机调试；生产凭据一律用 -creds 走 AES-256-GCM 解密。

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/meimingqi222/quickget/internal/providers/baidu"
)

func main() {
	var (
		credsPath    = flag.String("creds", "", "credentials.json 路径（AES-256-GCM 加密的 Cookie）")
		masterKey    = flag.String("master-key", os.Getenv("BAIDU_SHARE_MASTER_KEY"), "凭据主密钥（base64 32 字节），默认取 BAIDU_SHARE_MASTER_KEY")
		cookieF      = flag.String("cookie-file", "", "明文 Cookie 文件（仅本机调试用）")
		shareURL     = flag.String("share-url", "", "百度分享链接（含 ?pwd=）")
		dir          = flag.String("dir", "", "只列某个子目录（可选）")
		rangeSize    = flag.Int64("range", 1<<20, "Range 实测字节数")
		webLink      = flag.Bool("web", false, "额外 A/B：用原生 verify 换到的 BDCLND 再走一次网页 sharedownload")
		dlink        = flag.Bool("dlink", false, "试车道 B：分享域 type=dlink（免转存）")
		webflow      = flag.Bool("webflow", false, "纯浏览器(全 clienttype=0)复刻：verify→list→tplconfig→sharedownload")
		transferMode = flag.Bool("transfer", false, "车道 A：转存 + locatedownload（会临时占用网盘空间，跑完自动删除）")
		devUID       = flag.String("devuid", "", "覆盖 devuid（默认由固定种子派生）")
		deviceID     = flag.String("deviceid", "", "覆盖 deviceid")
		dump         = flag.Bool("dump", false, "打印 share/list 原始条目的字段结构（不含 Cookie）")
		timeout      = flag.Duration("timeout", 60*time.Second, "整体超时")
	)
	flag.Parse()

	if strings.TrimSpace(*shareURL) == "" {
		fail("-share-url 必填")
	}

	cookie, err := loadCookie(*credsPath, *masterKey, *cookieF)
	if err != nil {
		fail("读取 Cookie 失败：%v", err)
	}
	defer func() { cookie = "" }()

	id := defaultIdentity()
	if *devUID != "" {
		id.DevUID = *devUID
	}
	if *deviceID != "" {
		id.DeviceID = *deviceID
	}
	// 不打印设备指纹原值（devuid 由 BDUSS 派生），只报长度。
	fmt.Printf("设备指纹：devuid(len)=%d deviceid(len)=%d\n", len(id.DevUID), len(id.DeviceID))

	tplSurl, listSurl, err := baidu.ParseBaiduSurls(*shareURL)
	if err != nil {
		fail("解析分享链接失败：%v", err)
	}
	fmt.Printf("分享 id：tpl=%s list=%s\n", tplSurl[:8]+"…", listSurl[:8]+"…")

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	ch := newChannel(id, cookie)

	if *webflow {
		runWebFlow(ctx, ch, *shareURL, tplSurl, listSurl)
		return
	}

	// 1) 提取码验证（clienttype=8）。网页通道这一步在 38 上反复 -62。
	if pwd := pwdFromURL(*shareURL); pwd != "" {
		errno, hasRandsk, err := ch.VerifyPwd(ctx, listSurl, pwd)
		if err != nil {
			fail("share/verify 请求失败：%v", err)
		}
		fmt.Printf("[1] share/verify(clienttype=8)：errno=%d randsk=%v\n", errno, hasRandsk)
		fmt.Printf("    Cookie 名字：%s\n", strings.Join(ch.cookieNames(), ", "))
		if errno != 0 || !hasRandsk {
			fmt.Println("    ✗ 提取码验证没通过，后续 list 很可能仍 -21/-33")
		}
	} else {
		fmt.Println("[1] share/verify：链接里没有 ?pwd=，跳过")
	}

	// 2) 列目录：原生通道的关键——响应里是否直接带 dlink。
	items, meta, errno, err := ch.ListDir(ctx, listSurl, strings.TrimSpace(*dir))
	if err != nil {
		fail("share/list 请求失败：%v", err)
	}
	if errno != 0 {
		fmt.Printf("[2] share/list(clienttype=8)：errno=%d ✗（网页通道 -21 通常就是这里）\n", errno)
		os.Exit(2)
	}
	withDlink, dirs := 0, 0
	var sample *clientItem
	for i := range items {
		if items[i].IsDir {
			dirs++
			continue
		}
		if items[i].Dlink != "" {
			withDlink++
			if sample == nil {
				sample = &items[i]
			}
		}
	}
	fmt.Printf("[2] share/list(clienttype=8)：errno=0 共 %d 项（目录 %d），带 dlink 的文件 %d 个\n", len(items), dirs, withDlink)
	fmt.Printf("    顶层身份：shareid=%q(长%d) uk=%q(长%d)\n", meta.ShareID, len(meta.ShareID), meta.UK, len(meta.UK))

	// 原生列表不给 shareid：用网页 share/list 补齐（sharedownload/type=dlink 需要 primaryid）。
	if meta.UK == "" || meta.ShareID == "" {
		sid, uk, serrno, serr := ch.webShareMeta(ctx, listSurl)
		fmt.Printf("[2b] share/list(clienttype=0) 取身份：errno=%d shareid=%q uk=%q err=%v\n", serrno, sid, uk, serr)
		if meta.ShareID == "" {
			meta.ShareID = sid
		}
		if meta.UK == "" {
			meta.UK = uk
		}
	}
	if sample == nil {
		fmt.Println("    ✗ 一个 dlink 都没有：原生通道没有省掉换链，需要回退 web 通道")
		os.Exit(2)
	}
	if u, err := url.Parse(sample.Dlink); err == nil {
		fmt.Printf("    样本：%s（path=%s size=%d）\n", u.Host, strings.TrimPrefix(u.Path, "/file/"), sample.Size)
	}
	if *dump {
		dumpList(items)
	}

	if *transferMode {
		bd := ch.bdstokenFromPage(ctx, *shareURL)
		runTransferFlow(ctx, ch, *shareURL, listSurl, items, meta.ShareID, meta.UK, bd)
		return
	}

	// 3) locatedownload：把 dlink 换成多源 urls（客户端真正的取址一跳）。
	in := locateInput{
		// fid 形如 <分享者uk>-<appid>-<fs_id>；原生列表不给 sign，先不带 path/sign 试。
		FID:     meta.UK + "-" + "250528" + "-" + sample.FsID,
		ShareID: meta.ShareID,
	}
	if dl, derr := parseDlink(sample.Dlink); derr == nil {
		in = locateFromDlink(dl)
	} else {
		fmt.Printf("    （列表 dlink 不是完整直链：%v；改用 fid+shareid 直接试 locatedownload）\n", derr)
	}
	loc, locErr := ch.Locate(ctx, in)
	if locErr != nil {
		// 不退出：后面还有 A/B（-web）要跑。
		fmt.Printf("[3] locatedownload(clienttype=9)：✗ %v\n", locErr)
		loc = locateResult{}
	}
	fmt.Printf("[3] locatedownload(clienttype=9)：errno=%d urls=%d bakurls=%d encrypt_key=%v iv=%v\n",
		loc.Errno, len(loc.URLs), len(loc.BakURLs), loc.EncryptKey != "", loc.Iv != "")
	plain := ""
	for _, u := range loc.URLs {
		if strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://") {
			plain = u
			break
		}
	}
	if plain == "" {
		fmt.Println("    ! urls 不是明文 URL —— 需要用 encrypt_key/iv 解密，P1 必须先解出来")
		if enc := loc.EncryptKey; len(enc) > 0 {
			fmt.Printf("    encrypt_key 长度=%d iv长度=%d（先记录，解密格式待实测）\n", len(enc), len(loc.Iv))
		}
	} else if hu, err := url.Parse(plain); err == nil {
		fmt.Printf("    样本源主机：%s\n", hu.Host)
	}

	if *dlink {
		pathList := "[" + strconv.Quote(sample.Path) + "]"
		altPathList := "[\"" + strings.TrimPrefix(sample.Path[strings.LastIndex(sample.Path, "."):], "") + "\"]"
		_ = altPathList
		for _, pl := range []string{pathList, "[" + strconv.Quote(sample.Name) + "]", "[\".zip\"]"} {
			for v := 1; v <= 5; v++ {
				errno, msg, host, raw, derr := ch.shareDLink(ctx, listSurl, meta.UK, meta.ShareID, pl, "", v)
				tag := fmt.Sprintf("[D%d]", v)
				if derr != nil {
					fmt.Printf("%s path_list=%s 请求失败：%v（%.60s）\n", tag, shortPathList(pl), derr, raw)
					continue
				}
				fmt.Printf("%s path_list=%-28s errno=%d host=%s msg=%q\n", tag, shortPathList(pl), errno, host, msg)
				time.Sleep(900 * time.Millisecond)
			}
		}
		fmt.Println("    变体：1 POST+query type=dlink 2 POST body-only 3 GET 4 /share/download 5 不带 type")
	}

	if *webLink {
		bd := ch.bdstokenFromPage(ctx, *shareURL)
		sign, ts, terrno, terr := ch.tplSign(ctx, tplSurl, bd)
		if terr != nil {
			fmt.Printf("[B] tplconfig：失败 %v\n", terr)
		} else {
			fmt.Printf("[B] tplconfig：errno=%d sign=%v timestamp=%v bdstoken=%v\n", terrno, sign != "", ts != "", bd != "")
			for v := 1; v <= 7; v++ {
				errno, msg, werr := ch.webSharedownloadVariant(ctx, listSurl, meta.UK, meta.ShareID, sample.FsID, sample.Path, bd, sign, ts, v)
				if werr != nil && errno < 0 {
					fmt.Printf("[B%d] sharedownload：请求失败 %v（%s）\n", v, werr, msg)
					continue
				}
				fmt.Printf("[B%d] sharedownload：errno=%d msg=%q\n", v, errno, msg)
				time.Sleep(1200 * time.Millisecond)
			}
			fmt.Println(`    变体含义：1=当前 2=不带 extra/sekey 3=加 type=nolimit 4=未解码 BDCLND 5=fid_list 不转义 6=不带 path_list 7=path_list=[".zip"]`)
		}
	}

	// 4) Range 实测：能不能真下来。
	tryURL := plain
	if tryURL == "" {
		tryURL = sample.Dlink
		fmt.Println("[4] 退回直接测 dlink")
	}
	status, got, head, err := rangeTest(ctx, tryURL, *shareURL, id, *rangeSize)
	if err != nil {
		fail("Range 实测失败：%v", err)
	}
	fmt.Printf("[4] Range 实测：HTTP %d，读到 %d 字节，首字节 %x\n", status, got, head)
	if status == 200 || status == 206 {
		fmt.Println("\n结论：原生客户端通道可用 —— 列表自带 dlink、locatedownload 拿到源、可直接下载。")
		return
	}
	fmt.Println("\n结论：取址通了但下载被拒（检查 UA/4MB 分段/签名时效）。")
	os.Exit(3)
}

// runWebFlow 复刻浏览器 HAR#1：全程 clienttype=0，绝不混入 native(clienttype=8) 的
// 会话材料，用来判断 errno=2 是否由"两套命名空间混用"造成。
func runWebFlow(ctx context.Context, ch *channel, shareURL, tplSurl, listSurl string) {
	pwd := pwdFromURL(shareURL)

	// 1) 分享页 HTML：拿 bdstoken（浏览器也是从 yunData 拿）。
	bd := ch.bdstokenFromPage(ctx, shareURL)
	fmt.Printf("[W1] 分享页 bdstoken：%v\n", bd != "")

	// 2) clienttype=0 提取码验证。
	if pwd != "" {
		errno, hasRandsk, err := ch.verifyPwdWeb(ctx, listSurl, pwd, bd)
		if err != nil {
			fmt.Printf("[W2] share/verify(clienttype=0)：请求失败 %v\n", err)
		} else {
			fmt.Printf("[W2] share/verify(clienttype=0)：errno=%d randsk=%v\n", errno, hasRandsk)
		}
	}

	// 3) clienttype=0 列表：share_id / uk / 文件 id。
	shareID, uk, errno, err := ch.webShareMeta(ctx, listSurl)
	if err != nil {
		fmt.Printf("[W3] share/list(clienttype=0)：请求失败 %v\n", err)
		return
	}
	fmt.Printf("[W3] share/list(clienttype=0)：errno=%d shareid=%q uk=%q\n", errno, shareID, uk)
	if errno != 0 || shareID == "" {
		return
	}

	// 4) 完整列表取一个文件 id（webShareMeta 只取了 1 条，元数据够用，这里用 native 的不可靠，
	//    所以直接再调一次带 num=100 的列表拿 fs_id）。
	items, meta, lerrno, lerr := ch.ListDir(ctx, listSurl, "")
	_ = meta
	if lerr != nil || lerrno != 0 || len(items) == 0 {
		fmt.Printf("[W4] 取文件 id 失败：errno=%d err=%v\n", lerrno, lerr)
		return
	}
	sample := items[0]
	fmt.Printf("[W4] 目标文件：fs_id=%s size=%d\n", sample.FsID, sample.Size)

	// 5) tplconfig（浏览器形态：fields 带 jsToken）。
	sign, ts, terrno, terr := ch.tplSign(ctx, tplSurl, bd)
	if terr != nil {
		fmt.Printf("[W5] tplconfig：失败 %v\n", terr)
		return
	}
	fmt.Printf("[W5] tplconfig：errno=%d sign=%v timestamp=%v\n", terrno, sign != "", ts != "")

	// 6) sharedownload：完全照 HAR#1 的 body/query。
	for _, v := range []int{1, 7} {
		e, msg, werr := ch.webSharedownloadVariant(ctx, listSurl, uk, shareID, sample.FsID, sample.Path, bd, sign, ts, v)
		fmt.Printf("[W6.%d] sharedownload：errno=%d msg=%q err=%v\n", v, e, msg, werr)
		time.Sleep(1200 * time.Millisecond)
	}
	fmt.Println("    判读：errno=0 → 取链成功；-20 → 请求合法但被风控要求验证码；2 → 仍被判非法参数")
}

// shortPathList 只显示 path_list 的形状（避免刷屏输出完整分享路径）。
func shortPathList(pl string) string {
	if len(pl) <= 28 {
		return pl
	}
	return pl[:12] + "…" + pl[len(pl)-12:]
}

func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "✗ "+format+"\n", args...)
	os.Exit(1)
}

// dumpList 打印 share/list 条目的字段结构与 dlink 形状（不含 Cookie、不打印 sign 值），
// 用于确认原生通道的列表格式是否与网页通道一致。
func dumpList(items []clientItem) {
	fmt.Println("--- share/list 结构（-dump）---")
	for i, it := range items {
		if i >= 3 {
			fmt.Printf("    … 另有 %d 项\n", len(items)-3)
			break
		}
		base, rawq, hasQ := strings.Cut(it.Dlink, "?")
		fmt.Printf("    [%d] name=%q isdir=%v size=%d fs_id=%s path=%q\n", i, it.Name, it.IsDir, it.Size, it.FsID, it.Path)
		if len(it.Raw) > 0 {
			keys := make([]string, 0, len(it.Raw))
			for k := range it.Raw {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				switch v := it.Raw[k].(type) {
				case string:
					fmt.Printf("        %-24s string(len=%d)\n", k, len(v))
				case json.Number:
					fmt.Printf("        %-24s number(%s)\n", k, v.String())
				default:
					fmt.Printf("        %-24s %T\n", k, v)
				}
			}
		}
		if it.Dlink == "" {
			fmt.Println("        dlink: <空>")
			continue
		}
		fmt.Printf("        dlink base=%q hasQuery=%v\n", base, hasQ)
		if hasQ {
			var names []string
			for _, pair := range strings.Split(rawq, "&") {
				k, _, _ := strings.Cut(pair, "=")
				names = append(names, k)
			}
			fmt.Printf("        dlink 参数名: %s\n", strings.Join(names, ","))
		}
		if len(it.Dlink) > 0 && !strings.HasPrefix(it.Dlink, "http") {
			// 不打印 dlink 内容（含 sign）：只报长度与开头是否为 URL 模板。
			fmt.Printf("        ! dlink 不以 http 开头（len=%d，含 '{{'=%v）\n", len(it.Dlink), strings.Contains(it.Dlink, "{{"))
		}
	}
}

func pwdFromURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(u.Query().Get("pwd"))
}

// loadCookie 支持两条来源：加密凭据库（生产）与明文文件（本机调试）。
func loadCookie(credsPath, masterKey, cookieFile string) (string, error) {
	if cookieFile != "" {
		raw, err := os.ReadFile(cookieFile)
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(string(raw)), nil
	}
	if credsPath == "" {
		return "", errors.New("需要 -creds 或 -cookie-file")
	}
	if strings.TrimSpace(masterKey) == "" {
		return "", errors.New("缺少主密钥（-master-key 或 BAIDU_SHARE_MASTER_KEY）")
	}
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(masterKey))
	if err != nil || len(key) != 32 {
		return "", errors.New("主密钥必须是 base64 编码的 32 字节")
	}
	raw, err := os.ReadFile(credsPath)
	if err != nil {
		return "", err
	}
	var file struct {
		Version    int    `json:"version"`
		Nonce      string `json:"nonce"`
		Ciphertext string `json:"ciphertext"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		return "", fmt.Errorf("凭据文件格式无效：%w", err)
	}
	nonce, err := base64.StdEncoding.DecodeString(file.Nonce)
	if err != nil {
		return "", err
	}
	ct, err := base64.StdEncoding.DecodeString(file.Ciphertext)
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	if len(nonce) != gcm.NonceSize() {
		return "", errors.New("凭据 nonce 长度异常")
	}
	plain, err := gcm.Open(nil, nonce, ct, nil)
	if err != nil {
		return "", errors.New("凭据解密失败（主密钥不匹配？）")
	}
	var saved struct {
		Cookie string `json:"cookie"`
	}
	if err := json.Unmarshal(plain, &saved); err != nil {
		return "", fmt.Errorf("凭据明文格式无效：%w", err)
	}
	if strings.TrimSpace(saved.Cookie) == "" {
		return "", errors.New("凭据里没有 Cookie")
	}
	return saved.Cookie, nil
}

// rangeTest 只读前 n 字节，验证直链是否可用（分片大小按 4MB 风控上限设置）。
func rangeTest(ctx context.Context, rawURL, shareURL string, id identity, n int64) (int, int64, []byte, error) {
	if n > 4<<20 {
		n = 4 << 20
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return 0, 0, nil, err
	}
	// 直链只认客户端 UA（安卓 netdisk；见 AGENTS.md），桌面/浏览器 UA 会被拒。
	req.Header.Set("User-Agent", baidu.BaiduPCSUA)
	req.Header.Set("Referer", shareURL)
	req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", n-1))
	resp, err := (&http.Client{Timeout: 45 * time.Second}).Do(req)
	if err != nil {
		return 0, 0, nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, n+1))
	head := body
	if len(head) > 8 {
		head = head[:8]
	}
	return resp.StatusCode, int64(len(body)), head, nil
}

// rangeTestTry 用指定 UA/Cookie 做一次 Range 读取，返回状态/字节数/首字节/响应体。
func rangeTestTry(ctx context.Context, rawURL, referer, ua, cookie string, n int64) (int, int64, []byte, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return 0, 0, nil, "", err
	}
	if ua != "" {
		req.Header.Set("User-Agent", ua)
	}
	if referer != "" {
		req.Header.Set("Referer", referer)
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", n-1))
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	resp, err := (&http.Client{Timeout: 45 * time.Second}).Do(req)
	if err != nil {
		return 0, 0, nil, "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	head := body
	if len(head) > 8 {
		head = head[:8]
	}
	return resp.StatusCode, int64(len(body)), head, string(body), nil
}
