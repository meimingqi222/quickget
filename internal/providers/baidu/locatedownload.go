package baidu

// locatedownload 链路：转存到临时目录后用官方 PCS 接口换 CDN 直链。
// 参数形态来自本机官方客户端二进制与抓包交叉验证；敏感签名材料只存内存。

import (
	"context"
	"crypto/md5"
	crand "crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/meimingqi222/quickget/internal/core"
)

const (
	baiduLocatedownloadUA = "netdisk;P2SP;3.0.20.248;netdisk;8.10.5.101;PC;PC-Windows;10.0.26200;WindowsBaiduYunGuanJia"
	// 官方客户端（netdisk PC）形态的固定参数：提取码验证与 locatedownload 共用。
	baiduClientChannelID = "00000000000000000000000040000001"
	baiduClientAppVer    = "8.10.5.101"
	baiduP2PSDKVersion   = "3.0.20.248"
)

var baiduTransferDirMu sync.Mutex

func baiduDeviceIdentity(cookies string) (devuid, deviceid string) {
	bduss, _ := cookieNamed(cookies, "BDUSS")
	sum := md5.Sum([]byte(bduss))
	devuid = strings.ToUpper(hex.EncodeToString(sum[:]))
	n := binary.BigEndian.Uint64(sum[:8]) & math.MaxInt64
	if n == 0 {
		n = 1
	}
	return devuid, fmt.Sprint(n)
}

func (s baiduSession) createTransferDir(ctx context.Context, cookies, dir, bdstoken string) error {
	trimmed := SelectBaiduCookies(cookies)
	if bdstoken == "" {
		return errors.New("缺少 bdstoken，无法创建转存目录")
	}
	u := baiduHost + "/api/create?a=commit&channel=chunlei&web=1&app_id=" + baiduAppID + "&clienttype=0&bdstoken=" + BaiduEnc(bdstoken)
	h := http.Header{
		"User-Agent":   {"netdisk;12.24.6;piano;android-android;16;JSbridge4.4.0;jointBridge;1.1.0"},
		"Referer":      {"https://yun.baidu.com/disk/main"},
		"Content-Type": {"application/x-www-form-urlencoded; charset=UTF-8"},
	}
	body := "path=" + BaiduEnc(dir) + "&isdir=1&size&block_list=%5B%5D&method=post&dataType=json"
	resp, err := s.client.Do(core.Request{Ctx: ctx, Method: http.MethodPost, URL: u, Header: baiduCookieHeader(h, trimmed), Body: body, Timeout: 15 * time.Second})
	if err != nil {
		return err
	}
	text, err := resp.Text()
	if err != nil {
		return err
	}
	if !isSuccess(resp.StatusCode) {
		return fmt.Errorf("创建转存目录 HTTP %d", resp.StatusCode)
	}
	v, err := decodeJSON(text)
	if err != nil {
		return err
	}
	errno, _ := BaiduErrnoOf(v)
	if errno != 0 {
		return fmt.Errorf("创建转存目录 %s：%w", dir, baiduErrnoErrorShow(v, errno))
	}
	return nil
}

// transferDirExists 用 api/list 探测目录是否真实存在。不能用 api/create 试探：
// 百度对已存在路径仍会 errno=0 并自动创建 `<name>_yyyyMMdd_HHmmss` 副本。
func (s baiduSession) transferDirExists(ctx context.Context, cookies, dir string) (bool, error) {
	u := fmt.Sprintf("%s/api/list?dir=%s&order=time&desc=1&num=1&page=1&web=1&app_id=%s&clienttype=0",
		baiduHost, BaiduEnc(dir), baiduAppID)
	v, err := s.getJSONCtx(ctx, u, "https://yun.baidu.com/disk/main", cookies)
	if err != nil {
		return false, err
	}
	errno, err := BaiduErrnoOf(v)
	if err != nil {
		return false, err
	}
	if errno == 0 {
		return true, nil
	}
	if errno == -9 {
		return false, nil
	}
	logf("百度转存目录检查 errno=%d dir_tail=%s cookie_shape=%s", errno, baiduPathTail(dir), baiduCookieShape(cookies))
	return false, fmt.Errorf("检查转存目录 %s：%w", dir, baiduErrnoErrorShow(v, errno))
}

func (s baiduSession) ensureTransferDir(ctx context.Context, sess *baiduState, dir string) error {
	cookies := SelectBaiduCookies(sess.Cookies)
	bdstoken := sess.Bdstoken
	if bdstoken == "" {
		bdstoken = s.fetchBdstoken(sess.ShareURL, cookies)
	}
	if bdstoken == "" {
		return errors.New("缺少 bdstoken，无法创建转存目录")
	}
	sess.Bdstoken = bdstoken

	// 多任务/多批并发时父目录检查与创建必须串行；否则两个进程内 goroutine
	// 同时看到不存在，会重复 create，而百度会为后一次创建时间 suffix 副本。
	baiduTransferDirMu.Lock()
	defer baiduTransferDirMu.Unlock()
	for _, p := range []string{baiduSaveDir, baiduSaveDir + "/tmp", dir} {
		exists, err := s.transferDirExists(ctx, cookies, p)
		if err != nil {
			return err
		}
		if exists {
			continue
		}
		if err := s.createTransferDir(ctx, cookies, p, bdstoken); err != nil {
			return err
		}
	}
	return nil
}

func (s baiduSession) transferShareFile(ctx context.Context, sess *baiduState, fsID, dir string) (string, error) {
	paths, err := s.transferShareFiles(ctx, sess, []string{fsID}, dir)
	if err != nil {
		return "", err
	}
	return paths[fsID], nil
}

// transferShareFiles 一次转存整批 fsid。百度 fsidlist 本就是数组，100 个文件
// 不必串行打 100 次 transfer；响应通常按请求顺序返回，同时优先用 from_fs_id 对账。
func (s baiduSession) transferShareFiles(ctx context.Context, sess *baiduState, fsIDs []string, dir string) (map[string]string, error) {
	cookies := SelectBaiduCookies(sess.Cookies)
	if sess.Sekey != "" {
		cookies = setBDCLNDInCookie(cookies, BaiduEnc(sess.Sekey))
	}
	bdstoken := sess.Bdstoken
	if bdstoken == "" {
		bdstoken = s.fetchBdstoken(sess.ShareURL, cookies)
		sess.Bdstoken = bdstoken
	}
	u := fmt.Sprintf("%s/share/transfer?shareid=%s&from=%s&channel=chunlei&sekey=%s&ondup=newcopy&web=1&app_id=%s&clienttype=0",
		baiduHost, BaiduEnc(sess.ShareID), BaiduEnc(sess.UK), BaiduEnc(sess.Sekey), baiduAppID)
	if bdstoken != "" {
		u += "&bdstoken=" + BaiduEnc(bdstoken)
	}
	body := "fsidlist=" + BaiduEnc(jsonText(fsIDs)) + "&path=" + BaiduEnc(dir)
	v, err := s.postJSONCtx(ctx, u, sess.ShareURL, cookies, body)
	if err != nil {
		return nil, fmt.Errorf("share/transfer：%w", err)
	}
	errno, err := BaiduErrnoOf(v)
	if err != nil {
		return nil, fmt.Errorf("share/transfer：%w", err)
	}
	if errno != 0 {
		return nil, fmt.Errorf("share/transfer：%w", baiduErrnoErrorShow(v, errno))
	}
	extra, _ := v["extra"].(map[string]any)
	list, _ := extra["list"].([]any)
	if len(list) == 0 {
		return nil, errors.New("share/transfer 未返回转存文件")
	}
	out := make(map[string]string, len(fsIDs))
	for i, raw := range list {
		m, _ := raw.(map[string]any)
		to, _ := m["to"].(string)
		if to == "" {
			continue
		}
		from, _ := JSONAsString(m["from_fs_id"])
		if from == "" {
			from, _ = JSONAsString(m["from"])
		}
		if from == "" && i < len(fsIDs) {
			from = fsIDs[i]
		}
		if from != "" {
			out[from] = to
		}
	}
	for _, fsID := range fsIDs {
		if out[fsID] == "" {
			return nil, errors.New("share/transfer 响应缺少部分转存路径")
		}
	}
	return out, nil
}

// isBaiduTransientNetworkErr 判断换链过程里值得原地重试的瞬时网络/网关错误。
// 父 context 已取消时不重试；验证码、提取码、签名等业务错误也不在这里放大。
func isBaiduTransientNetworkErr(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, token := range []string{
		"context deadline exceeded", "connection reset", "connection refused", "broken pipe",
		"eof", "tls handshake timeout", "temporary failure", "server misbehaving",
		"http 429", "http 500", "http 502", "http 503", "http 504",
	} {
		if strings.Contains(msg, token) {
			return true
		}
	}
	return false
}

// locatedownloadWithRetry 对 d.pcs 的瞬时超时做短退避重试。真实任务中单个
// locatedownload 偶发 25s 超时；若立即回退 sharedownload，会把用户拖进验证码链路。
func (s baiduSession) locatedownloadWithRetry(ctx context.Context, cookies, filePath string) (string, error) {
	var last error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			logf("百度 locatedownload 瞬时失败，第 %d 次重试", attempt+1)
		}
		dlink, err := s.locatedownload(ctx, cookies, filePath)
		if err == nil {
			return dlink, nil
		}
		last = err
		if ctx.Err() != nil || !isBaiduTransientNetworkErr(err) {
			break
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(time.Duration(600*(attempt+1)) * time.Millisecond):
		}
	}
	return "", last
}

func (s baiduSession) locatedownload(ctx context.Context, cookies, filePath string) (string, error) {
	trimmed := SelectBaiduCookies(cookies)
	if _, ok := cookieNamed(trimmed, "BDUSS"); !ok {
		return "", errors.New("缺少 BDUSS，无法调用 locatedownload")
	}
	devuid, deviceid := baiduDeviceIdentity(trimmed)
	// 参数集 = 官方客户端实测最小可用集（2026-12 抓包 + 探针验证）：
	// 自有网盘路径 + clienttype=9 直接返回明文 urls，**不需要 psign/rand/sk**，
	// 也不需要 ant/dsize/dpkg/sd/ehps。
	// 依据：libkernel.dylib 的 assemble_psign 在 sk 缺失时会整段跳过
	//（"skip psign, no param (%1%) or no psign sk (%2%)"），且实测不带 psign 仍返回 6 条 CDN 直链。
	params := map[string]string{
		"app_id": baiduAppID, "channel": baiduClientChannelID, "check_blue": "1",
		"clienttype": "9", "deviceid": deviceid, "devuid": devuid,
		"dtype": "1", "eck": "1", "err_ver": "1.0", "es": "1", "esl": "1",
		"method": "locatedownload", "path": BaiduEnc(filePath),
		"ver": "4.0", "version": baiduP2PSDKVersion, "version_app": baiduClientAppVer, "vip": "0",
	}
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var q strings.Builder
	for i, k := range keys {
		if i > 0 {
			q.WriteByte('&')
		}
		q.WriteString(k)
		q.WriteByte('=')
		q.WriteString(params[k])
	}
	h := http.Header{
		"User-Agent":   {baiduLocatedownloadUA},
		"Accept":       {"*/*"},
		"Content-Type": {"application/x-www-form-urlencoded"},
	}
	resp, err := s.client.Do(core.Request{Ctx: ctx, Method: http.MethodPost, URL: "https://d.pcs.baidu.com/rest/2.0/pcs/file?" + q.String(), Header: baiduCookieHeader(h, trimmed), Body: "0", Timeout: 25 * time.Second})
	if err != nil {
		return "", err
	}
	text, err := resp.Text()
	if err != nil {
		return "", err
	}
	if !isSuccess(resp.StatusCode) {
		return "", fmt.Errorf("locatedownload HTTP %d", resp.StatusCode)
	}
	v, err := decodeJSON(text)
	if err != nil {
		return "", err
	}
	if n, ok := v["errno"].(json.Number); ok {
		errno, _ := n.Int64()
		if errno != 0 {
			return "", baiduErrnoErrorShow(v, errno)
		}
	} else if n, ok := v["error_code"].(json.Number); ok {
		errno, _ := n.Int64()
		if errno != 0 {
			return "", baiduErrnoErrorShow(v, errno)
		}
	} else if _, ok := v["urls"].([]any); !ok {
		return "", errors.New("locatedownload 响应缺少 errno/urls")
	}
	type candidate struct {
		url  string
		rank int
	}
	var best *candidate
	urls, _ := v["urls"].([]any)
	if len(urls) == 0 {
		urls, _ = v["bakurls"].([]any)
	}
	for _, raw := range urls {
		// 官方客户端返回的 urls 元素既可能是纯字符串，也可能是 {"url":..,"encrypt":..,"rank":..}。
		// 缺省 encrypt 表示明文；只有显式 encrypt=1 才需要 encrypt_key 解密（暂不支持）。
		var u, enc string
		var rank uint64
		switch x := raw.(type) {
		case string:
			u = x
		case map[string]any:
			u, _ = x["url"].(string)
			enc, _ = JSONAsString(x["encrypt"])
			rank = jsonUint(x["rank"])
		}
		if u == "" || enc == "1" || !strings.HasPrefix(u, "https://") {
			continue
		}
		r := int(rank)
		if r == 0 {
			r = 999
		}
		if best == nil || r < best.rank {
			best = &candidate{url: u, rank: r}
		}
	}
	if best == nil {
		return "", errors.New("locatedownload 没有返回明文 CDN 直链")
	}
	return best.url, nil
}

// transferShareFilesSyncBatches 按最多 10 个一组转存。实测 20 个一组时百度改为
// 异步任务（只返回 task_id 与“文件转存中”），没有立即可用于 locatedownload 的路径。
func (s baiduSession) transferShareFilesSyncBatches(ctx context.Context, sess *baiduState, fsIDs []string, dir string) (map[string]string, error) {
	out := make(map[string]string, len(fsIDs))
	const syncBatchLimit = 10
	for start := 0; start < len(fsIDs); start += syncBatchLimit {
		end := min(start+syncBatchLimit, len(fsIDs))
		part := fsIDs[start:end]
		var got map[string]string
		var err error
		for attempt := 0; attempt < 2; attempt++ {
			got, err = s.transferShareFiles(ctx, sess, part, dir)
			if err == nil {
				break
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(400*(attempt+1)) * time.Millisecond):
			}
		}
		if err != nil {
			return nil, err
		}
		for k, v := range got {
			out[k] = v
		}
	}
	return out, nil
}

// resolveChunkViaTransferLocate 用转存 + locatedownload 换链。取链成功立即删除临时文件；
// appall/baidupcs 直链自身带签名，官方客户端抓包中后续下载不再依赖转存路径存在。
func (s baiduSession) resolveChunkViaTransferLocate(ctx context.Context, sess *baiduState, chunk []core.ShareEnumItem) ([]core.ResolvedFile, error) {
	if len(chunk) == 0 {
		return nil, nil
	}
	cookies := SelectBaiduCookies(sess.Cookies)
	dir := fmt.Sprintf("%s/tmp/%d", baiduSaveDir, time.Now().UnixNano())
	if err := s.ensureTransferDir(ctx, sess, dir); err != nil {
		return nil, err
	}

	fsIDs := make([]string, 0, len(chunk))
	for _, it := range chunk {
		fsIDs = append(fsIDs, it.FsID)
	}
	transfers, err := s.transferShareFilesSyncBatches(ctx, sess, fsIDs, dir)
	if err != nil {
		// transferShareFilesSyncBatches 内部按 10 个一组转存；中途失败时前几组
		// 可能已经成功。此时还没有 ResolvedFile 可交给上层兜底清理，必须直接
		// 递归删除本批目录，否则会在 /QuickGet/tmp 下留下非空孤儿目录。
		_ = BaiduDeleteFilesWithToken(cookies, []string{dir}, sess.Bdstoken)
		return nil, err
	}

	paths := make([]string, len(chunk))
	transferred := make([]string, 0, len(chunk))
	for i, it := range chunk {
		paths[i] = transfers[it.FsID]
		if paths[i] == "" {
			_ = BaiduDeleteFilesWithToken(cookies, []string{dir}, sess.Bdstoken)
			return nil, errors.New("share/transfer 响应缺少转存路径")
		}
		transferred = append(transferred, paths[i])
	}
	success := false
	defer func() {
		if !success {
			_ = BaiduDeleteFilesWithToken(cookies, append(append([]string{}, transferred...), dir), sess.Bdstoken)
		}
	}()

	type locateResult struct {
		idx   int
		dlink string
		err   error
	}
	results := make(chan locateResult, len(chunk))
	sem := make(chan struct{}, 6)
	var wg sync.WaitGroup
	for i, to := range paths {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		wg.Add(1)
		go func(idx int, path string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				results <- locateResult{idx: idx, err: ctx.Err()}
				return
			}
			dlink, err := s.locatedownloadWithRetry(ctx, cookies, path)
			results <- locateResult{idx: idx, dlink: dlink, err: err}
		}(i, to)
	}
	wg.Wait()
	close(results)

	dlinks := make([]string, len(chunk))
	var firstErr error
	for res := range results {
		if res.err != nil && firstErr == nil {
			firstErr = res.err
		}
		dlinks[res.idx] = res.dlink
	}
	if firstErr != nil {
		return nil, firstErr
	}

	// 先同步删除文件，再删空目录。直链自身带签名，官方客户端抓包中后续下载不依赖转存文件存活。
	cleanupErr := BaiduDeleteFilesWithToken(cookies, transferred, sess.Bdstoken)
	if cleanupErr == nil {
		cleanupErr = BaiduDeleteFilesWithToken(cookies, []string{dir}, sess.Bdstoken)
	}
	if cleanupErr != nil {
		logf("百度转存清理失败，保留下载后二次清理：%v", cleanupErr)
	}
	success = true

	out := make([]core.ResolvedFile, 0, len(chunk))
	for i, it := range chunk {
		transferPath := ""
		if cleanupErr != nil {
			transferPath = paths[i]
		}
		out = append(out, core.ResolvedFile{
			Dlink: dlinks[i], Filename: it.Name, Size: it.Size, FsID: it.FsID, RelPath: it.RelPath,
			TransferPath: transferPath, NeedsCookies: false, ExpiresAt: time.Now().Unix() + baiduDlinkValidSecs,
		})
	}
	return out, nil
}

// verifySharePwdClient 用官方客户端形态（clienttype=8）执行 POST /share/verify。
//
// 网页形态（clienttype=0）在风控期会直接回 -62 并弹图形验证码；客户端形态实测
// errno=0 且正常下发 randsk/BDCLND（依据：对同一分享、同一账号的对照实测）。
func (s baiduSession) verifySharePwdClient(ctx context.Context, listSurl, pwd, referer, cookies string) (string, int64) {
	if strings.TrimSpace(pwd) == "" {
		return "", 0
	}
	devuid, _ := baiduDeviceIdentity(cookies)
	ts := time.Now().Unix()
	tsStr := fmt.Sprint(ts)
	q := url.Values{}
	q.Set("clienttype", "8")
	q.Set("channel", baiduClientChannelID)
	q.Set("version", baiduClientAppVer)
	q.Set("devuid", devuid)
	q.Set("win64", "1")
	q.Set("rand", baiduRandHex(20))
	q.Set("time", tsStr)
	q.Set("rand2", baiduRandHex(20))
	q.Set("vip", "2")
	q.Set("logid", base64.StdEncoding.EncodeToString([]byte(tsStr+","+fmt.Sprint(1000+time.Now().Nanosecond()%90000))))
	q.Set("surl", listSurl)
	q.Set("bioc", "1")
	u := baiduHost + "/share/verify?" + q.Encode()
	h := http.Header{
		"User-Agent":       {baiduLocatedownloadUA},
		"Referer":          {referer},
		"Origin":           {baiduHost},
		"X-Requested-With": {"XMLHttpRequest"},
		"Content-Type":     {"application/x-www-form-urlencoded"},
	}
	resp, err := s.client.Do(core.Request{Ctx: ctx, Method: http.MethodPost, URL: u, Header: baiduCookieHeader(h, s.mergedCookies(u, referer, cookies)), Body: "pwd=" + BaiduEnc(pwd), Timeout: 20 * time.Second})
	if err != nil {
		logf("百度 share/verify(clienttype=8) 请求失败：%v", err)
		return "", -1
	}
	core.AbsorbShareCookies(referer, resp.Cookies())
	text, err := resp.Text()
	if err != nil {
		return "", -1
	}
	v, err := decodeJSON(text)
	if err != nil {
		return "", -1
	}
	errno, _ := BaiduErrnoOf(v)
	randsk, _ := v["randsk"].(string)
	if randsk == "" {
		logf("百度 share/verify(clienttype=8) 未返回 randsk：errno=%d", errno)
		return "", errno
	}
	return randsk, 0
}

// verifySharePwdPreferred 优先用客户端形态验证提取码（避开网页形态的 -62 风控），
// 失败再退回网页形态（兼容旧账号/旧接口，并沿用其验证码挑战逻辑）。
func (s baiduSession) verifySharePwdPreferred(ctx context.Context, listSurl, pwd, bdstoken, logid, referer, cookies, vcode, vcodeStr string) (string, int64) {
	if randsk, errno := s.verifySharePwdClient(ctx, listSurl, pwd, referer, cookies); errno == 0 && randsk != "" {
		logf("百度 share/verify 走客户端形态(clienttype=8)成功")
		return randsk, 0
	}
	logf("百度 share/verify 客户端形态未成功，退回网页形态(clienttype=0)")
	return s.verifySharePwd(listSurl, pwd, bdstoken, logid, referer, cookies, vcode, vcodeStr)
}

// baiduRandHex 生成 n 字节随机数的十六进制串（客户端 rand/rand2 形态）。
func baiduRandHex(n int) string {
	b := make([]byte, n)
	if _, err := crand.Read(b); err != nil {
		return strings.Repeat("0", n*2)
	}
	return hex.EncodeToString(b)
}

// baiduPathTail 只返回路径末段：日志排障够用，同时不把账号内目录结构写进日志。
func baiduPathTail(p string) string {
	if i := strings.LastIndexByte(p, '/'); i >= 0 && i+1 < len(p) {
		return p[i+1:]
	}
	return p
}
