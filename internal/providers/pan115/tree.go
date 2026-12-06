package pan115

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/meimingqi222/quickget/internal/core"
)

const (
	pan115SharePageSize  = 100
	pan115DrivePageSize  = 1150
	pan115DirScanWorkers = 4
	pan115ResolveWorkers = 4
	pan115MaxEnumDepth   = 32
	pan115MaxEnumFiles   = 50000
	pan115DlinkValidSecs = 30 * 60
)

// flexUint 兼容 JSON 中数字或字符串形态的字节数（share snap 用 number，downurl 用 string）。
type flexUint uint64

func (f *flexUint) UnmarshalJSON(b []byte) error {
	b = []byte(strings.Trim(string(b), `"`))
	if len(b) == 0 {
		*f = 0
		return nil
	}
	n, err := strconv.ParseUint(string(b), 10, 64)
	if err != nil {
		// 容忍浮点形（极少数接口返回 1.23e7 之类），失败则按 0。
		if fl, ferr := strconv.ParseFloat(string(b), 64); ferr == nil && fl >= 0 {
			*f = flexUint(uint64(fl))
			return nil
		}
		*f = 0
		return nil
	}
	*f = flexUint(n)
	return nil
}

// fileItem 同时覆盖 share snap 与个人网盘 files 列表的条目形态：
// 文件夹只有 "cid" 与 "n"；文件有 "fid"/"n"/"s"，个人网盘另有 "pc"(pickcode)/"sha1"。
type fileItem struct {
	FID      string   `json:"fid"`
	CID      string   `json:"cid"`
	Name     string   `json:"n"`
	Size     flexUint `json:"s"`
	PickCode string   `json:"pc"`
	SHA1     string   `json:"sha1"`
	SHA      string   `json:"sha"`
}

func (it fileItem) isDir() bool { return it.FID == "" && it.CID != "" }

// pan115State 是插件私有会话状态，按值挂在 core.ShareEnumResult.State 上。
type pan115State struct {
	ShareURL    string
	Mode        string // "share" 或 "drive"
	ShareCode   string
	ReceiveCode string
	OwnerUID    string
	RootCID     string
	Cookies     string
	TopItems    []fileItem
	// PickCodes 按 fid 记录 pickcode（个人网盘模式），供会话重建后仍能换链。
	PickCodes map[string]string
}

func cloneState(res *core.ShareEnumResult) (*pan115State, error) {
	if res == nil {
		return nil, errors.New("缺少 115 网盘会话")
	}
	var st pan115State
	switch v := res.State.(type) {
	case pan115State:
		st = v
	case *pan115State:
		if v == nil {
			return nil, errors.New("115 会话状态为空")
		}
		st = *v
	default:
		return nil, errors.New("115 会话状态无效")
	}
	if st.ShareURL == "" {
		st.ShareURL = res.ShareURL
	}
	if st.Mode == "" {
		st.Mode = "share"
	}
	if st.PickCodes != nil {
		copied := make(map[string]string, len(st.PickCodes))
		for k, v := range st.PickCodes {
			copied[k] = v
		}
		st.PickCodes = copied
	} else {
		st.PickCodes = make(map[string]string)
	}
	return &st, nil
}

func sessionExtra(st pan115State) map[string]string {
	return map[string]string{
		"mode":         st.Mode,
		"share_code":   st.ShareCode,
		"receive_code": st.ReceiveCode,
		"owner_uid":    st.OwnerUID,
		"root_cid":     st.RootCID,
	}
}

func newResult(st pan115State, rootName string) *core.ShareEnumResult {
	return &core.ShareEnumResult{
		Provider: "115",
		ShareURL: st.ShareURL,
		RootName: rootName,
		ShareID:  firstString(st.ShareCode, st.RootCID),
		Extra:    sessionExtra(st),
		State:    st,
	}
}

// ---------- 底层 HTTP API ----------

type apiClient struct {
	http *core.HTTPClient
}

func (c apiClient) getJSON(ctx context.Context, rawURL, cookies, referer string) ([]byte, error) {
	hdr := http.Header{}
	hdr.Set("Accept", "application/json, text/plain, */*")
	if referer != "" {
		hdr.Set("Referer", referer)
	}
	if cookies != "" {
		hdr.Set("Cookie", cookies)
	}
	resp, err := c.http.Do(core.Request{
		Ctx:     ctx,
		Method:  http.MethodGet,
		URL:     rawURL,
		Header:  hdr,
		Timeout: 25 * time.Second,
	})
	if err != nil {
		return nil, err
	}
	text, err := resp.Text()
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d：%s", resp.StatusCode, core.TruncateHead(text, 240))
	}
	return []byte(text), nil
}

type snapPage struct {
	Items     []fileItem
	Count     int
	OwnerUID  string
	Title     string
	ShareOK   bool
	HasPasswd bool
}

// listShareDirPage 拉取分享目录单页。
func (c apiClient) listShareDirPage(ctx context.Context, shareCode, cid, cookies, referer string, offset int) (snapPage, error) {
	params := url.Values{}
	params.Set("share_code", shareCode)
	params.Set("offset", strconv.Itoa(offset))
	params.Set("limit", strconv.Itoa(pan115SharePageSize))
	params.Set("asc", "0")
	params.Set("cid", cid)
	params.Set("format", "json")
	u := shareBase + "/webapi/share/snap?" + params.Encode()
	raw, err := c.getJSON(ctx, u, cookies, referer)
	if err != nil {
		return snapPage{}, fmt.Errorf("获取 115 分享目录失败：%v", err)
	}
	return parseSnapPage(raw)
}

func parseSnapPage(raw []byte) (snapPage, error) {
	// userinfo.user_id 可能是数字，先用 RawMessage 顶层解析。
	var loose struct {
		State   bool   `json:"state"`
		Error   string `json:"error"`
		Message string `json:"message"`
		Data    struct {
			Userinfo  json.RawMessage `json:"userinfo"`
			Shareinfo struct {
				ShareTitle     string   `json:"share_title"`
				ShareState     int      `json:"share_state"`
				ReceiveCode    string   `json:"receive_code"`
				HasReceiveCode flexUint `json:"has_receive_code"`
			} `json:"shareinfo"`
			Count json.RawMessage `json:"count"`
			List  []fileItem      `json:"list"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &loose); err != nil {
		return snapPage{}, fmt.Errorf("115 分享 snap 返回非 JSON：%v", err)
	}
	if !loose.State {
		msg := firstString(loose.Error, loose.Message, "分享链接无效或已失效")
		if strings.Contains(msg, "密码") || strings.Contains(msg, "提取码") {
			msg = "该分享需要提取码，请在链接后加上 ?password=提取码"
		}
		return snapPage{}, fmt.Errorf("115 分享目录读取失败：%s", msg)
	}
	page := snapPage{
		Items:     loose.Data.List,
		Title:     loose.Data.Shareinfo.ShareTitle,
		ShareOK:   loose.Data.Shareinfo.ShareState == 1,
		HasPasswd: loose.Data.Shareinfo.HasReceiveCode != 0,
	}
	page.OwnerUID = parseLooseString(loose.Data.Userinfo, "user_id")
	if n, ok := parseLooseInt(loose.Data.Count); ok {
		page.Count = n
	} else {
		page.Count = len(page.Items)
	}
	return page, nil
}

// parseLooseString 从 RawMessage 提取字符串或数字形式的字段。
func parseLooseString(raw json.RawMessage, key string) string {
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil {
		return ""
	}
	v, ok := obj[key]
	if !ok {
		return ""
	}
	var s string
	if json.Unmarshal(v, &s) == nil {
		return strings.TrimSpace(s)
	}
	var n json.Number
	if json.Unmarshal(v, &n) == nil {
		return n.String()
	}
	return ""
}

func parseLooseInt(raw json.RawMessage) (int, bool) {
	var n int
	if json.Unmarshal(raw, &n) == nil {
		return n, true
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		if v, err := strconv.Atoi(strings.TrimSpace(s)); err == nil {
			return v, true
		}
	}
	return 0, false
}

// listShareDirAll 分页拉取完整分享目录。
func (c apiClient) listShareDirAll(ctx context.Context, shareCode, cid, cookies, referer string) (snapPage, error) {
	first, err := c.listShareDirPage(ctx, shareCode, cid, cookies, referer, 0)
	if err != nil {
		return snapPage{}, err
	}
	if !first.ShareOK {
		return snapPage{}, errors.New("115 分享链接已失效或被取消")
	}
	if len(first.Items) < pan115SharePageSize || len(first.Items) >= first.Count {
		return first, nil
	}
	merged := append([]fileItem(nil), first.Items...)
	seen := make(map[string]bool, first.Count)
	for _, it := range first.Items {
		seen[it.FID+"|"+it.CID] = true
	}
	for offset := pan115SharePageSize; len(merged) < first.Count && offset < first.Count+pan115SharePageSize*4; offset += pan115SharePageSize {
		more, err := c.listShareDirPage(ctx, shareCode, cid, cookies, referer, offset)
		if err != nil {
			return snapPage{}, err
		}
		added := 0
		for _, it := range more.Items {
			key := it.FID + "|" + it.CID
			if !seen[key] {
				seen[key] = true
				merged = append(merged, it)
				added++
			}
		}
		if len(more.Items) < pan115SharePageSize || added == 0 {
			break
		}
	}
	first.Items = merged
	return first, nil
}

// listDriveDirAll 分页拉取个人网盘目录。
func (c apiClient) listDriveDirAll(ctx context.Context, cid, cookies string) ([]fileItem, error) {
	var merged []fileItem
	seen := make(map[string]bool)
	for offset := 0; ; offset += pan115DrivePageSize {
		params := url.Values{}
		params.Set("aid", "1")
		params.Set("cid", cid)
		params.Set("offset", strconv.Itoa(offset))
		params.Set("limit", strconv.Itoa(pan115DrivePageSize))
		params.Set("type", "0")
		params.Set("show_dir", "1")
		params.Set("fc_mix", "0")
		params.Set("natsort", "1")
		params.Set("count_folders", "1")
		params.Set("format", "json")
		params.Set("o", "user_utime")
		params.Set("asc", "0")
		params.Set("custom_order", "1")
		u := webapiBase + "/files?" + params.Encode()
		raw, err := c.getJSON(ctx, u, cookies, "https://115.com/")
		if err != nil {
			return nil, fmt.Errorf("获取 115 网盘目录失败：%v", err)
		}
		items, count, err := parseDrivePage(raw)
		if err != nil {
			return nil, err
		}
		added := 0
		for _, it := range items {
			key := it.FID + "|" + it.CID
			if !seen[key] {
				seen[key] = true
				merged = append(merged, it)
				added++
			}
		}
		if len(merged) >= count || len(items) < pan115DrivePageSize || added == 0 {
			break
		}
	}
	return merged, nil
}

func parseDrivePage(raw []byte) ([]fileItem, int, error) {
	var env struct {
		State bool       `json:"state"`
		Error string     `json:"error"`
		ErrNo string     `json:"errno"`
		Count int        `json:"count"`
		Data  []fileItem `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, 0, fmt.Errorf("115 网盘目录返回非 JSON：%v", err)
	}
	if !env.State {
		msg := firstString(env.Error, env.ErrNo)
		if msg == "" {
			msg = "目录读取失败（可能需要重新登录 115.com）"
		}
		return nil, 0, fmt.Errorf("115 网盘目录读取失败：%s", msg)
	}
	return env.Data, env.Count, nil
}

// ---------- 目录枚举 ----------

// ProbeShareRoot 执行 Stage 0 轻量探测（<1s）：拉取起始层目录。
func ProbeShareRoot(ctx context.Context, req core.NetdiskRequest, rawCookies, ua string) (*core.ShareEnumResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	st, err := buildState(req, rawCookies)
	if err != nil {
		return nil, err
	}
	client, err := core.NewHTTPClient(BrowserUA, "")
	if err != nil {
		return nil, err
	}
	c := apiClient{http: client}

	var topItems []fileItem
	var rootName string
	if st.Mode == "share" {
		page, err := c.listShareDirAll(ctx, st.ShareCode, st.RootCID, st.Cookies, st.ShareURL)
		if err != nil {
			return nil, err
		}
		st.OwnerUID = page.OwnerUID
		topItems = page.Items
		rootName = sanitizeSegment(firstString(page.Title, "115网盘分享"), "115网盘分享")
	} else {
		if !HasAuthCookie(st.Cookies) {
			return nil, errNotLoggedIn
		}
		items, err := c.listDriveDirAll(ctx, st.RootCID, st.Cookies)
		if err != nil {
			return nil, err
		}
		topItems = items
		rootName = "115网盘"
	}

	if len(req.Fids) > 0 {
		want := make(map[string]bool, len(req.Fids))
		for _, id := range req.Fids {
			if id = strings.TrimSpace(id); id != "" {
				want[id] = true
			}
		}
		var filtered []fileItem
		for _, it := range topItems {
			if want[it.FID] || want[it.CID] {
				filtered = append(filtered, it)
			}
		}
		if len(filtered) > 0 {
			topItems = filtered
		}
	}
	if len(topItems) == 0 {
		return nil, errors.New("115 网盘里没有可下载的文件（空文件夹）")
	}
	if len(topItems) == 1 && topItems[0].isDir() && topItems[0].Name != "" {
		rootName = sanitizeSegment(topItems[0].Name, rootName)
	}

	st.TopItems = topItems
	for _, it := range topItems {
		if !it.isDir() && it.FID != "" && it.PickCode != "" {
			st.PickCodes[it.FID] = it.PickCode
		}
	}
	res := newResult(st, rootName)

	// 顶层仅 1 个普通文件 -> 单文件快路径。
	if len(topItems) == 1 && !topItems[0].isDir() {
		f := topItems[0]
		name := sanitizeSegment(f.Name, "download")
		res.Files = []core.ShareEnumItem{{
			FsID:       f.FID,
			Name:       name,
			RelPath:    name,
			ServerPath: f.PickCode,
			Size:       uint64(f.Size),
			MD5:        firstString(strings.ToLower(f.SHA), strings.ToLower(f.SHA1)),
		}}
		res.TotalSize = uint64(f.Size)
		res.SingleFile = true
	}
	return res, nil
}

func buildState(req core.NetdiskRequest, rawCookies string) (pan115State, error) {
	cookies := SelectCookies(rawCookies)
	if shareCode, receiveCode, err := ParseShareLink(req.ShareURL); err == nil {
		if req.Sekey != nil && strings.TrimSpace(*req.Sekey) != "" {
			receiveCode = strings.TrimSpace(*req.Sekey)
		}
		return pan115State{
			ShareURL:    req.ShareURL,
			Mode:        "share",
			ShareCode:   shareCode,
			ReceiveCode: receiveCode,
			RootCID:     "0",
			Cookies:     cookies,
			PickCodes:   make(map[string]string),
		}, nil
	}
	cid, err := ParseDriveURL(req.ShareURL)
	if err != nil {
		return pan115State{}, err
	}
	return pan115State{
		ShareURL:  req.ShareURL,
		Mode:      "drive",
		RootCID:   cid,
		Cookies:   cookies,
		PickCodes: make(map[string]string),
	}, nil
}

// PrepareSession 跳过目录树重扫，按 Manifest 提示秒级重建会话供续传换链。
func PrepareSession(ctx context.Context, req core.NetdiskRequest, rawCookies, ua string, meta map[string]string) (*core.ShareEnumResult, error) {
	st, err := buildState(req, rawCookies)
	if err != nil {
		return nil, err
	}
	if meta != nil {
		if v := strings.TrimSpace(meta["owner_uid"]); v != "" {
			st.OwnerUID = v
		}
		if st.ReceiveCode == "" {
			st.ReceiveCode = strings.TrimSpace(meta["receive_code"])
		}
	}
	return newResult(st, ""), nil
}

// StreamEnumerate 执行 4 并发 BFS 流式目录树枚举，每发现一批叶子文件立刻通过 onBatch 回调。
func StreamEnumerate(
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
	st, err := cloneState(res)
	if err != nil {
		return err
	}
	client, err := core.NewHTTPClient(BrowserUA, "")
	if err != nil {
		return err
	}
	c := apiClient{http: client}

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
	var pickMu sync.Mutex

	recordPick := func(fid, pc string) {
		if fid == "" || pc == "" {
			return
		}
		pickMu.Lock()
		st.PickCodes[fid] = pc
		pickMu.Unlock()
	}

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
			it.RelPath = dedupeRelPath(it.RelPath, usedLower)
			it.Name = path.Base(it.RelPath)
			allCollected = append(allCollected, it)
			batch = append(batch, it)
			progress.FilesFound++
			progress.TotalBytes += it.Size
			if len(allCollected) >= pan115MaxEnumFiles {
				reachedLimit = true
				core.Logf("115 目录枚举达到文件上限 %d，停止继续扫描", pan115MaxEnumFiles)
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

	toLeaf := func(it fileItem, rel string) core.ShareEnumItem {
		recordPick(it.FID, it.PickCode)
		return core.ShareEnumItem{
			FsID:       it.FID,
			Name:       path.Base(rel),
			RelPath:    rel,
			ServerPath: it.PickCode,
			Size:       uint64(it.Size),
			MD5:        firstString(strings.ToLower(it.SHA), strings.ToLower(it.SHA1)),
		}
	}

	type dirNode struct {
		cid    string
		prefix string
		depth  int
	}

	singleTopDir := len(st.TopItems) == 1 && st.TopItems[0].isDir()
	var topLeaves []core.ShareEnumItem
	var queue []dirNode
	for _, it := range st.TopItems {
		if it.isDir() {
			prefix := ""
			if !singleTopDir {
				prefix = sanitizeSegment(it.Name, "dir")
			}
			queue = append(queue, dirNode{cid: it.CID, prefix: prefix, depth: 1})
			continue
		}
		if it.FID == "" {
			continue
		}
		name := sanitizeSegment(it.Name, "file")
		topLeaves = append(topLeaves, toLeaf(it, name))
	}
	if len(topLeaves) > 0 {
		emitItems(topLeaves)
	} else if onProgress != nil {
		onProgress(progress)
	}

	if len(queue) > 0 {
		var qMu sync.Mutex
		cond := sync.NewCond(&qMu)
		visited := make(map[string]bool, len(queue))
		active := 0
		var firstErr error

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

		isLimit := func() bool {
			emitMu.Lock()
			defer emitMu.Unlock()
			return reachedLimit
		}

		listDir := func(cid string) ([]fileItem, error) {
			if st.Mode == "share" {
				page, lerr := c.listShareDirAll(ctx, st.ShareCode, cid, st.Cookies, st.ShareURL)
				return page.Items, lerr
			}
			return c.listDriveDirAll(ctx, cid, st.Cookies)
		}

		var wg sync.WaitGroup
		for range pan115DirScanWorkers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					qMu.Lock()
					for len(queue) == 0 && active > 0 && firstErr == nil && ctx.Err() == nil && !isLimit() {
						cond.Wait()
					}
					if len(queue) == 0 || firstErr != nil || ctx.Err() != nil || isLimit() {
						qMu.Unlock()
						return
					}
					node := queue[0]
					queue = queue[1:]
					if node.depth > pan115MaxEnumDepth || visited[node.cid] {
						qMu.Unlock()
						continue
					}
					visited[node.cid] = true
					active++
					qMu.Unlock()

					items, lerr := listDir(node.cid)
					if lerr != nil {
						qMu.Lock()
						if firstErr == nil {
							firstErr = fmt.Errorf("枚举 115 子目录 %s 失败：%v", node.prefix, lerr)
						}
						active--
						cond.Broadcast()
						qMu.Unlock()
						return
					}

					var batch []core.ShareEnumItem
					var subDirs []dirNode
					for _, it := range items {
						seg := sanitizeSegment(it.Name, "item")
						rel := seg
						if node.prefix != "" {
							rel = node.prefix + "/" + seg
						}
						if it.isDir() {
							if node.depth+1 <= pan115MaxEnumDepth {
								subDirs = append(subDirs, dirNode{cid: it.CID, prefix: rel, depth: node.depth + 1})
							}
							continue
						}
						if it.FID == "" {
							continue
						}
						batch = append(batch, toLeaf(it, rel))
					}

					emitMu.Lock()
					progress.DirsScanned++
					progSnap := progress
					emitMu.Unlock()
					if onProgress != nil {
						onProgress(progSnap)
					}
					if len(batch) > 0 {
						emitItems(batch)
					}

					qMu.Lock()
					for _, sd := range subDirs {
						if !visited[sd.cid] {
							queue = append(queue, sd)
						}
					}
					active--
					cond.Broadcast()
					qMu.Unlock()
				}
			}()
		}
		wg.Wait()
		if firstErr != nil {
			return firstErr
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}

	if len(allCollected) == 0 {
		return errors.New("115 网盘里没有可下载的文件（空文件夹）")
	}
	res.Files = allCollected
	res.TotalSize = progress.TotalBytes
	// 把流扫期间收集到的 pickcode 写回会话（State 为值类型，需覆盖）。
	res.State = st
	res.Extra = sessionExtra(*st)
	return nil
}

// EnumerateShare 执行完整的目录树枚举。
func EnumerateShare(ctx context.Context, req core.NetdiskRequest, rawCookies, ua string, onProgress func(core.EnumProgress)) (*core.ShareEnumResult, error) {
	sess, err := ProbeShareRoot(ctx, req, rawCookies, ua)
	if err != nil {
		return nil, err
	}
	if sess.IsSingleFile() {
		return sess, nil
	}
	if err := StreamEnumerate(ctx, sess, req, ua, nil, onProgress); err != nil {
		return nil, err
	}
	return sess, nil
}

// ResolveShare 一次性解析并换取直链（供未走流式快路径的调用方使用）。
func ResolveShare(req core.NetdiskRequest, rawCookies, ua string) ([]core.ResolvedFile, error) {
	ctx := context.Background()
	sess, err := EnumerateShare(ctx, req, rawCookies, ua, nil)
	if err != nil {
		return nil, err
	}
	return ResolveBatch(ctx, sess, sess.Files, ua)
}

// ---------- 换链 ----------

type downurlResult struct {
	FID  string
	Name string
	Size uint64
	URL  string
}

// resolveShareDownurl 分享模式单跳换链。
func (c apiClient) resolveShareDownurl(ctx context.Context, ownerUID, shareCode, fid, receiveCode, cookies, referer string) (downurlResult, error) {
	params := url.Values{}
	params.Set("dl", "1")
	params.Set("user_id", ownerUID)
	params.Set("share_code", shareCode)
	params.Set("file_id", fid)
	if receiveCode != "" {
		params.Set("receive_code", receiveCode)
	}
	u := shareBase + "/webapi/share/downurl?" + params.Encode()
	raw, err := c.getJSON(ctx, u, cookies, referer)
	if err != nil {
		return downurlResult{}, fmt.Errorf("获取 115 分享直链失败：%v", err)
	}
	var env struct {
		State bool   `json:"state"`
		Error string `json:"error"`
		Data  struct {
			FID  string   `json:"fid"`
			Name string   `json:"fn"`
			Size flexUint `json:"fs"`
			URL  struct {
				URL string `json:"url"`
			} `json:"url"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return downurlResult{}, fmt.Errorf("115 downurl 响应无效：%v", err)
	}
	if !env.State {
		msg := firstString(env.Error, "获取下载直链失败")
		if strings.Contains(msg, "密码") || strings.Contains(msg, "提取码") {
			msg = "提取码错误或缺失，请在链接后加上 ?password=提取码"
		}
		return downurlResult{}, fmt.Errorf("115 分享直链获取失败：%s", msg)
	}
	if env.Data.URL.URL == "" {
		return downurlResult{}, errors.New("115 未返回该文件的下载直链")
	}
	return downurlResult{
		FID:  firstString(env.Data.FID, fid),
		Name: env.Data.Name,
		Size: uint64(env.Data.Size),
		URL:  env.Data.URL.URL,
	}, nil
}

// resolveDriveDownurl 个人网盘模式两跳换链：pickcode -> file_url_302 -> file_url。
func (c apiClient) resolveDriveDownurl(ctx context.Context, pickCode, cookies string) (downurlResult, error) {
	params := url.Values{}
	params.Set("pickcode", pickCode)
	params.Set("format", "json")
	params.Set("dl", "1")
	u := webapiBase + "/files/download?" + params.Encode()
	raw, err := c.getJSON(ctx, u, cookies, "https://115.com/")
	if err != nil {
		return downurlResult{}, fmt.Errorf("获取 115 下载信息失败：%v", err)
	}
	var env struct {
		State       bool     `json:"state"`
		Error       string   `json:"error"`
		Message     string   `json:"message"`
		FileName    string   `json:"file_name"`
		FileSize    flexUint `json:"file_size"`
		FileID      string   `json:"file_id"`
		FileURL302  string   `json:"file_url_302"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return downurlResult{}, fmt.Errorf("115 files/download 响应无效：%v", err)
	}
	if !env.State {
		return downurlResult{}, fmt.Errorf("115 直链获取失败：%s", firstString(env.Error, env.Message, "请检查登录态"))
	}
	if env.FileURL302 == "" {
		return downurlResult{}, errors.New("115 未返回 file_url_302 中转地址")
	}
	// 第二跳：中转地址返回 JSON（不是重定向），取 file_url。
	raw2, err := c.getJSON(ctx, env.FileURL302, cookies, "https://115.com/")
	if err != nil {
		return downurlResult{}, fmt.Errorf("获取 115 中转直链失败：%v", err)
	}
	var env2 struct {
		State   bool   `json:"state"`
		Error   string `json:"error"`
		FileURL string `json:"file_url"`
	}
	if err := json.Unmarshal(raw2, &env2); err != nil {
		return downurlResult{}, fmt.Errorf("115 中转响应无效：%v", err)
	}
	if !env2.State || env2.FileURL == "" {
		return downurlResult{}, fmt.Errorf("115 中转直链获取失败：%s", firstString(env2.Error, "未返回 file_url"))
	}
	return downurlResult{
		FID:  env.FileID,
		Name: env.FileName,
		Size: uint64(env.FileSize),
		URL:  env2.FileURL,
	}, nil
}

// ResolveBatch 按会话模式分批换链：分享模式 file_id 单跳，个人网盘模式 pickcode 两跳，4 并发。
func ResolveBatch(ctx context.Context, res *core.ShareEnumResult, items []core.ShareEnumItem, ua string) ([]core.ResolvedFile, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if res == nil || len(items) == 0 {
		return nil, errors.New("没有可下载的文件")
	}
	st, err := cloneState(res)
	if err != nil {
		return nil, err
	}
	if st.Mode == "drive" && !HasAuthCookie(st.Cookies) {
		return nil, errNotLoggedIn
	}
	if st.Mode == "share" && st.OwnerUID == "" {
		return nil, errors.New("缺少 115 分享所有者信息，请重新添加分享链接")
	}

	client, err := core.NewHTTPClient(BrowserUA, "")
	if err != nil {
		return nil, err
	}
	c := apiClient{http: client}

	type result struct {
		idx int
		rf  core.ResolvedFile
		err error
	}
	expiresAt := time.Now().Unix() + pan115DlinkValidSecs
	results := make([]result, len(items))
	sem := make(chan struct{}, pan115ResolveWorkers)
	var wg sync.WaitGroup

	for i, it := range items {
		wg.Add(1)
		go func(i int, it core.ShareEnumItem) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				results[i] = result{idx: i, err: ctx.Err()}
				return
			}
			var dl downurlResult
			var rerr error
			if st.Mode == "share" {
				dl, rerr = c.resolveShareDownurl(ctx, st.OwnerUID, st.ShareCode, it.FsID, st.ReceiveCode, st.Cookies, st.ShareURL)
			} else {
				pc := strings.TrimSpace(it.ServerPath)
				if pc == "" {
					pc = st.PickCodes[it.FsID]
				}
				if pc == "" {
					rerr = fmt.Errorf("文件 %s 缺少 pickcode，请重新添加链接", firstString(it.Name, it.FsID))
				} else {
					dl, rerr = c.resolveDriveDownurl(ctx, pc, st.Cookies)
				}
			}
			if rerr != nil {
				results[i] = result{idx: i, err: rerr}
				return
			}
			name := firstString(it.Name, dl.Name, "download")
			size := it.Size
			if size == 0 {
				size = dl.Size
			}
			results[i] = result{idx: i, rf: core.ResolvedFile{
				Dlink:        dl.URL,
				Filename:     name,
				Size:         size,
				FsID:         it.FsID,
				RelPath:      firstString(it.RelPath, name),
				NeedsCookies: true,
				ExpiresAt:    expiresAt,
			}}
		}(i, it)
	}
	wg.Wait()

	out := make([]core.ResolvedFile, 0, len(items))
	var firstErr error
	for _, r := range results {
		if r.err != nil && firstErr == nil {
			firstErr = r.err
		}
		if r.rf.Dlink != "" {
			out = append(out, r.rf)
		}
	}
	if len(out) == 0 {
		if firstErr != nil {
			return nil, firstErr
		}
		return nil, errors.New("115 换链结果为空")
	}
	// 部分失败但已有成功结果时，若失败比例高则整体报错更诚实；此处与夸克一致：要么全成功，失败则报错。
	if firstErr != nil && len(out) < len(items) {
		return nil, firstErr
	}
	return out, nil
}

// ---------- 小工具 ----------

func sanitizeSegment(name, fallback string) string {
	s := strings.TrimSpace(core.SanitizeFilename(name))
	if s == "" || s == "." || s == ".." {
		return fallback
	}
	return s
}

func dedupeRelPath(rel string, usedLower map[string]int) string {
	if _, ok := core.SafeRelative(rel); !ok {
		rel = sanitizeSegment(path.Base(rel), "file")
	}
	key := strings.ToLower(rel)
	n := usedLower[key]
	usedLower[key] = n + 1
	if n == 0 {
		return rel
	}
	dir := path.Dir(rel)
	base := path.Base(rel)
	ext := path.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	alt := fmt.Sprintf("%s (%d)%s", stem, n+1, ext)
	if dir != "." && dir != "" {
		return dir + "/" + alt
	}
	return alt
}

func firstString(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
