package baidu

// 百度网盘多文件 / 多级文件夹分享支持：
//   - Stage 0（BaiduProbeShareRoot）：轻量顶层探测（1 次 share/list），<1s 即可判断单文件还是多文件/文件夹，
//     提取分享根名与公共路径前缀，供桌面端立刻建任务并“边扫边下”；
//   - Stage 1（BaiduStreamEnumerate / BaiduEnumerateShare）：8 并发动态工作池递归分页枚举整棵目录树，
//     每发现一批文件立刻通过 onBatch 回调吐出（流式边扫边下）：
//     * 优先通道（已注册 baidureverse）：sharedownload context + islist=1 + start/limit=1000 并发展开
//       （单页 1000 条且顺带直接拿到 dlink，单页/单目录容错重试不推倒重来）；
//     * 标准回退通道：Web /share/list?dir=<path>&page=1..N&num=100 8 并发 BFS + cur_total 并行翻页；
//   - Stage 2（BaiduResolveBatch）：对指定一批文件按需换取新鲜直链（每批 <=50 个），
//     自动复用或刷新 tplconfig 签名。

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/meimingqi222/quickget/internal/core"
)

// baiduState 是百度插件私有会话状态（挂在 core.ShareEnumResult.State 上，不暴露给内核或其他插件）。
type baiduState struct {
	ShareURL  string
	ShareID   string
	UK        string
	ListSurl  string
	TplSurl   string
	Sekey     string
	Bdstoken  string
	Logid     string
	JSToken   string
	Cookies   string
	Sign      string
	Timestamp string
	SignAt    int64
	signCache *baiduSignCache
	// Vcode/VcodeStr 是上层收集到的图形验证码答案与配套串，仅一次性有效。
	Vcode      string
	VcodeStr   string
	StartDir   string
	BasePrefix string
	TopFiles   []ShareFile
	// BDCLND 记录 verify 换来的新鲜 randsk，经 res.Extra 回传给上层持久化进凭据库；
	// 凭据里有了它，下次会话直接跳过 verify（风控期 verify 自身会被 -62 挑战）。
	BDCLND string
	// dirWarnings 累积枚举中重试后仍失败的子目录；单个目录抖动不再拖垮整个扫描。
	dirWarnings *baiduDirWarnings
	// failedTopDirs 记录整树 sharedownload 失败的顶层目录，避免后续窗口反复重复试错。
	failedTopDirs *baiduFailedTopDirs
}

type baiduFailedTopDirs struct {
	mu   sync.Mutex
	dirs map[string]bool
}

func newBaiduFailedTopDirs() *baiduFailedTopDirs {
	return &baiduFailedTopDirs{dirs: make(map[string]bool)}
}

func (f *baiduFailedTopDirs) has(dir string) bool {
	if f == nil || dir == "" {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.dirs[dir]
}

func (f *baiduFailedTopDirs) add(dir string) {
	if f == nil || dir == "" {
		return
	}
	f.mu.Lock()
	if f.dirs == nil {
		f.dirs = make(map[string]bool)
	}
	f.dirs[dir] = true
	f.mu.Unlock()
}

// baiduSignCache lets enumeration and download batches share one short-lived signature.
type baiduSignCache struct {
	mu        sync.Mutex
	sign      string
	timestamp string
	at        int64
}

func newBaiduSignCache(browser *core.BaiduShareSignature) *baiduSignCache {
	cache := &baiduSignCache{}
	if browser == nil || len(browser.Sign) != 40 {
		return cache
	}
	for i := range len(browser.Sign) {
		if !core.IsHex(browser.Sign[i]) {
			return cache
		}
	}
	at, err := strconv.ParseInt(browser.Timestamp, 10, 64)
	now := time.Now().Unix()
	if err == nil && at > now-baiduSignTTLSecs && at <= now+30 {
		cache.sign, cache.timestamp, cache.at = browser.Sign, browser.Timestamp, at
	}
	return cache
}

// baiduDirWarnings 记录枚举期间始终无法展开的子目录，用于事后向调用方告警。
// 用独立结构持有锁，避免 baiduState 按值克隆时复制互斥锁。
type baiduDirWarnings struct {
	mu   sync.Mutex
	dirs []string
}

func (w *baiduDirWarnings) add(dir string) {
	if w == nil {
		return
	}
	w.mu.Lock()
	w.dirs = append(w.dirs, dir)
	w.mu.Unlock()
}

func (w *baiduDirWarnings) snapshot() []string {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.dirs...)
}

func (w *baiduDirWarnings) count() int {
	if w == nil {
		return 0
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.dirs)
}

func cloneBaiduState(res *core.ShareEnumResult) (*baiduState, error) {
	if res == nil {
		return nil, errors.New("缺少分享会话")
	}
	var st baiduState
	switch v := res.State.(type) {
	case baiduState:
		st = v
	case *baiduState:
		if v == nil {
			return nil, errors.New("百度会话状态为空")
		}
		st = *v
	default:
		return nil, errors.New("百度会话状态无效")
	}
	if st.ShareURL == "" {
		st.ShareURL = res.ShareURL
	}
	if st.ShareID == "" {
		st.ShareID = res.ShareID
	}
	if st.UK == "" {
		st.UK = res.UK
	}
	return &st, nil
}

const (
	// baiduDlinkValidSecs：百度 sharedownload dlink 默认 expires=8h，留 1 小时安全余量。
	baiduDlinkValidSecs = 7 * 3600
	// baiduSignTTLSecs：tplconfig sign/timestamp 缓存复用窗口。
	baiduSignTTLSecs = 4 * 60
	// baiduShareListPageSize：Web /share/list 单页拉取条数（服务端上限 100）。
	baiduShareListPageSize = 100
	// baiduContextPageSize：sharedownload context/islist=1 单页拉取条数（官方客户端抓包 limit=1000）。
	baiduContextPageSize = 1000
	// baiduDirScanWorkers：目录树 BFS 并发工作协程数，大幅加速数百/数千子目录扫描。
	baiduDirScanWorkers = 8
	// baiduResolveBatchSize：单次 sharedownload 请求最大 fid 数。风控期验证码按
	// 调用次数计，批越大同样文件量触发挑战越少。
	baiduResolveBatchSize = 100
	// baiduMaxEnumDepth / baiduMaxEnumFiles：防恶意循环目录或超大分享耗尽内存。
	baiduMaxEnumDepth = 32
	baiduMaxEnumFiles = 50000
	// baiduDirListAttempts：单个子目录枚举的最大尝试次数（首次 + 2 次退避重试）。
	baiduDirListAttempts = 3
	// baiduDirAbortInitialFails：扫描开局尚无成功目录时的连续失败阈值，达到即判定
	// 系统性故障（Cookie/签名失效）中止扫描，避免把整体失效误报成部分缺失。
	baiduDirAbortInitialFails = 5
	// baiduDirSkipCap：单次扫描允许跳过的失败目录上限，超过视为系统性故障中止。
	baiduDirSkipCap = 64
)

// ExtractBaiduHashDir 从分享页 URL 的 hash（如 `#list/path=%2F示例资料%2F项目文档&vmode=list`）
// 提取用户当前停留的子目录路径；根目录 `/` 或不存在时返回空串。
func ExtractBaiduHashDir(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Fragment == "" {
		return ""
	}
	frag := u.Fragment
	if idx := strings.Index(frag, "path="); idx >= 0 {
		rest := frag[idx+len("path="):]
		if amp := strings.IndexByte(rest, '&'); amp >= 0 {
			rest = rest[:amp]
		}
		dir := core.PercentDecodeLossy(rest)
		dir = strings.TrimSpace(dir)
		if dir != "" && dir != "/" {
			if !strings.HasPrefix(dir, "/") {
				dir = "/" + dir
			}
			return strings.TrimRight(dir, "/")
		}
	}
	return ""
}

// cleanShareDir 规范化百度网盘分享内目录路径（以 `/` 开头，不以 `/` 结尾）。
func cleanShareDir(dir string) string {
	dir = strings.TrimSpace(dir)
	if dir == "" || dir == "/" {
		return ""
	}
	if !strings.HasPrefix(dir, "/") {
		dir = "/" + dir
	}
	return strings.TrimRight(dir, "/")
}

// baiduShareAccess 优先复用 Cookie 中已有的 BDCLND；req.Sekey 在百度侧表示提取码，
// 不能覆盖 BDCLND，否则带提取码的任务会反复走 verify 并触发风控验证码。
func baiduShareAccess(cookies, shareURL string, reqSekey *string) (sekey, pwd string, fromBDCLND bool) {
	sekey, fromBDCLND = BDCLNDFromCookies(cookies)
	pwd = pwdFromURL(shareURL)
	if pwd == "" && reqSekey != nil {
		pwd = strings.TrimSpace(*reqSekey)
	}
	return sekey, pwd, fromBDCLND
}

// baiduVerifyAnswers 只把分享提取码验证码交给 share/verify；sharedownload 验证码必须留给换链接口。
func baiduVerifyAnswers(req core.NetdiskRequest) (vcode, vcodeStr string) {
	if req.CaptchaKind == core.CaptchaKindShareDownload {
		return "", ""
	}
	return req.Vcode, req.VcodeStr
}

// baiduClearConsumedVerifyAnswer 防止已消费的提取码验证码被再次发给 sharedownload。
func baiduClearConsumedVerifyAnswer(req *core.NetdiskRequest) {
	if req.CaptchaKind != core.CaptchaKindShareDownload {
		req.Vcode, req.VcodeStr = "", ""
	}
}

// isBaiduShareAccessError 只识别“分享访问凭证可能失效”的错误，避免网络抖动时无谓重试 verify。
func isBaiduShareAccessError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	for _, errno := range []int64{-9, -12, -33, 105} {
		if strings.Contains(msg, BaiduErrnoMessage(errno)) {
			return true
		}
	}
	return false
}

// refreshBaiduShareAccess 在复用 BDCLND 后仍无法访问分享时，用提取码重新换取 randsk。
func (s baiduSession) refreshBaiduShareAccess(ctx context.Context, req core.NetdiskRequest, listSurl, pwd, bdstoken, logid string, sess *baiduState) (string, error) {
	vcode, vcodeStr := baiduVerifyAnswers(req)
	randsk, verifyErrno := s.verifySharePwdPreferred(ctx, listSurl, pwd, bdstoken, logid, req.ShareURL, sess.Cookies, vcode, vcodeStr)
	if verifyErrno == baiduErrnoNeedVerify {
		return "", s.captchaChallenge(ctx, req.ShareURL, sess.Cookies, errors.New("提取码验证需要输入图形验证码"))
	}
	if randsk == "" {
		return "", fmt.Errorf("share/verify：%s", BaiduErrnoMessage(verifyErrno))
	}
	if req.CaptchaKind != core.CaptchaKindShareDownload {
		sess.Vcode, sess.VcodeStr = "", ""
	}
	sess.Cookies = setBDCLNDInCookie(sess.Cookies, randsk)
	if decoded := core.PercentDecodeLossy(randsk); decoded != "" {
		sess.Sekey = decoded
	}
	sess.BDCLND = randsk
	sess.SignAt = 0
	sess.signCache = newBaiduSignCache(nil)
	return randsk, nil
}

// BaiduPrepareSession 为已有 Manifest 的聚合任务恢复分享会话，跳过目录树重扫。
func BaiduPrepareSession(ctx context.Context, req core.NetdiskRequest, rawCookies, ua, shareID, uk string) (*core.ShareEnumResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if !IsBaiduShareURL(req.ShareURL) {
		return nil, fmt.Errorf("不是百度网盘分享链接：%s", req.ShareURL)
	}
	tplSurl, listSurl, err := ParseBaiduSurls(req.ShareURL)
	if err != nil {
		return nil, err
	}
	client, err := core.NewAPIHTTPClient(ua, "")
	if err != nil {
		return nil, err
	}
	s := baiduSession{client}
	cookies := SelectBaiduCookies(rawCookies)

	jsToken := strings.TrimSpace(req.JSToken)
	var pageHTML string
	var fetchedHTML bool
	if len(jsToken) < 32 || !baiduCookieNamed(cookies, "STOKEN") {
		if html, ok := s.fetchHTMLCtx(ctx, req.ShareURL, cookies); ok {
			pageHTML, fetchedHTML = html, true
			if fresh, _ := ExtractJSToken(html); fresh != "" {
				jsToken = fresh
			}
		}
		if len(jsToken) < 32 {
			jsToken = ""
		}
		// 分享页/重定向链补发的 STOKEN 在 client jar 里；固化进 sess.Cookies，
		// 后续换新 client 的 ResolveBatch/ensureFreshSign 也能继续带上。
		cookies = s.mergedCookies(req.ShareURL, req.ShareURL, cookies)
	}
	logid, _ := LogidFromCookies(cookies)
	var bdstoken string
	if fetchedHTML {
		bdstoken, _ = bdstokenFromHTML(pageHTML)
	}
	if bdstoken == "" {
		bdstoken = s.fetchBdstoken(req.ShareURL, cookies)
	}
	sekey, pwd, sekeyFromBDCLND := baiduShareAccess(cookies, req.ShareURL, req.Sekey)
	freshBDCLND := ""
	// Cookie 里的 BDCLND 就是现成的 randsk：跳过 verify——风控期 verify 自身会
	// 被 -62 挑战，能绕开一次人工验证是一次。若 BDCLND 过期或属于其他分享，
	// 后续 sharedownload 会以 sekey 相关 errno 报错而非静默错数据。
	if pwd != "" && !sekeyFromBDCLND {
		// 先不带 vcode 验证：验证码答案是一次性的，verify 会把它消耗掉，
		// 导致后面 sharedownload 拿到已作废的 vcode_str 永远 -20。
		// 仅当 verify 自己回 -62（验证端也在挑战）时才用答案重试。
		randsk, verifyErrno := s.verifySharePwdPreferred(ctx, listSurl, pwd, bdstoken, logid, req.ShareURL, cookies, "", "")
		if verifyErrno == baiduErrnoNeedVerify {
			vcode, vcodeStr := baiduVerifyAnswers(req)
			if vcode != "" {
				randsk, verifyErrno = s.verifySharePwdPreferred(ctx, listSurl, pwd, bdstoken, logid, req.ShareURL, cookies, vcode, vcodeStr)
			}
		}
		if verifyErrno == baiduErrnoNeedVerify {
			// 提取码验证被风控要求图形验证码：取码并把挑战抛给上层收集答案。
			return nil, s.captchaChallenge(ctx, req.ShareURL, cookies, errors.New("提取码验证需要输入图形验证码"))
		}
		if randsk != "" {
			cookies = setBDCLNDInCookie(cookies, randsk)
			freshBDCLND = randsk
			baiduClearConsumedVerifyAnswer(&req)
			if decoded := core.PercentDecodeLossy(randsk); decoded != "" {
				sekey = decoded
			}
		}
	}
	cookies = s.mergedCookies(req.ShareURL, req.ShareURL, cookies)
	st := &baiduState{
		ShareURL:      req.ShareURL,
		ShareID:       shareID,
		UK:            uk,
		ListSurl:      listSurl,
		TplSurl:       tplSurl,
		Sekey:         sekey,
		Bdstoken:      bdstoken,
		Logid:         logid,
		JSToken:       jsToken,
		Cookies:       cookies,
		signCache:     newBaiduSignCache(req.BaiduSignature),
		Vcode:         req.Vcode,
		VcodeStr:      req.VcodeStr,
		BDCLND:        freshBDCLND,
		failedTopDirs: newBaiduFailedTopDirs(),
	}
	// 如果旧 Manifest 未保存 ShareID/UK，则只查一页顶层补全。
	if st.ShareID == "" || st.UK == "" {
		top, err := s.listShareDirAllPages(ctx, st, "")
		if err != nil && pwd != "" && sekeyFromBDCLND && isBaiduShareAccessError(err) {
			logf("百度复用 BDCLND 访问分享失败，重新验证提取码：%v", err)
			if fresh, refreshErr := s.refreshBaiduShareAccess(ctx, req, listSurl, pwd, bdstoken, logid, st); refreshErr == nil {
				freshBDCLND = fresh
				top, err = s.listShareDirAllPages(ctx, st, "")
			} else {
				return nil, refreshErr
			}
		}
		if err != nil {
			return nil, fmt.Errorf("share/list：%v", err)
		}
		st.ShareID = top.ShareID
		st.UK = top.UK
	}
	res := &core.ShareEnumResult{
		Provider: "baidu",
		ShareURL: req.ShareURL,
		ShareID:  st.ShareID,
		UK:       st.UK,
		State:    *st,
	}
	if freshBDCLND != "" {
		res.Extra = map[string]string{"bdclnd": freshBDCLND}
	}
	return res, nil
}

// BaiduProbeShareRoot 执行 Stage 0 轻量探测：验证提取码并仅拉取起始层目录。
// 通常 <1s 返回，可用于立即决定单文件/聚合文件夹任务并启动流式“边扫边下”。
func BaiduProbeShareRoot(ctx context.Context, req core.NetdiskRequest, rawCookies, ua string) (*core.ShareEnumResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	client, err := core.NewAPIHTTPClient(ua, "")
	if err != nil {
		return nil, err
	}
	return (baiduSession{client}).probeShareRoot(ctx, req, rawCookies)
}

func (s baiduSession) probeShareRoot(ctx context.Context, req core.NetdiskRequest, rawCookies string) (*core.ShareEnumResult, error) {
	if !IsBaiduShareURL(req.ShareURL) {
		return nil, fmt.Errorf("不是百度网盘分享链接：%s", req.ShareURL)
	}
	tplSurl, listSurl, err := ParseBaiduSurls(req.ShareURL)
	if err != nil {
		return nil, err
	}
	cookies := SelectBaiduCookies(rawCookies)

	jsToken := strings.TrimSpace(req.JSToken)
	var pageHTML string
	var fetchedHTML bool
	if len(jsToken) < 32 || !baiduCookieNamed(cookies, "STOKEN") {
		if html, ok := s.fetchHTMLCtx(ctx, req.ShareURL, cookies); ok {
			pageHTML, fetchedHTML = html, true
			if fresh, _ := ExtractJSToken(html); fresh != "" {
				jsToken = fresh
			}
		}
		if len(jsToken) < 32 {
			jsToken = ""
		}
		// 分享页/重定向链补发的 STOKEN 在 client jar 里；固化进 sess.Cookies，
		// 后续换新 client 的 ResolveBatch/ensureFreshSign 也能继续带上。
		cookies = s.mergedCookies(req.ShareURL, req.ShareURL, cookies)
	}
	logid, _ := LogidFromCookies(cookies)
	_, hasBDCLND := BDCLNDFromCookies(cookies)
	logf("百度探测：BDUSS=%t BDCLND=%t jsToken=%t logid=%t cookie_bytes=%d",
		HasBDUSS(cookies), hasBDCLND, jsToken != "", logid != "", len(cookies))

	var bdstoken string
	if fetchedHTML {
		bdstoken, _ = bdstokenFromHTML(pageHTML)
	}
	if bdstoken == "" {
		bdstoken = s.fetchBdstoken(req.ShareURL, cookies)
	}

	sekey, pwd, sekeyFromBDCLND := baiduShareAccess(cookies, req.ShareURL, req.Sekey)
	freshBDCLND := ""
	// Cookie 里的 BDCLND 就是现成的 randsk：跳过 verify 绕开风控期的 -62 挑战。
	if pwd != "" && !sekeyFromBDCLND {
		vcode, vcodeStr := baiduVerifyAnswers(req)
		randsk, verifyErrno := s.verifySharePwdPreferred(ctx, listSurl, pwd, bdstoken, logid, req.ShareURL, cookies, vcode, vcodeStr)
		if verifyErrno == baiduErrnoNeedVerify {
			// 提取码验证被风控要求图形验证码：取码并把挑战抛给上层收集答案。
			return nil, s.captchaChallenge(ctx, req.ShareURL, cookies, errors.New("提取码验证需要输入图形验证码"))
		}
		if randsk != "" {
			cookies = setBDCLNDInCookie(cookies, randsk)
			freshBDCLND = randsk
			baiduClearConsumedVerifyAnswer(&req)
			if decoded := core.PercentDecodeLossy(randsk); decoded != "" {
				sekey = decoded
			}
		}
	}

	cookies = s.mergedCookies(req.ShareURL, req.ShareURL, cookies)

	startDir := cleanShareDir(req.Dir)
	if startDir == "" {
		startDir = ExtractBaiduHashDir(req.ShareURL)
	}

	st := &baiduState{
		ShareURL:      req.ShareURL,
		ListSurl:      listSurl,
		TplSurl:       tplSurl,
		Sekey:         sekey,
		Bdstoken:      bdstoken,
		Logid:         logid,
		JSToken:       jsToken,
		Cookies:       cookies,
		signCache:     newBaiduSignCache(req.BaiduSignature),
		Vcode:         req.Vcode,
		VcodeStr:      req.VcodeStr,
		StartDir:      startDir,
		BDCLND:        freshBDCLND,
		failedTopDirs: newBaiduFailedTopDirs(),
	}

	topInfo, err := s.listShareDirAllPages(ctx, st, startDir)
	if err != nil && pwd != "" && sekeyFromBDCLND && isBaiduShareAccessError(err) {
		logf("百度复用 BDCLND 访问分享失败，重新验证提取码：%v", err)
		if fresh, refreshErr := s.refreshBaiduShareAccess(ctx, req, listSurl, pwd, bdstoken, logid, st); refreshErr == nil {
			freshBDCLND = fresh
			topInfo, err = s.listShareDirAllPages(ctx, st, startDir)
		} else {
			return nil, refreshErr
		}
	}
	if err != nil {
		return nil, fmt.Errorf("share/list：%v", err)
	}
	st.ShareID = topInfo.ShareID
	st.UK = topInfo.UK

	topFiles := topInfo.Files
	if len(req.Fids) > 0 {
		want := make(map[string]bool, len(req.Fids))
		for _, id := range req.Fids {
			want[strings.TrimSpace(id)] = true
		}
		var filtered []ShareFile
		for _, f := range topFiles {
			if want[f.FsID] {
				filtered = append(filtered, f)
			}
		}
		if len(filtered) > 0 {
			topFiles = filtered
		}
	}
	if len(topFiles) == 0 {
		return nil, errors.New("分享里没有可下载的文件（空文件夹）")
	}
	st.TopFiles = topFiles

	// 预先推导根文件夹名与公共目录前缀，便于流式枚举时 O(1) 计算每个子文件的相对路径。
	basePrefix, rootName := deriveShareRootAndPrefix(startDir, topInfo.Title, topFiles)
	st.BasePrefix = basePrefix

	res := &core.ShareEnumResult{
		Provider: "baidu",
		ShareURL: req.ShareURL,
		RootName: rootName,
		ShareID:  st.ShareID,
		UK:       st.UK,
		State:    *st,
	}
	if freshBDCLND != "" {
		res.Extra = map[string]string{"bdclnd": freshBDCLND}
	}

	// 若顶层只有 1 个普通文件（无子目录），顺手填好 Files 供单文件快路径使用。
	if len(topFiles) == 1 && !topFiles[0].IsDir {
		f := topFiles[0]
		name := sanitizeRootName(f.Name, "download")
		res.Files = []core.ShareEnumItem{{
			FsID:       f.FsID,
			Name:       name,
			RelPath:    name,
			ServerPath: f.Path,
			Size:       f.Size,
			MD5:        f.MD5,
		}}
		res.TotalSize = f.Size
		res.SingleFile = true
	}
	return res, nil
}

// deriveShareRootAndPrefix 根据起始层信息预判公共目录前缀与根名称：
//   - 单文件夹分享（如 `/示例资料/项目文档`）-> prefix="/示例资料/项目文档", root="项目文档"；
//   - 指定子目录分享 -> prefix=startDir, root=path.Base(startDir)；
//   - 顶层多并列文件/目录 -> prefix=共同父目录, root=shareTitle 或首项名。
func deriveShareRootAndPrefix(startDir, shareTitle string, topFiles []ShareFile) (string, string) {
	if startDir != "" {
		return startDir, sanitizeRootName(path.Base(startDir), "百度网盘分享")
	}
	if len(topFiles) == 1 && topFiles[0].IsDir {
		p := cleanShareDir(topFiles[0].Path)
		name := topFiles[0].Name
		if name == "" && p != "" {
			name = path.Base(p)
		}
		return p, sanitizeRootName(name, "百度网盘分享")
	}
	// 顶层多个并列项：取它们的公共父目录作为前缀。
	var prefix string
	for i, f := range topFiles {
		p := cleanShareDir(f.Path)
		if p == "" {
			continue
		}
		parent := path.Dir(p)
		if parent == "." || parent == "/" {
			parent = ""
		}
		if i == 0 {
			prefix = parent
		} else if prefix != parent {
			prefix = commonDirPrefix(prefix, parent)
		}
	}
	hint := strings.Trim(strings.ReplaceAll(strings.TrimSpace(shareTitle), `\`, "/"), "/")
	if idx := strings.LastIndexByte(hint, '/'); idx >= 0 {
		hint = hint[idx+1:]
	}
	if hint == "" && len(topFiles) > 0 {
		hint = topFiles[0].Name
	}
	return prefix, sanitizeRootName(hint, "百度网盘分享")
}

func commonDirPrefix(a, b string) string {
	sa := strings.Split(strings.Trim(a, "/"), "/")
	sb := strings.Split(strings.Trim(b, "/"), "/")
	n := min(len(sa), len(sb))
	k := 0
	for k < n && sa[k] == sb[k] {
		k++
	}
	if k == 0 {
		return ""
	}
	return "/" + strings.Join(sa[:k], "/")
}

// BaiduStreamEnumerate 基于已探测的 sess 执行 8 并发流式目录树枚举，
// 每扫描出一批叶子文件即规范化相对路径并通过 onBatch 实时回调（适合边扫边下）。
func BaiduStreamEnumerate(
	ctx context.Context,
	res *core.ShareEnumResult,
	req core.NetdiskRequest,
	ua string,
	onBatch func([]core.ShareEnumItem),
	onProgress func(core.EnumProgress),
) error {
	if ctx == nil {
		ctx = context.Background()
	}
	sess, err := cloneBaiduState(res)
	if err != nil {
		return err
	}
	if req.Vcode != "" && req.CaptchaKind != core.CaptchaKindShareVerify {
		sess.Vcode = req.Vcode
		sess.VcodeStr = req.VcodeStr
	}
	sess.dirWarnings = &baiduDirWarnings{}
	client, err := core.NewAPIHTTPClient(ua, "")
	if err != nil {
		return err
	}
	s := baiduSession{client}

	var wantFids map[string]bool
	if len(req.Fids) > 0 {
		wantFids = make(map[string]bool, len(req.Fids))
		for _, id := range req.Fids {
			if id = strings.TrimSpace(id); id != "" {
				wantFids[id] = true
			}
		}
	}

	var emitMu sync.Mutex
	usedLower := make(map[string]int)
	seenFile := make(map[string]bool)
	progress := core.EnumProgress{DirsScanned: 1}
	var allCollected []core.ShareEnumItem
	var reachedLimit bool

	emitItems := func(raw []core.ShareEnumItem) {
		if len(raw) == 0 {
			return
		}
		emitMu.Lock()
		var batch []core.ShareEnumItem
		for _, it := range raw {
			if reachedLimit {
				break
			}
			if it.FsID == "" || seenFile[it.FsID] {
				continue
			}
			if wantFids != nil && !wantFids[it.FsID] {
				continue
			}
			seenFile[it.FsID] = true
			norm := normalizeStreamItem(it, sess.BasePrefix, usedLower)
			allCollected = append(allCollected, norm)
			batch = append(batch, norm)
			progress.FilesFound++
			progress.TotalBytes += norm.Size
			if len(allCollected) >= baiduMaxEnumFiles {
				reachedLimit = true
				logf("百度目录枚举达到文件上限 %d，停止继续扫描", baiduMaxEnumFiles)
				break
			}
		}
		progSnap := progress
		emitMu.Unlock()

		if len(batch) > 0 && onBatch != nil {
			onBatch(batch)
		}
		if onProgress != nil {
			onProgress(progSnap)
		}
	}

	bumpDir := func() {
		emitMu.Lock()
		progress.DirsScanned++
		progSnap := progress
		emitMu.Unlock()
		if onProgress != nil {
			onProgress(progSnap)
		}
	}

	isLimitReached := func() bool {
		emitMu.Lock()
		defer emitMu.Unlock()
		return reachedLimit
	}

	// 1. 立即吐出顶层普通文件，并收集顶层子目录。
	var topLeaves []core.ShareEnumItem
	var pendingDirs []ShareFile
	for _, f := range sess.TopFiles {
		if f.IsDir {
			pendingDirs = append(pendingDirs, f)
		} else {
			topLeaves = append(topLeaves, core.ShareEnumItem{
				FsID:       f.FsID,
				Name:       f.Name,
				ServerPath: f.Path,
				Size:       f.Size,
				MD5:        f.MD5,
			})
		}
	}
	if len(topLeaves) > 0 {
		emitItems(topLeaves)
	} else if onProgress != nil {
		onProgress(progress)
	}

	// 2. 并发展开所有子目录。
	if len(pendingDirs) > 0 && !isLimitReached() {
		usedContext := false
		if currentBaiduReverse() != nil {
			if ok := s.expandDirsViaContextConcurrent(ctx, sess, pendingDirs, emitItems, bumpDir, isLimitReached); ok {
				usedContext = true
				logf("百度目录枚举完成（context 并发加速通道）：共 %d 个目录、%d 个文件", progress.DirsScanned, len(allCollected))
			}
		}
		if !usedContext {
			if err := s.expandDirsViaShareListConcurrent(ctx, sess, pendingDirs, emitItems, bumpDir, isLimitReached); err != nil {
				return err
			}
			logf("百度目录枚举完成（share/list 并发 BFS 通道）：共 %d 个目录、%d 个文件", progress.DirsScanned, len(allCollected))
		}
	}

	if len(allCollected) == 0 {
		return errors.New("分享里没有可下载的文件（空文件夹）")
	}
	if dirs := sess.dirWarnings.snapshot(); len(dirs) > 0 {
		if res.Extra == nil {
			res.Extra = map[string]string{}
		}
		res.Extra["scan_warnings"] = fmt.Sprintf("目录扫描完成，但 %d 个子目录始终无法展开已跳过，其中文件未收录（首个：%s）", len(dirs), dirs[0])
		logf("百度目录枚举跳过 %d 个失败子目录：%v", len(dirs), dirs)
	}
	if sess.BDCLND != "" {
		// verify 换来的新鲜 randsk 透出给上层持久化，以后免 verify/免验证码。
		if res.Extra == nil {
			res.Extra = map[string]string{}
		}
		res.Extra["bdclnd"] = sess.BDCLND
	}
	res.Files = allCollected
	res.TotalSize = progress.TotalBytes
	return nil
}

// BaiduEnumerateShare 执行完整的 Stage 1 目录树枚举并返回全部叶子文件。
func BaiduEnumerateShare(ctx context.Context, req core.NetdiskRequest, rawCookies, ua string, onProgress func(core.EnumProgress)) (*core.ShareEnumResult, error) {
	sess, err := BaiduProbeShareRoot(ctx, req, rawCookies, ua)
	if err != nil {
		return nil, err
	}
	if err := BaiduStreamEnumerate(ctx, sess, req, ua, nil, onProgress); err != nil {
		return nil, err
	}
	return sess, nil
}

// normalizeStreamItem 借助预判的 basePrefix 在 O(1) 内计算单文件的安全相对路径并去重。
func normalizeStreamItem(it core.ShareEnumItem, basePrefix string, usedLower map[string]int) core.ShareEnumItem {
	p := strings.ReplaceAll(strings.TrimSpace(it.ServerPath), `\`, "/")
	p = strings.TrimRight(p, "/")
	bp := strings.TrimRight(strings.ReplaceAll(strings.TrimSpace(basePrefix), `\`, "/"), "/")
	relRaw := strings.TrimLeft(p, "/")
	if bp != "" && strings.HasPrefix(p, bp+"/") {
		relRaw = strings.TrimPrefix(p, bp+"/")
	}
	var cleaned []string
	for _, seg := range strings.Split(relRaw, "/") {
		seg = strings.TrimSpace(seg)
		if seg == "" || seg == "." || seg == ".." {
			continue
		}
		c := core.SanitizeFilename(seg)
		if c == "" || c == "." || c == ".." {
			c = "_"
		}
		cleaned = append(cleaned, c)
	}
	if len(cleaned) == 0 {
		name := core.SanitizeFilename(strings.TrimSpace(it.Name))
		if name == "" || name == "." || name == ".." {
			name = "file_" + it.FsID
		}
		cleaned = []string{name}
	}
	rel := dedupeRelPath(strings.Join(cleaned, "/"), usedLower)
	cp := it
	cp.RelPath = rel
	cp.Name = cleaned[len(cleaned)-1]
	return cp
}

// fetchTplSign 获取新鲜的 sign + timestamp。
func (s baiduSession) fetchTplSign(ctx context.Context, tplSurl, bdstoken, logid, referer, cookies string) (string, string, error) {
	tplURL := baiduHost + "/share/tplconfig?surl=" + tplSurl + "&fields=sign,timestamp&view_mode=1&channel=chunlei&clienttype=0&web=1&app_id=" + baiduAppID
	if bdstoken != "" {
		tplURL += "&bdstoken=" + BaiduEnc(bdstoken)
	}
	if logid != "" {
		tplURL += "&logid=" + BaiduEnc(logid)
	}
	tpl, err := s.getJSONCtx(ctx, tplURL, referer, cookies)
	if errors.Is(err, errBaiduNonJSON) {
		// 分享页可能补发会话 Cookie，预热一次后重试签名请求。
		if _, warmed := s.fetchHTMLCtx(ctx, referer, cookies); warmed {
			tpl, err = s.getJSONCtx(ctx, tplURL, referer, cookies)
		}
	}
	if err != nil {
		return "", "", fmt.Errorf("获取百度分享下载签名（tplconfig）：%w", err)
	}
	return ParseTplconfig(tpl)
}

// listShareDirAllPages 翻页拉取单个分享目录（dir=="" 表示顶层 root=1）的全部直接子项。
// 当第 1 页返回 cur_total > 100 时，启动最多 4 个并发 worker 并行拉剩余页以加速海量目录扫描。
func (s baiduSession) listShareDirAllPages(ctx context.Context, sess *baiduState, dir string) (ShareInfo, error) {
	fetchPage := func(page int) (ShareInfo, error) {
		if err := ctx.Err(); err != nil {
			return ShareInfo{}, err
		}
		u := fmt.Sprintf("%s/share/list?channel=chunlei&clienttype=0&web=1&app_id=%s&shorturl=%s&desc=1&showempty=0&order=time&view_mode=1&page=%d&num=%d",
			baiduHost, baiduAppID, sess.ListSurl, page, baiduShareListPageSize)
		if dir == "" {
			u += "&root=1"
		} else {
			u += "&dir=" + BaiduEnc(dir)
		}
		if sess.Bdstoken != "" {
			u += "&bdstoken=" + BaiduEnc(sess.Bdstoken)
		}
		if sess.Logid != "" {
			u += "&logid=" + BaiduEnc(sess.Logid)
		}
		if sess.Sekey != "" {
			u += "&sekey=" + BaiduEnc(sess.Sekey)
		}

		var rawList string
		var err error
		for attempt := range 3 {
			rawList, err = s.getRawCtx(ctx, u, sess.ShareURL, sess.Cookies)
			if err == nil {
				break
			}
			if ctx.Err() != nil {
				return ShareInfo{}, ctx.Err()
			}
			select {
			case <-ctx.Done():
				return ShareInfo{}, ctx.Err()
			case <-time.After(time.Duration(250*(attempt+1)) * time.Millisecond):
			}
		}
		if err != nil {
			return ShareInfo{}, err
		}
		listV, err := decodeJSON(rawList)
		if err != nil {
			return ShareInfo{}, errors.New("share/list 返回非 JSON")
		}
		return ParseShareList(listV)
	}

	first, err := fetchPage(1)
	if err != nil {
		return ShareInfo{}, err
	}
	merged := ShareInfo{
		ShareID:  first.ShareID,
		UK:       first.UK,
		Title:    first.Title,
		CurTotal: first.CurTotal,
	}
	seen := make(map[string]bool, len(first.Files))
	appendUnique := func(files []ShareFile) int {
		added := 0
		for _, f := range files {
			if seen[f.FsID] {
				continue
			}
			seen[f.FsID] = true
			merged.Files = append(merged.Files, f)
			added++
		}
		return added
	}
	appendUnique(first.Files)

	// 若响应带 cur_total 且超过单页，并行翻剩余页（最多 4 并发）。
	if first.CurTotal > len(first.Files) {
		totalPages := (first.CurTotal + baiduShareListPageSize - 1) / baiduShareListPageSize
		if totalPages > 1000 {
			totalPages = 1000
		}
		type pageRes struct {
			files []ShareFile
			err   error
		}
		results := make([]pageRes, totalPages+1)
		jobs := make(chan int)
		workers := min(4, totalPages-1)
		var wg sync.WaitGroup
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for p := range jobs {
					info, perr := fetchPage(p)
					results[p] = pageRes{files: info.Files, err: perr}
				}
			}()
		}
		for p := 2; p <= totalPages; p++ {
			select {
			case <-ctx.Done():
				close(jobs)
				wg.Wait()
				return ShareInfo{}, ctx.Err()
			case jobs <- p:
			}
		}
		close(jobs)
		wg.Wait()
		for p := 2; p <= totalPages; p++ {
			if results[p].err != nil {
				return ShareInfo{}, results[p].err
			}
			appendUnique(results[p].files)
		}
		return merged, nil
	}

	if first.CurTotal > 0 || len(first.Files) < baiduShareListPageSize {
		return merged, nil
	}

	// 老响应未返回 cur_total 时退回顺序翻页，短页或无新增即结束（不硬睡）。
	for page := 2; page <= 1000; page++ {
		info, err := fetchPage(page)
		if err != nil {
			return ShareInfo{}, err
		}
		added := appendUnique(info.Files)
		if len(info.Files) < baiduShareListPageSize || added == 0 {
			break
		}
	}
	return merged, nil
}

// expandDirsViaContextConcurrent 使用 8 并发动态工作池通过 sharedownload context/islist=1 + start/limit=1000 展开目录。
// 仅在尚未成功展开任何目录即遇协议拒绝时返回 false 以整体回退到 share/list；
// 已成功展开后若个别子目录失败，对该子目录局部降级到 share/list，不推倒重扫。
func (s baiduSession) expandDirsViaContextConcurrent(
	ctx context.Context,
	sess *baiduState,
	rootDirs []ShareFile,
	emitItems func([]core.ShareEnumItem),
	bumpDir func(),
	isLimitReached func() bool,
) bool {
	rev := currentBaiduReverse()
	if rev == nil {
		return false
	}
	if err := s.ensureFreshSign(ctx, sess); err != nil {
		logf("百度目录 context 需要下载签名，改用 share/list：%v", err)
		return false
	}
	type ctxNode struct {
		ctxBody string
		dirPath string
		depth   int
	}
	var initial []ctxNode

	// 第一步：对顶层目录 fids 批量换取 context。
	for start := 0; start < len(rootDirs); start += baiduResolveBatchSize {
		if ctx.Err() != nil {
			return false
		}
		end := min(start+baiduResolveBatchSize, len(rootDirs))
		fids := make([]string, 0, end-start)
		pathByFid := make(map[string]string, end-start)
		for _, d := range rootDirs[start:end] {
			fids = append(fids, d.FsID)
			pathByFid[d.FsID] = cleanShareDir(d.Path)
		}
		body, err := rev.FormBodyEncrypted(sess.Timestamp, sess.UK, sess.ShareID, fids, sess.Sekey)
		if err != nil {
			return false
		}
		dlURL := baiduHost + "/api/sharedownload?" + baiduRequestQueryFull(sess.Sign, sess.Timestamp, sess.Bdstoken, sess.Logid, sess.JSToken)
		status, text, err := s.postFormCtx(ctx, dlURL, sess.ShareURL, sess.Cookies, body)
		if err != nil || !isSuccess(status) {
			return false
		}
		rawItems, err := BaiduParseRawResponse(text)
		if err != nil || len(rawItems) == 0 {
			return false
		}
		gotCtx := 0
		for _, it := range rawItems {
			if it.IsDir && it.Context != "" {
				p := cleanShareDir(it.Path)
				if p == "" {
					p = pathByFid[it.FsID]
				}
				initial = append(initial, ctxNode{ctxBody: it.Context, dirPath: p, depth: 1})
				gotCtx++
			}
		}
		if gotCtx == 0 {
			return false
		}
	}

	var signMu sync.Mutex
	getSign := func() (string, string, error) {
		signMu.Lock()
		defer signMu.Unlock()
		if err := s.ensureFreshSign(ctx, sess); err != nil {
			return "", "", err
		}
		return sess.Sign, sess.Timestamp, nil
	}

	var qMu sync.Mutex
	cond := sync.NewCond(&qMu)
	queue := initial
	seenCtx := make(map[string]bool, len(initial))
	active := 0
	var succeededDirs int
	var abortWhole bool

	// 用单独 goroutine 监听 ctx 取消以立即唤醒阻塞在 cond.Wait 的 worker。
	stopWatch := make(chan struct{})
	defer close(stopWatch)
	go func() {
		select {
		case <-ctx.Done():
			qMu.Lock()
			cond.Broadcast()
			qMu.Unlock()
		case <-stopWatch:
		}
	}()

	enqueue := func(n ctxNode) {
		if n.depth > baiduMaxEnumDepth {
			return
		}
		qMu.Lock()
		if !seenCtx[n.ctxBody] && !abortWhole {
			queue = append(queue, n)
			cond.Signal()
		}
		qMu.Unlock()
	}

	processNode := func(node ctxNode) {
		defer bumpDir()
		offset := 0
		for pageIdx := 0; pageIdx < 200; pageIdx++ {
			if ctx.Err() != nil || isLimitReached() {
				return
			}
			var items []BaiduShareDownloadItem
			var pageErr error
			for attempt := range 3 {
				sign, ts, serr := getSign()
				if serr != nil {
					pageErr = serr
					break
				}
				q := fmt.Sprintf("start=%d&limit=%d&%s", offset, baiduContextPageSize,
					baiduRequestQueryFull(sign, ts, sess.Bdstoken, sess.Logid, sess.JSToken))
				dlURL := baiduHost + "/api/sharedownload?" + q
				reqBody := node.ctxBody
				if !strings.Contains(reqBody, "encrypt=") {
					reqBody += "&encrypt=1"
				}
				status, text, err := s.postFormCtx(ctx, dlURL, sess.ShareURL, sess.Cookies, reqBody)
				if err != nil {
					pageErr = err
				} else if !isSuccess(status) {
					pageErr = fmt.Errorf("HTTP %d", status)
				} else {
					items, pageErr = BaiduParseRawResponse(text)
					if pageErr == nil {
						break
					}
				}
				if attempt < 2 {
					select {
					case <-ctx.Done():
						return
					case <-time.After(time.Duration(250*(attempt+1)) * time.Millisecond):
					}
				}
			}

			if pageErr != nil {
				qMu.Lock()
				hasAnySuccess := succeededDirs > 0
				if !hasAnySuccess {
					abortWhole = true
					cond.Broadcast()
				}
				qMu.Unlock()
				// 若 context 通道已经证实可用，仅对当前子目录局部降级到 share/list，不丢弃已扫进度。
				if hasAnySuccess && node.dirPath != "" {
					_ = s.expandDirsViaShareListConcurrent(ctx, sess, []ShareFile{{Path: node.dirPath}}, emitItems, func() {}, isLimitReached)
				}
				return
			}

			qMu.Lock()
			succeededDirs++
			qMu.Unlock()

			expiresAt := time.Now().Unix() + baiduDlinkValidSecs
			var batch []core.ShareEnumItem
			for _, it := range items {
				if it.IsDir {
					if it.Context != "" && node.depth+1 <= baiduMaxEnumDepth {
						enqueue(ctxNode{ctxBody: it.Context, dirPath: cleanShareDir(it.Path), depth: node.depth + 1})
					}
					continue
				}
				if it.FsID == "" {
					continue
				}
				var dlink string
				var exp int64
				if strings.HasPrefix(it.Dlink, "http") {
					dlink = it.Dlink
					exp = expiresAt
				}
				batch = append(batch, core.ShareEnumItem{
					FsID:       it.FsID,
					Name:       it.Name,
					ServerPath: it.Path,
					Size:       it.Size,
					MD5:        it.MD5,
					Dlink:      dlink,
					ExpiresAt:  exp,
				})
			}
			if len(batch) > 0 {
				emitItems(batch)
			}
			if len(items) < baiduContextPageSize {
				break
			}
			offset += len(items)
		}
	}

	var wg sync.WaitGroup
	for range baiduDirScanWorkers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				qMu.Lock()
				for len(queue) == 0 && active > 0 && !abortWhole && ctx.Err() == nil && !isLimitReached() {
					cond.Wait()
				}
				if len(queue) == 0 || abortWhole || ctx.Err() != nil || isLimitReached() {
					qMu.Unlock()
					return
				}
				node := queue[0]
				queue = queue[1:]
				if seenCtx[node.ctxBody] {
					qMu.Unlock()
					continue
				}
				seenCtx[node.ctxBody] = true
				active++
				qMu.Unlock()

				processNode(node)

				qMu.Lock()
				active--
				if len(queue) == 0 && active == 0 {
					cond.Broadcast()
				}
				qMu.Unlock()
			}
		}()
	}
	wg.Wait()
	return !abortWhole && succeededDirs > 0
}

// expandDirsViaShareListConcurrent 使用 8 并发动态工作池通过标准 Web /share/list?dir=... 递归展开所有子目录。
func (s baiduSession) expandDirsViaShareListConcurrent(
	ctx context.Context,
	sess *baiduState,
	rootDirs []ShareFile,
	emitItems func([]core.ShareEnumItem),
	bumpDir func(),
	isLimitReached func() bool,
) error {
	type dirNode struct {
		path  string
		depth int
	}
	var initial []dirNode
	for _, d := range rootDirs {
		if p := cleanShareDir(d.Path); p != "" {
			initial = append(initial, dirNode{path: p, depth: 1})
		}
	}
	if len(initial) == 0 {
		return nil
	}

	var qMu sync.Mutex
	cond := sync.NewCond(&qMu)
	queue := initial
	visited := make(map[string]bool, len(initial))
	active := 0
	var firstErr error
	succeededDirs := 0

	stopWatch := make(chan struct{})
	defer close(stopWatch)
	go func() {
		select {
		case <-ctx.Done():
			qMu.Lock()
			cond.Broadcast()
			qMu.Unlock()
		case <-stopWatch:
		}
	}()

	var wg sync.WaitGroup
	for range baiduDirScanWorkers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				qMu.Lock()
				for len(queue) == 0 && active > 0 && firstErr == nil && ctx.Err() == nil && !isLimitReached() {
					cond.Wait()
				}
				if len(queue) == 0 || firstErr != nil || ctx.Err() != nil || isLimitReached() {
					qMu.Unlock()
					return
				}
				node := queue[0]
				queue = queue[1:]
				if node.depth > baiduMaxEnumDepth || visited[node.path] {
					qMu.Unlock()
					continue
				}
				visited[node.path] = true
				active++
				qMu.Unlock()

				// 单目录枚举带退避重试：百度对子目录偶发返回 -9 等瞬时错误，多数重试即恢复。
				var info ShareInfo
				var err error
				for attempt := 0; attempt < baiduDirListAttempts && ctx.Err() == nil; attempt++ {
					info, err = s.listShareDirAllPages(ctx, sess, node.path)
					if err == nil {
						break
					}
					select {
					case <-ctx.Done():
					case <-time.After(time.Duration(700*(attempt+1)) * time.Millisecond):
					}
				}
				if err != nil {
					if ctx.Err() != nil {
						qMu.Lock()
						active--
						cond.Broadcast()
						qMu.Unlock()
						return
					}
					// 持续失败只跳过该目录并记录告警，不再拖垮整个扫描；但开局就连挂
					// 或累计跳过超上限时视为系统性故障（Cookie/签名失效），整体中止。
					sess.dirWarnings.add(node.path)
					logf("枚举子目录 %s 重试 %d 次仍失败已跳过：%v", node.path, baiduDirListAttempts, err)
					qMu.Lock()
					failedCount := sess.dirWarnings.count()
					if (succeededDirs == 0 && failedCount >= baiduDirAbortInitialFails) || failedCount >= baiduDirSkipCap {
						if firstErr == nil {
							firstErr = fmt.Errorf("枚举子目录 %s 失败：%v", node.path, err)
						}
					}
					active--
					cond.Broadcast()
					qMu.Unlock()
					continue
				}
				qMu.Lock()
				succeededDirs++
				qMu.Unlock()

				var batch []core.ShareEnumItem
				var subDirs []dirNode
				for _, f := range info.Files {
					if f.IsDir {
						if p := cleanShareDir(f.Path); p != "" && node.depth+1 <= baiduMaxEnumDepth {
							subDirs = append(subDirs, dirNode{path: p, depth: node.depth + 1})
						}
						continue
					}
					if f.FsID == "" {
						continue
					}
					batch = append(batch, core.ShareEnumItem{
						FsID:       f.FsID,
						Name:       f.Name,
						ServerPath: f.Path,
						Size:       f.Size,
						MD5:        f.MD5,
					})
				}
				bumpDir()
				if len(batch) > 0 {
					emitItems(batch)
				}

				qMu.Lock()
				for _, sd := range subDirs {
					if !visited[sd.path] {
						queue = append(queue, sd)
					}
				}
				active--
				if len(subDirs) > 0 || (len(queue) == 0 && active == 0) {
					cond.Broadcast()
				}
				qMu.Unlock()
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	return ctx.Err()
}

// ensureFreshSign 优先复用浏览器或前一批换链的签名，再请求 tplconfig。
func (s baiduSession) ensureFreshSign(ctx context.Context, sess *baiduState) error {
	now := time.Now().Unix()
	if sess.Sign != "" && sess.Timestamp != "" && now-sess.SignAt < baiduSignTTLSecs {
		return nil
	}
	cache := sess.signCache
	if cache != nil {
		cache.mu.Lock()
		defer cache.mu.Unlock()
		now = time.Now().Unix()
		rejected := sess.SignAt == 0 && sess.Sign == cache.sign && sess.Timestamp == cache.timestamp
		if cache.sign != "" && now-cache.at < baiduSignTTLSecs && !rejected {
			sess.Sign, sess.Timestamp, sess.SignAt = cache.sign, cache.timestamp, cache.at
			return nil
		}
	}
	sign, ts, err := s.fetchTplSign(ctx, sess.TplSurl, sess.Bdstoken, sess.Logid, sess.ShareURL, sess.Cookies)
	if err != nil {
		return err
	}
	sess.Sign = sign
	sess.Timestamp = ts
	sess.SignAt = time.Now().Unix()
	if cache != nil {
		cache.sign, cache.timestamp, cache.at = sign, ts, sess.SignAt
	}
	return nil
}

// BaiduResolveBatch 执行 Stage 2：为指定的一批叶子文件换取新鲜直链。
// 优先复用未过期的缓存 dlink，按需分批调用 sharedownload。
func BaiduResolveBatch(ctx context.Context, res *core.ShareEnumResult, items []core.ShareEnumItem, ua string) ([]core.ResolvedFile, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	client, err := core.NewAPIHTTPClient(ua, "")
	if err != nil {
		return nil, err
	}
	return (baiduSession{client}).resolveBatch(ctx, res, items)
}

func (s baiduSession) resolveBatch(ctx context.Context, res *core.ShareEnumResult, items []core.ShareEnumItem) ([]core.ResolvedFile, error) {
	if res == nil || len(items) == 0 {
		return nil, errors.New("没有可下载的文件")
	}
	now := time.Now().Unix()
	var out []core.ResolvedFile
	var needResolve []core.ShareEnumItem
	for _, it := range items {
		if it.Dlink != "" && (it.ExpiresAt == 0 || it.ExpiresAt > now+300) {
			out = append(out, core.ResolvedFile{
				Dlink:        it.Dlink,
				Filename:     it.Name,
				Size:         it.Size,
				FsID:         it.FsID,
				RelPath:      it.RelPath,
				NeedsCookies: BaiduCredentialURL(it.Dlink),
				ExpiresAt:    it.ExpiresAt,
			})
			continue
		}
		needResolve = append(needResolve, it)
	}
	if len(needResolve) == 0 {
		return out, nil
	}

	sess, err := cloneBaiduState(res)
	if err != nil {
		return nil, err
	}
	// 上层收集到的验证码答案经 Extra 透传进来（daemon 注入）。
	if res.Extra != nil && res.Extra["captcha_kind"] != core.CaptchaKindShareVerify {
		sess.Vcode = res.Extra["vcode"]
		sess.VcodeStr = res.Extra["vcode_str"]
	}
	itemByFsID := make(map[string]core.ShareEnumItem, len(needResolve))
	for _, it := range needResolve {
		itemByFsID[it.FsID] = it
	}

	// 目录整树换链：needResolve 按顶层目录归组，一次 sharedownload 调用携带全部
	// 目录（fid_list/path_list 本就是数组，与官方网页多选下载同形态）拿回所有子树
	// 直链。巨型文件夹从数百次调用降到一次，风控期验证码最多一次；剩余未覆盖项走
	// 叶子批通道。已有 BDUSS 时先不请求 tplconfig：tplconfig/sharedownload 是网页
	// 风控链路，而 transfer+locatedownload 不需要这份签名。
	bduss, hasBDUSS := cookieNamed(sess.Cookies, "BDUSS")
	useTransferLocate := hasBDUSS && len(bduss) > 32
	if !useTransferLocate {
		if err := s.ensureFreshSign(ctx, sess); err != nil {
			return nil, err
		}
		needResolve, err = s.resolveViaTopDirs(ctx, sess, needResolve, itemByFsID, &out)
		if err != nil {
			return nil, err
		}
	}

	for start := 0; start < len(needResolve); start += baiduResolveBatchSize {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		end := min(start+baiduResolveBatchSize, len(needResolve))
		chunk := needResolve[start:end]
		fids := make([]string, 0, len(chunk))
		for _, it := range chunk {
			fids = append(fids, it.FsID)
		}

		var resolved []core.ResolvedFile
		var err error
		if useTransferLocate {
			resolved, err = s.resolveChunkViaTransferLocate(ctx, sess, chunk)
			if err != nil {
				if isBaiduTransientNetworkErr(err) {
					// d.pcs / share/transfer 的瞬时超时不应降级的关键原因是：
					// sharedownload 是网页风控链路，一旦降级就会把用户拖进图形验证码。
					// 把错误交回上层做任务级退避，下一轮仍走免验证码的转存换链。
					logf("百度 transfer+locatedownload 瞬时失败，等待上层退避重试：%v", err)
					return nil, fmt.Errorf("transfer+locatedownload 瞬时失败：%w", err)
				}
				logf("百度 transfer+locatedownload 换链失败，回退 sharedownload：%v", err)
			}
		}
		if err != nil || len(resolved) == 0 {
			if signErr := s.ensureFreshSign(ctx, sess); signErr != nil {
				return nil, signErr
			}
			resolved, err = s.resolveChunkViaShareDownload(ctx, sess, fids, nil)
		}
		if err != nil {
			return nil, err
		}
		for i := range resolved {
			if it, ok := itemByFsID[resolved[i].FsID]; ok {
				if resolved[i].RelPath == "" {
					resolved[i].RelPath = it.RelPath
				}
				if resolved[i].Filename == "" {
					resolved[i].Filename = it.Name
				}
				if resolved[i].Size == 0 {
					resolved[i].Size = it.Size
				}
			} else if len(resolved) == len(chunk) {
				if resolved[i].FsID == "" {
					resolved[i].FsID = chunk[i].FsID
				}
				if resolved[i].RelPath == "" {
					resolved[i].RelPath = chunk[i].RelPath
				}
				if resolved[i].Size == 0 {
					resolved[i].Size = chunk[i].Size
				}
			}
		}
		out = append(out, resolved...)
	}
	if len(out) == 0 {
		return nil, errors.New("sharedownload 返回空文件列表")
	}
	return out, nil
}

// resolveViaTopDirs 用"文件夹整体下载"式 sharedownload（fid=顶层目录 + path_list）整树换链：
// 全部顶层目录合并进一次调用（fid_list/path_list 本就是数组，与官方网页多选下载同形态），
// 巨型分享从数百次调用降到一次——风控期验证码最多输一次。命中的文件追加进 out（含子树内
// 未请求的多余文件——上层按 fs_id 缓存，后续换链窗口直接命中免调用），返回仍需
// 按叶子 fid 处理的剩余项。接口错误直接返回给调用方。
func (s baiduSession) resolveViaTopDirs(ctx context.Context, sess *baiduState, needResolve []core.ShareEnumItem, itemByFsID map[string]core.ShareEnumItem, out *[]core.ResolvedFile) ([]core.ShareEnumItem, error) {
	if len(needResolve) == 0 || len(sess.TopFiles) == 0 {
		return needResolve, nil
	}
	dirs := map[string]ShareFile{} // 服务端路径前缀 -> 目录
	for _, tf := range sess.TopFiles {
		if tf.IsDir && tf.FsID != "" {
			if p := cleanShareDir(tf.Path); p != "" && !sess.failedTopDirs.has(p) {
				dirs[p] = tf
			}
		}
	}
	if len(dirs) == 0 {
		return needResolve, nil
	}
	// 按 ServerPath 前缀归入顶层目录；根级文件与 ServerPath 缺失项进 leftover。
	groups := map[string][]int{}
	var leftover []core.ShareEnumItem
	for i, it := range needResolve {
		sp := strings.TrimRight(strings.ReplaceAll(strings.TrimSpace(it.ServerPath), `\`, "/"), "/")
		matched := false
		for p := range dirs {
			if sp == p || strings.HasPrefix(sp, p+"/") {
				groups[p] = append(groups[p], i)
				matched = true
				break
			}
		}
		if !matched {
			leftover = append(leftover, it)
		}
	}
	// 一项都没有归组（如 ServerPath 全空）时整体原样返回，避免徒劳调用。
	if len(groups) == 0 {
		return needResolve, nil
	}
	distribute := func(items []BaiduShareDownloadItem, idxs []int) {
		byFsID := make(map[string]BaiduShareDownloadItem, len(items))
		for _, it := range items {
			if !it.IsDir && strings.HasPrefix(it.Dlink, "http") {
				byFsID[it.FsID] = it
			}
		}
		expiresAt := time.Now().Unix() + baiduDlinkValidSecs
		covered := map[string]bool{}
		for _, i := range idxs {
			want := needResolve[i]
			if raw, ok := byFsID[want.FsID]; ok {
				covered[want.FsID] = true
				*out = append(*out, core.ResolvedFile{
					Dlink:        raw.Dlink,
					Filename:     want.Name,
					Size:         want.Size,
					FsID:         want.FsID,
					RelPath:      want.RelPath,
					NeedsCookies: BaiduCredentialURL(raw.Dlink),
					ExpiresAt:    expiresAt,
				})
			} else {
				leftover = append(leftover, want)
			}
		}
		// 子树内其余文件一并回吐 dlink，后续窗口的换链请求直接命中缓存。
		for fsID, raw := range byFsID {
			if covered[fsID] {
				continue
			}
			var relPath, name string
			if it, ok := itemByFsID[fsID]; ok {
				relPath, name = it.RelPath, it.Name
			} else {
				norm := normalizeStreamItem(core.ShareEnumItem{
					FsID:       fsID,
					Name:       raw.Name,
					ServerPath: raw.Path,
					Size:       raw.Size,
				}, sess.BasePrefix, map[string]int{})
				relPath, name = norm.RelPath, norm.Name
			}
			*out = append(*out, core.ResolvedFile{
				Dlink:        raw.Dlink,
				Filename:     name,
				Size:         raw.Size,
				FsID:         fsID,
				RelPath:      relPath,
				NeedsCookies: BaiduCredentialURL(raw.Dlink),
				ExpiresAt:    expiresAt,
			})
		}
	}
	var dirPaths []string
	var dirList []ShareFile
	var allIdxs []int
	for path, idxs := range groups {
		dirPaths = append(dirPaths, path)
		dirList = append(dirList, dirs[path])
		allIdxs = append(allIdxs, idxs...)
	}
	items, err := s.resolveDirsViaShareDownload(ctx, sess, dirList)
	if err == nil {
		distribute(items, allIdxs)
		return leftover, nil
	}
	if isBaiduFatalResolveError(ctx, err) {
		return nil, err
	}
	if len(dirList) == 1 {
		sess.failedTopDirs.add(dirPaths[0])
		logf("百度目录整树 sharedownload 失败（%s）：%v，记忆跳过并退回叶子批通道", dirPaths[0], err)
		for _, i := range allIdxs {
			leftover = append(leftover, needResolve[i])
		}
		return leftover, nil
	}
	logf("百度多目录整树 sharedownload 失败（%d 个目录）：%v，退回逐目录调用", len(dirList), err)
	for path, idxs := range groups {
		sub, derr := s.resolveDirsViaShareDownload(ctx, sess, []ShareFile{dirs[path]})
		if derr != nil {
			if isBaiduFatalResolveError(ctx, derr) {
				return nil, derr
			}
			sess.failedTopDirs.add(path)
			logf("百度目录整树 sharedownload 失败（%s）：%v，记忆跳过并退回叶子批通道", path, derr)
			for _, i := range idxs {
				leftover = append(leftover, needResolve[i])
			}
			continue
		}
		distribute(sub, idxs)
	}
	return leftover, nil
}

func isBaiduFatalResolveError(ctx context.Context, err error) bool {
	if err == nil {
		return false
	}
	if ctx != nil && ctx.Err() != nil {
		return true
	}
	var ce *core.CaptchaError
	if errors.As(err, &ce) {
		return true
	}
	msg := err.Error()
	for _, errno := range []int64{-6, -9, -12, -33, -70, 105, 9013, 9019, 8001} {
		if strings.Contains(msg, BaiduErrnoMessage(errno)) {
			return true
		}
	}
	return false
}

// resolveDirsViaShareDownload 对一组目录 fid 调 sharedownload（fid_list + path_list 平行数组），
// 拿回这些目录整棵子树的原始条目。与网页版多选文件夹点下载是同一请求形态。
func (s baiduSession) resolveDirsViaShareDownload(ctx context.Context, sess *baiduState, dirs []ShareFile) ([]BaiduShareDownloadItem, error) {
	if err := s.ensureFreshSign(ctx, sess); err != nil {
		return nil, err
	}
	dlURL := baiduHost + "/api/sharedownload?" + baiduRequestQueryFull(sess.Sign, sess.Timestamp, sess.Bdstoken, sess.Logid, sess.JSToken)
	fids := make([]string, 0, len(dirs))
	var paths []string
	for _, dir := range dirs {
		fids = append(fids, dir.FsID)
		if p := cleanShareDir(dir.Path); p != "" {
			paths = append(paths, p)
		}
	}
	var body string
	var err error
	if r := currentBaiduReverse(); r != nil {
		body, err = r.FormBodyEncrypted(sess.Timestamp, sess.UK, sess.ShareID, fids, sess.Sekey)
	} else {
		body, err = BaiduFormBody(sess.Timestamp, sess.UK, sess.ShareID, fids, sess.Sekey)
	}
	if err != nil {
		return nil, err
	}
	// path_list 与 fid_list 是平行数组，缺一即止，避免错位。
	if len(paths) == len(fids) && len(paths) > 0 {
		body += "&path_list=" + BaiduEnc(jsonText(paths))
	}
	if sess.Vcode != "" {
		body += "&vcode_input=" + BaiduEnc(sess.Vcode) + "&vcode_str=" + BaiduEnc(sess.VcodeStr)
	}
	status, text, err := s.postFormCtx(ctx, dlURL, sess.ShareURL, sess.Cookies, body)
	if err != nil {
		return nil, err
	}
	if !isSuccess(status) {
		return nil, fmt.Errorf("sharedownload HTTP %d", status)
	}
	if errno := baiduErrnoOfJSON(text); errno == baiduErrnoNeedVcode {
		sess.Vcode, sess.VcodeStr = "", ""
		return nil, s.captchaChallengeForDownload(ctx, sess, errors.New("百度要求输入图形验证码"))
	}
	items, err := BaiduParseRawResponse(text)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, errors.New("sharedownload 返回空文件列表")
	}
	return items, nil
}

// resolveChunkViaShareDownload 单批调用 sharedownload。
// paths 非空时附带 path_list（目录整树下载形态）。
func (s baiduSession) resolveChunkViaShareDownload(ctx context.Context, sess *baiduState, fids, paths []string) ([]core.ResolvedFile, error) {
	if err := s.ensureFreshSign(ctx, sess); err != nil {
		return nil, err
	}
	dlURL := baiduHost + "/api/sharedownload?" + baiduRequestQueryFull(sess.Sign, sess.Timestamp, sess.Bdstoken, sess.Logid, sess.JSToken)
	var body string
	var err error
	if r := currentBaiduReverse(); r != nil {
		body, err = r.FormBodyEncrypted(sess.Timestamp, sess.UK, sess.ShareID, fids, sess.Sekey)
	} else {
		body, err = BaiduFormBody(sess.Timestamp, sess.UK, sess.ShareID, fids, sess.Sekey)
	}
	if err != nil {
		return nil, err
	}
	if len(paths) > 0 {
		body += "&path_list=" + BaiduEnc(jsonText(paths))
	}
	if sess.Vcode != "" {
		// 图形验证码答案：与网页版实测一致，仅表单带 vcode_input + vcode_str。
		body += "&vcode_input=" + BaiduEnc(sess.Vcode) + "&vcode_str=" + BaiduEnc(sess.VcodeStr)
	}
	status, text, err := s.postFormCtx(ctx, dlURL, sess.ShareURL, sess.Cookies, body)
	if err != nil {
		return nil, err
	}
	if !isSuccess(status) {
		return nil, fmt.Errorf("sharedownload HTTP %d", status)
	}
	if errno := baiduErrnoOfJSON(text); errno == baiduErrnoNeedVcode {
		// 账号被风控要求图形验证码；答案是一次性的，无论对错都作废换新码重新挑战。
		sess.Vcode, sess.VcodeStr = "", ""
		return nil, s.captchaChallengeForDownload(ctx, sess, errors.New("百度要求输入图形验证码"))
	}
	files, err := BaiduParseResponse(text)
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, errors.New("sharedownload 返回空文件列表")
	}
	return files, nil
}

// NormalizeShareRelPaths 从原始网盘绝对路径集合推导分享根名和每个文件的安全相对路径：
//   - 去除所有文件共享的公共父目录前缀（单文件夹分享时把该文件夹名作为 RootName，子文件 RelPath 不重复套壳）；
//   - 逐段清洗非法文件名字符、拒绝 `..` 和绝对路径；
//   - 大小写不敏感去重，防止不同文件清洗后落盘冲突。
func NormalizeShareRelPaths(items []core.ShareEnumItem, rootHint string) (string, []core.ShareEnumItem) {
	if len(items) == 0 {
		return sanitizeRootName(rootHint, "百度网盘分享"), nil
	}

	splitParts := make([][]string, len(items))
	var commonDir []string
	hasCommonInit := false

	for i, it := range items {
		p := strings.TrimSpace(it.ServerPath)
		p = strings.ReplaceAll(p, `\`, "/")
		p = strings.Trim(p, "/")
		var segs []string
		if p != "" {
			for _, seg := range strings.Split(p, "/") {
				seg = strings.TrimSpace(seg)
				if seg != "" && seg != "." && seg != ".." {
					segs = append(segs, seg)
				}
			}
		}
		if len(segs) == 0 {
			name := strings.TrimSpace(it.Name)
			if name == "" {
				name = fmt.Sprintf("file_%d", i+1)
			}
			segs = []string{name}
		}
		splitParts[i] = segs
		dirPart := segs[:len(segs)-1]
		if !hasCommonInit {
			commonDir = append([]string(nil), dirPart...)
			hasCommonInit = true
		} else {
			n := min(len(commonDir), len(dirPart))
			k := 0
			for k < n && commonDir[k] == dirPart[k] {
				k++
			}
			commonDir = commonDir[:k]
		}
	}

	rootName := ""
	if len(commonDir) > 0 {
		rootName = commonDir[len(commonDir)-1]
	}
	if rootName == "" {
		hint := strings.Trim(strings.ReplaceAll(strings.TrimSpace(rootHint), `\`, "/"), "/")
		if hint != "" {
			if idx := strings.LastIndexByte(hint, '/'); idx >= 0 {
				hint = hint[idx+1:]
			}
			rootName = hint
		}
	}
	if rootName == "" {
		rootName = items[0].Name
	}
	rootName = sanitizeRootName(rootName, "百度网盘分享")

	stripLen := len(commonDir)
	usedLower := make(map[string]int, len(items))
	out := make([]core.ShareEnumItem, len(items))

	for i, it := range items {
		segs := splitParts[i]
		relSegs := segs
		if stripLen > 0 && stripLen < len(segs) {
			relSegs = segs[stripLen:]
		}
		cleaned := make([]string, 0, len(relSegs))
		for _, seg := range relSegs {
			c := core.SanitizeFilename(seg)
			if c == "" || c == "." || c == ".." {
				c = "_"
			}
			cleaned = append(cleaned, c)
		}
		if len(cleaned) == 0 {
			cleaned = []string{fmt.Sprintf("file_%d", i+1)}
		}
		rel := strings.Join(cleaned, "/")
		rel = dedupeRelPath(rel, usedLower)

		cp := it
		cp.RelPath = rel
		cp.Name = cleaned[len(cleaned)-1]
		out[i] = cp
	}
	return rootName, out
}

func sanitizeRootName(raw, fallback string) string {
	s := core.SanitizeFilename(strings.TrimSpace(raw))
	if s == "" || s == "." || s == ".." {
		return fallback
	}
	return s
}

func dedupeRelPath(rel string, usedLower map[string]int) string {
	key := strings.ToLower(rel)
	if usedLower[key] == 0 {
		usedLower[key] = 1
		return rel
	}
	dir := ""
	base := rel
	if idx := strings.LastIndexByte(rel, '/'); idx >= 0 {
		dir = rel[:idx+1]
		base = rel[idx+1:]
	}
	stem, ext := splitStemExt(base)
	for n := usedLower[key] + 1; ; n++ {
		cand := fmt.Sprintf("%s%s (%d)%s", dir, stem, n, ext)
		ck := strings.ToLower(cand)
		if usedLower[ck] == 0 {
			usedLower[key] = n
			usedLower[ck] = 1
			return cand
		}
	}
}

func splitStemExt(name string) (string, string) {
	idx := strings.LastIndexByte(name, '.')
	if idx <= 0 || idx == len(name)-1 {
		return name, ""
	}
	return name[:idx], name[idx:]
}
