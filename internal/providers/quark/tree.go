package quark

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/meimingqi222/quickget/internal/core"
)

const (
	quarkDetailPageSize = 100
	quarkDirScanWorkers = 8
	quarkSaveBatchSize  = 20
	quarkMaxEnumDepth   = 32
	quarkMaxEnumFiles   = 50000
	quarkDlinkValidSecs = 30 * 60
)

type shareDetailItem struct {
	FID           string `json:"fid"`
	FileName      string `json:"file_name"`
	PdirFID       string `json:"pdir_fid"`
	Size          uint64 `json:"size"`
	FileType      int    `json:"file_type"` // 0=目录, 1=文件
	Dir           bool   `json:"dir"`
	File          bool   `json:"file"`
	ShareFIDToken string `json:"share_fid_token"`
}

func (it shareDetailItem) isDir() bool {
	if it.Dir {
		return true
	}
	if it.File {
		return false
	}
	return it.FileType == 0
}

type quarkFileMeta struct {
	PdirFID       string
	ShareFIDToken string
}

// quarkState 是夸克插件私有会话状态，按值挂在 core.ShareEnumResult.State 上。
type quarkState struct {
	ShareURL   string
	PwdID      string
	Passcode   string
	Stoken     string
	StartDir   string
	Cookies    string
	TempDirFID string
	TopItems   []shareDetailItem
	FileMeta   map[string]quarkFileMeta
}

func cloneQuarkState(res *core.ShareEnumResult) (*quarkState, error) {
	if res == nil {
		return nil, errors.New("缺少夸克分享会话")
	}
	var st quarkState
	switch v := res.State.(type) {
	case quarkState:
		st = v
	case *quarkState:
		if v == nil {
			return nil, errors.New("夸克会话状态为空")
		}
		st = *v
	default:
		return nil, errors.New("夸克会话状态无效")
	}
	if st.ShareURL == "" {
		st.ShareURL = res.ShareURL
	}
	if st.FileMeta != nil {
		copied := make(map[string]quarkFileMeta, len(st.FileMeta))
		for k, v := range st.FileMeta {
			copied[k] = v
		}
		st.FileMeta = copied
	} else {
		st.FileMeta = make(map[string]quarkFileMeta)
	}
	return &st, nil
}

// encodeServerMeta 把 pdir_fid 与 share_fid_token 编码进 ShareEnumItem.ServerPath，
// 持久化到 Manifest 后暂停重启续传无需重扫目录树即可直接转存换链。
func encodeServerMeta(pdirFID, token string) string {
	if pdirFID == "" {
		pdirFID = "0"
	}
	return pdirFID + "|" + token
}

func decodeServerMeta(raw string) (pdirFID, token string, ok bool) {
	pdir, tok, found := strings.Cut(raw, "|")
	if !found || tok == "" {
		return "", "", false
	}
	if pdir == "" {
		pdir = "0"
	}
	return pdir, tok, true
}

// ProbeShareRoot 执行 Stage 0 轻量探测（<1s）：换取 stoken 并拉取起始层目录。
func ProbeShareRoot(ctx context.Context, req core.NetdiskRequest, rawCookies, ua string) (*core.ShareEnumResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	pwdID, passcode, hashDir, err := ParseShareURL(req.ShareURL)
	if err != nil {
		return nil, err
	}
	if req.Sekey != nil && strings.TrimSpace(*req.Sekey) != "" {
		passcode = strings.TrimSpace(*req.Sekey)
	}
	startDir := strings.TrimSpace(req.Dir)
	if startDir == "" {
		startDir = hashDir
	}
	if startDir == "" {
		startDir = "0"
	}

	cookies := SelectCookies(rawCookies)
	client, err := core.NewHTTPClient(PCClientUA, "")
	if err != nil {
		return nil, err
	}
	q := quarkClient{http: client}

	stoken, shareTitle, err := q.fetchShareToken(ctx, pwdID, passcode, cookies)
	if err != nil {
		return nil, err
	}
	topItems, detailTitle, err := q.listShareDirAllPages(ctx, pwdID, stoken, startDir, cookies)
	if err != nil {
		return nil, err
	}
	if len(req.Fids) > 0 {
		want := make(map[string]bool, len(req.Fids))
		for _, id := range req.Fids {
			if id = strings.TrimSpace(id); id != "" {
				want[id] = true
			}
		}
		var filtered []shareDetailItem
		for _, it := range topItems {
			if want[it.FID] {
				filtered = append(filtered, it)
			}
		}
		if len(filtered) > 0 {
			topItems = filtered
		}
	}
	if len(topItems) == 0 {
		return nil, errors.New("夸克分享里没有可下载的文件（空文件夹）")
	}

	rootName := sanitizeSegment(firstString(detailTitle, shareTitle, topItems[0].FileName), "夸克网盘分享")
	if len(topItems) == 1 && topItems[0].isDir() && topItems[0].FileName != "" {
		rootName = sanitizeSegment(topItems[0].FileName, rootName)
	}

	fileMeta := make(map[string]quarkFileMeta, len(topItems))
	for _, it := range topItems {
		if !it.isDir() && it.FID != "" {
			pdir := firstString(it.PdirFID, startDir)
			fileMeta[it.FID] = quarkFileMeta{PdirFID: pdir, ShareFIDToken: it.ShareFIDToken}
		}
	}

	st := quarkState{
		ShareURL: req.ShareURL,
		PwdID:    pwdID,
		Passcode: passcode,
		Stoken:   stoken,
		StartDir: startDir,
		Cookies:  cookies,
		TopItems: topItems,
		FileMeta: fileMeta,
	}
	res := &core.ShareEnumResult{
		Provider: "quark",
		ShareURL: req.ShareURL,
		RootName: rootName,
		ShareID:  pwdID,
		Extra: map[string]string{
			"pwd_id":   pwdID,
			"passcode": passcode,
			"stoken":   stoken,
		},
		State: st,
	}

	// 顶层仅 1 个普通文件 -> 走单文件快路径。
	if len(topItems) == 1 && !topItems[0].isDir() {
		f := topItems[0]
		name := sanitizeSegment(f.FileName, "download")
		pdir := firstString(f.PdirFID, startDir)
		res.Files = []core.ShareEnumItem{{
			FsID:       f.FID,
			Name:       name,
			RelPath:    name,
			ServerPath: encodeServerMeta(pdir, f.ShareFIDToken),
			Size:       f.Size,
		}}
		res.TotalSize = f.Size
		res.SingleFile = true
	}
	return res, nil
}

// PrepareSession 跳过目录树重扫，仅重新校验或复用 stoken 以供 Manifest 秒级续传。
func PrepareSession(ctx context.Context, req core.NetdiskRequest, rawCookies, ua string, meta map[string]string) (*core.ShareEnumResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	pwdID, passcode, startDir, err := ParseShareURL(req.ShareURL)
	if err != nil {
		return nil, err
	}
	if req.Sekey != nil && strings.TrimSpace(*req.Sekey) != "" {
		passcode = strings.TrimSpace(*req.Sekey)
	}
	if passcode == "" && meta != nil {
		passcode = strings.TrimSpace(meta["passcode"])
	}
	if startDir == "" {
		startDir = "0"
	}
	cookies := SelectCookies(rawCookies)

	stoken := ""
	if meta != nil {
		stoken = strings.TrimSpace(meta["stoken"])
	}
	if stoken == "" {
		client, err := core.NewHTTPClient(PCClientUA, "")
		if err != nil {
			return nil, err
		}
		q := quarkClient{http: client}
		stoken, _, err = q.fetchShareToken(ctx, pwdID, passcode, cookies)
		if err != nil {
			return nil, err
		}
	}

	st := quarkState{
		ShareURL: req.ShareURL,
		PwdID:    pwdID,
		Passcode: passcode,
		Stoken:   stoken,
		StartDir: startDir,
		Cookies:  cookies,
		FileMeta: make(map[string]quarkFileMeta),
	}
	return &core.ShareEnumResult{
		Provider: "quark",
		ShareURL: req.ShareURL,
		ShareID:  pwdID,
		Extra: map[string]string{
			"pwd_id":   pwdID,
			"passcode": passcode,
			"stoken":   stoken,
		},
		State: st,
	}, nil
}

// StreamEnumerate 执行 8 并发 BFS 流式目录树枚举，每发现一批叶子文件立刻通过 onBatch 回调。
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
	st, err := cloneQuarkState(res)
	if err != nil {
		return err
	}
	client, err := core.NewHTTPClient(PCClientUA, "")
	if err != nil {
		return err
	}
	q := quarkClient{http: client}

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
			it.RelPath = dedupeRelPath(it.RelPath, usedLower)
			it.Name = path.Base(it.RelPath)
			allCollected = append(allCollected, it)
			batch = append(batch, it)
			progress.FilesFound++
			progress.TotalBytes += it.Size
			if len(allCollected) >= quarkMaxEnumFiles {
				reachedLimit = true
				core.Logf("夸克目录枚举达到文件上限 %d，停止继续扫描", quarkMaxEnumFiles)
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

	type dirNode struct {
		fid    string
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
				prefix = sanitizeSegment(it.FileName, "dir")
			}
			queue = append(queue, dirNode{fid: it.FID, prefix: prefix, depth: 1})
			continue
		}
		name := sanitizeSegment(it.FileName, "file")
		pdir := firstString(it.PdirFID, st.StartDir)
		topLeaves = append(topLeaves, core.ShareEnumItem{
			FsID:       it.FID,
			Name:       name,
			RelPath:    name,
			ServerPath: encodeServerMeta(pdir, it.ShareFIDToken),
			Size:       it.Size,
		})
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

		var wg sync.WaitGroup
		for range quarkDirScanWorkers {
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
					if node.depth > quarkMaxEnumDepth || visited[node.fid] {
						qMu.Unlock()
						continue
					}
					visited[node.fid] = true
					active++
					qMu.Unlock()

					items, _, lerr := q.listShareDirAllPages(ctx, st.PwdID, st.Stoken, node.fid, st.Cookies)
					if lerr != nil {
						qMu.Lock()
						if firstErr == nil {
							firstErr = fmt.Errorf("枚举夸克子目录 %s 失败：%v", node.prefix, lerr)
						}
						active--
						cond.Broadcast()
						qMu.Unlock()
						return
					}

					var batch []core.ShareEnumItem
					var subDirs []dirNode
					for _, it := range items {
						seg := sanitizeSegment(it.FileName, "item")
						rel := seg
						if node.prefix != "" {
							rel = node.prefix + "/" + seg
						}
						if it.isDir() {
							if it.FID != "" && node.depth+1 <= quarkMaxEnumDepth {
								subDirs = append(subDirs, dirNode{fid: it.FID, prefix: rel, depth: node.depth + 1})
							}
							continue
						}
						if it.FID == "" {
							continue
						}
						pdir := firstString(it.PdirFID, node.fid)
						batch = append(batch, core.ShareEnumItem{
							FsID:       it.FID,
							Name:       seg,
							RelPath:    rel,
							ServerPath: encodeServerMeta(pdir, it.ShareFIDToken),
							Size:       it.Size,
						})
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
						if !visited[sd.fid] {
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
		return errors.New("夸克分享里没有可下载的文件（空文件夹）")
	}
	res.Files = allCollected
	res.TotalSize = progress.TotalBytes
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

// ResolveShare 一次性解析分享并换取直链（供未走流式快路径的调用方使用）。
func ResolveShare(req core.NetdiskRequest, rawCookies, ua string) ([]core.ResolvedFile, error) {
	ctx := context.Background()
	sess, err := EnumerateShare(ctx, req, rawCookies, ua, nil)
	if err != nil {
		return nil, err
	}
	return ResolveBatch(ctx, sess, sess.Files, ua)
}

// ResolveBatch 按 pdir_fid 分组、每批 <=20 个转存到个人网盘 /QuickGet_tmp 临时目录，
// 并使用 PC 客户端 UA 调用 /1/clouddrive/file/download 换取支持 >1GB 文件的真实直链。
func ResolveBatch(ctx context.Context, res *core.ShareEnumResult, items []core.ShareEnumItem, ua string) ([]core.ResolvedFile, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if res == nil || len(items) == 0 {
		return nil, errors.New("没有可下载的文件")
	}
	st, err := cloneQuarkState(res)
	if err != nil {
		return nil, err
	}
	if !HasAuthCookie(st.Cookies) {
		return nil, errors.New("下载夸克网盘文件需要先在浏览器登录 pan.quark.cn")
	}

	client, err := core.NewHTTPClient(PCClientUA, "")
	if err != nil {
		return nil, err
	}
	q := quarkClient{http: client}

	// 确保临时目录 /QuickGet_tmp 存在。
	tmpDirFID, err := q.ensureTempDir(ctx, st.Cookies)
	if err != nil {
		return nil, fmt.Errorf("准备夸克临时目录失败：%v", err)
	}

	// 按 pdir_fid 分组（夸克 /share/sharepage/save 要求单次请求的 fid_list 同属一个父目录）。
	type groupedItem struct {
		item  core.ShareEnumItem
		token string
	}
	var pdirOrder []string
	groups := make(map[string][]groupedItem)
	for _, it := range items {
		pdir, tok, ok := decodeServerMeta(it.ServerPath)
		if !ok {
			if m, found := st.FileMeta[it.FsID]; found {
				pdir, tok, ok = m.PdirFID, m.ShareFIDToken, true
			}
		}
		if !ok || tok == "" {
			return nil, fmt.Errorf("文件 %s 缺少夸克 share_fid_token，请重新添加分享链接", firstString(it.Name, it.FsID))
		}
		if _, exists := groups[pdir]; !exists {
			pdirOrder = append(pdirOrder, pdir)
		}
		groups[pdir] = append(groups[pdir], groupedItem{item: it, token: tok})
	}

	expiresAt := time.Now().Unix() + quarkDlinkValidSecs
	var out []core.ResolvedFile

	for _, pdir := range pdirOrder {
		list := groups[pdir]
		for start := 0; start < len(list); start += quarkSaveBatchSize {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			end := min(start+quarkSaveBatchSize, len(list))
			chunk := list[start:end]

			fids := make([]string, len(chunk))
			tokens := make([]string, len(chunk))
			for i, g := range chunk {
				fids[i] = g.item.FsID
				tokens[i] = g.token
			}

			savedFids, err := q.saveShareFiles(ctx, st.PwdID, st.Stoken, pdir, tmpDirFID, fids, tokens, st.Cookies)
			if err != nil {
				return nil, err
			}
			// 若换链阶段出错，自动清理本次已转存的临时文件。
			cleanupOnErr := true
			defer func(ids []string, ck string, flag *bool) {
				if *flag && len(ids) > 0 {
					_ = DeleteFiles(context.Background(), ck, ids)
				}
			}(savedFids, st.Cookies, &cleanupOnErr)

			dlEntries, mergedCookies, err := q.fetchDownloadLinks(ctx, savedFids, st.Cookies)
			if err != nil {
				return nil, err
			}
			st.Cookies = mergedCookies

			bySavedFID := make(map[string]quarkDownloadEntry, len(dlEntries))
			for _, d := range dlEntries {
				bySavedFID[d.FID] = d
			}

			for i, g := range chunk {
				var entry quarkDownloadEntry
				var savedFID string
				if i < len(savedFids) {
					savedFID = savedFids[i]
					entry = bySavedFID[savedFID]
				}
				if entry.DownloadURL == "" && i < len(dlEntries) {
					entry = dlEntries[i]
					if savedFID == "" {
						savedFID = entry.FID
					}
				}
				if entry.DownloadURL == "" {
					return nil, fmt.Errorf("夸克未返回文件 %s 的下载直链", g.item.Name)
				}
				size := g.item.Size
				if size == 0 {
					size = entry.Size
				}
				name := firstString(g.item.Name, entry.FileName, "download")
				rel := firstString(g.item.RelPath, name)
				out = append(out, core.ResolvedFile{
					Dlink:           entry.DownloadURL,
					Filename:        name,
					Size:            size,
					TransferPath:    savedFID,
					FsID:            g.item.FsID,
					RelPath:         rel,
					NeedsCookies:    true,
					DownloadCookies: mergedCookies,
					ExpiresAt:       expiresAt,
				})
			}
			cleanupOnErr = false
		}
	}

	if len(out) == 0 {
		return nil, errors.New("夸克换链结果为空")
	}
	return out, nil
}

// ---------- 夸克底层 HTTP API 封装 ----------

type quarkClient struct {
	http *core.HTTPClient
}

func (q quarkClient) postJSON(ctx context.Context, rawURL, cookies string, body any) ([]byte, []*http.Cookie, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, nil, err
	}
	hdr := quarkHeaders(cookies)
	hdr.Set("Content-Type", "application/json;charset=UTF-8")
	resp, err := q.http.Do(core.Request{
		Ctx:     ctx,
		Method:  http.MethodPost,
		URL:     rawURL,
		Header:  hdr,
		Body:    string(payload),
		Timeout: 30 * time.Second,
	})
	if err != nil {
		return nil, nil, err
	}
	setCookies := resp.Cookies()
	text, err := resp.Text()
	if err != nil {
		return nil, setCookies, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, setCookies, fmt.Errorf("HTTP %d：%s", resp.StatusCode, core.TruncateHead(text, 240))
	}
	return []byte(text), setCookies, nil
}

func (q quarkClient) getJSON(ctx context.Context, rawURL, cookies string) ([]byte, error) {
	resp, err := q.http.Do(core.Request{
		Ctx:     ctx,
		Method:  http.MethodGet,
		URL:     rawURL,
		Header:  quarkHeaders(cookies),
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

func (q quarkClient) fetchShareToken(ctx context.Context, pwdID, passcode, cookies string) (stoken, title string, err error) {
	u := driveHBase + "/1/clouddrive/share/sharepage/token?pr=ucpro&fr=pc"
	raw, _, err := q.postJSON(ctx, u, cookies, map[string]any{
		"pwd_id":                            pwdID,
		"passcode":                          passcode,
		"support_visit_limit_private_share": true,
	})
	if err != nil {
		return "", "", fmt.Errorf("获取夸克分享 token 失败：%v", err)
	}
	var env struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Data    struct {
			Stoken string `json:"stoken"`
			Title  string `json:"title"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return "", "", fmt.Errorf("夸克 sharepage/token 响应无效：%v", err)
	}
	if env.Code != 0 {
		return "", "", fmt.Errorf("夸克分享验证失败（code=%d）：%s", env.Code, firstString(env.Message, "请检查分享链接或提取码"))
	}
	if env.Data.Stoken == "" {
		return "", "", errors.New("夸克分享未返回 stoken（可能需要提取码或链接已失效）")
	}
	return env.Data.Stoken, env.Data.Title, nil
}

func (q quarkClient) listShareDirAllPages(ctx context.Context, pwdID, stoken, pdirFID, cookies string) ([]shareDetailItem, string, error) {
	fetchPage := func(page int) ([]shareDetailItem, string, int, error) {
		params := url.Values{}
		params.Set("pr", "ucpro")
		params.Set("fr", "pc")
		params.Set("ver", "2")
		params.Set("pwd_id", pwdID)
		params.Set("stoken", stoken)
		params.Set("pdir_fid", pdirFID)
		params.Set("force", "0")
		params.Set("_page", fmt.Sprintf("%d", page))
		params.Set("_size", fmt.Sprintf("%d", quarkDetailPageSize))
		params.Set("_fetch_share", "1")
		params.Set("_fetch_total", "1")
		params.Set("_sort", "file_type:asc,file_name:asc")
		u := driveHBase + "/1/clouddrive/share/sharepage/detail?" + params.Encode()

		var raw []byte
		var err error
		for attempt := range 3 {
			raw, err = q.getJSON(ctx, u, cookies)
			if err == nil {
				break
			}
			if ctx.Err() != nil {
				return nil, "", 0, ctx.Err()
			}
			select {
			case <-ctx.Done():
				return nil, "", 0, ctx.Err()
			case <-time.After(time.Duration(250*(attempt+1)) * time.Millisecond):
			}
		}
		if err != nil {
			return nil, "", 0, err
		}
		var env struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
			Data    struct {
				Share struct {
					Title string `json:"title"`
				} `json:"share"`
				List []shareDetailItem `json:"list"`
			} `json:"data"`
			Metadata struct {
				Total int `json:"_total"`
			} `json:"metadata"`
		}
		if err := json.Unmarshal(raw, &env); err != nil {
			return nil, "", 0, fmt.Errorf("夸克 sharepage/detail 返回非 JSON：%v", err)
		}
		if env.Code != 0 {
			return nil, "", 0, fmt.Errorf("夸克目录列表失败（code=%d）：%s", env.Code, env.Message)
		}
		return env.Data.List, env.Data.Share.Title, env.Metadata.Total, nil
	}

	first, title, total, err := fetchPage(1)
	if err != nil {
		return nil, "", err
	}
	if len(first) < quarkDetailPageSize || (total > 0 && len(first) >= total) {
		return first, title, nil
	}

	merged := append([]shareDetailItem(nil), first...)
	seen := make(map[string]bool, max(total, len(first)))
	for _, it := range first {
		seen[it.FID] = true
	}

	maxPages := 100
	if total > 0 {
		maxPages = min((total+quarkDetailPageSize-1)/quarkDetailPageSize, 200)
	}
	for page := 2; page <= maxPages; page++ {
		more, _, _, err := fetchPage(page)
		if err != nil {
			return nil, "", err
		}
		added := 0
		for _, it := range more {
			if it.FID != "" && !seen[it.FID] {
				seen[it.FID] = true
				merged = append(merged, it)
				added++
			}
		}
		if len(more) < quarkDetailPageSize || added == 0 {
			break
		}
	}
	return merged, title, nil
}

func (q quarkClient) ensureTempDir(ctx context.Context, cookies string) (string, error) {
	// 1. 先查找根目录是否已有 QuickGet_tmp。
	if fid, ok := q.findRootDir(ctx, tempDirName, cookies); ok {
		return fid, nil
	}
	// 2. 不存在则创建。
	u := drivePCBase + "/1/clouddrive/file?pr=ucpro&fr=pc"
	raw, _, err := q.postJSON(ctx, u, cookies, map[string]any{
		"pdir_fid":      "0",
		"file_name":     tempDirName,
		"dir_path":      "",
		"dir_init_lock": false,
	})
	if err != nil {
		// 并发创建冲突时回查一次。
		if fid, ok := q.findRootDir(ctx, tempDirName, cookies); ok {
			return fid, nil
		}
		return "", err
	}
	var env struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Data    struct {
			FID string `json:"fid"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return "", err
	}
	if env.Code == 0 && env.Data.FID != "" {
		return env.Data.FID, nil
	}
	if fid, ok := q.findRootDir(ctx, tempDirName, cookies); ok {
		return fid, nil
	}
	return "", fmt.Errorf("创建临时目录失败（code=%d）：%s", env.Code, env.Message)
}

func (q quarkClient) findRootDir(ctx context.Context, name, cookies string) (string, bool) {
	u := drivePCBase + "/1/clouddrive/file/sort?pr=ucpro&fr=pc&pdir_fid=0&_page=1&_size=100&_fetch_total=1&_sort=file_type:asc,updated_at:desc"
	raw, err := q.getJSON(ctx, u, cookies)
	if err != nil {
		return "", false
	}
	var env struct {
		Code int `json:"code"`
		Data struct {
			List []shareDetailItem `json:"list"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &env) != nil || env.Code != 0 {
		return "", false
	}
	for _, it := range env.Data.List {
		if it.isDir() && it.FileName == name && it.FID != "" {
			return it.FID, true
		}
	}
	return "", false
}

func (q quarkClient) saveShareFiles(ctx context.Context, pwdID, stoken, pdirFID, toPdirFID string, fids, fidTokens []string, cookies string) ([]string, error) {
	u := driveHBase + "/1/clouddrive/share/sharepage/save?pr=ucpro&fr=pc"
	raw, _, err := q.postJSON(ctx, u, cookies, map[string]any{
		"pwd_id":         pwdID,
		"stoken":         stoken,
		"pdir_fid":       pdirFID,
		"to_pdir_fid":    toPdirFID,
		"fid_list":       fids,
		"fid_token_list": fidTokens,
		"scene":          "link",
	})
	if err != nil {
		return nil, fmt.Errorf("夸克转存失败：%v", err)
	}
	var env struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Data    struct {
			TaskID   string `json:"task_id"`
			TaskSync bool   `json:"task_sync"`
			TaskResp struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
				Data    struct {
					Status int `json:"status"`
					SaveAs struct {
						SaveAsTopFids []string `json:"save_as_top_fids"`
					} `json:"save_as"`
				} `json:"data"`
			} `json:"task_resp"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("夸克转存响应无效：%v", err)
	}
	if env.Code != 0 {
		return nil, fmt.Errorf("夸克转存失败（code=%d）：%s", env.Code, firstString(env.Message, "请检查网盘剩余容量或登录态"))
	}
	if env.Data.TaskSync && len(env.Data.TaskResp.Data.SaveAs.SaveAsTopFids) > 0 {
		return env.Data.TaskResp.Data.SaveAs.SaveAsTopFids, nil
	}
	if env.Data.TaskID == "" {
		return nil, errors.New("夸克转存未返回 task_id")
	}
	return q.pollTaskSavedFids(ctx, env.Data.TaskID, cookies)
}

func (q quarkClient) pollTaskSavedFids(ctx context.Context, taskID, cookies string) ([]string, error) {
	for retry := range 30 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		u := fmt.Sprintf("%s/1/clouddrive/task?pr=ucpro&fr=pc&task_id=%s&retry_index=%d",
			drivePCBase, url.QueryEscape(taskID), retry)
		raw, err := q.getJSON(ctx, u, cookies)
		if err != nil {
			return nil, fmt.Errorf("查询夸克转存任务失败：%v", err)
		}
		var env struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
			Data    struct {
				Status  int    `json:"status"` // 0/1=进行中, 2=完成, 3=失败
				Message string `json:"message"`
				SaveAs  struct {
					SaveAsTopFids []string `json:"save_as_top_fids"`
				} `json:"save_as"`
			} `json:"data"`
		}
		if err := json.Unmarshal(raw, &env); err != nil {
			return nil, fmt.Errorf("夸克任务查询响应无效：%v", err)
		}
		if env.Code != 0 {
			return nil, fmt.Errorf("夸克转存任务异常（code=%d）：%s", env.Code, env.Message)
		}
		switch env.Data.Status {
		case 2:
			if len(env.Data.SaveAs.SaveAsTopFids) == 0 {
				return nil, errors.New("夸克转存完成但未返回文件 fid")
			}
			return env.Data.SaveAs.SaveAsTopFids, nil
		case 3:
			return nil, fmt.Errorf("夸克转存失败：%s", firstString(env.Data.Message, "请检查网盘剩余空间"))
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(400 * time.Millisecond):
		}
	}
	return nil, errors.New("等待夸克转存完成超时")
}

type quarkDownloadEntry struct {
	FID         string `json:"fid"`
	FileName    string `json:"file_name"`
	Size        uint64 `json:"size"`
	DownloadURL string `json:"download_url"`
}

func (q quarkClient) fetchDownloadLinks(ctx context.Context, savedFids []string, cookies string) ([]quarkDownloadEntry, string, error) {
	u := drivePCBase + "/1/clouddrive/file/download?pr=ucpro&fr=pc&uc_param_str="
	raw, setCookies, err := q.postJSON(ctx, u, cookies, map[string]any{
		"fids": savedFids,
	})
	if err != nil {
		return nil, cookies, fmt.Errorf("获取夸克下载直链失败：%v", err)
	}
	mergedCookies := MergeSetCookies(cookies, setCookies)
	var env struct {
		Code    int                  `json:"code"`
		Message string               `json:"message"`
		Data    []quarkDownloadEntry `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, mergedCookies, fmt.Errorf("夸克 file/download 响应无效：%v", err)
	}
	if env.Code != 0 {
		return nil, mergedCookies, fmt.Errorf("夸克获取下载直链失败（code=%d）：%s", env.Code, env.Message)
	}
	if len(env.Data) == 0 {
		return nil, mergedCookies, errors.New("夸克 file/download 返回空列表")
	}
	return env.Data, mergedCookies, nil
}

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
