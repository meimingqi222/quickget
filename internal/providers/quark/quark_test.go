package quark

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/meimingqi222/quickget/internal/core"
)

func TestParseShareURLAndDirectRule(t *testing.T) {
	pwdID, pass, dirFID, err := ParseShareURL("https://pan.quark.cn/s/SampleShare01?pwd=xxxx#/list/share")
	if err != nil || pwdID != "SampleShare01" || pass != "xxxx" || dirFID != "" {
		t.Fatalf("got pwdID=%q pass=%q dir=%q err=%v", pwdID, pass, dirFID, err)
	}
	pwdID, pass, dirFID, err = ParseShareURL("https://pan.quark.cn/s/SampleShare02?pwd=abcd#/list/share/dir001-docs/dir002-sub")
	if err != nil || pwdID != "SampleShare02" || pass != "abcd" || dirFID != "dir002" {
		t.Fatalf("nested hash got pwdID=%q pass=%q dir=%q err=%v", pwdID, pass, dirFID, err)
	}
	if IsShareURL("https://example.com/s/SampleShare01") || IsShareURL("https://pan.quark.cn/list") {
		t.Fatal("invalid url accepted")
	}

	p, ok := core.FindProvider("", "https://pan.quark.cn/s/SampleShare01?pwd=xxxx")
	if !ok || p.ID() != "quark" {
		t.Fatalf("FindProvider mismatch: ok=%v p=%v", ok, p)
	}
	ua, _, matched := core.MatchDirectURLRule("https://dl-pc-demo.quark.cn/file/test.bin")
	if !matched || ua != PCClientUA {
		t.Fatalf("MatchDirectURLRule mismatch: matched=%v ua=%q", matched, ua)
	}
}

func TestCookieSelectionMergeAndHostBoundary(t *testing.T) {
	merged := MergeSetCookies("__pus=old_pus; __puus=old_puus; __uid=100", []*http.Cookie{
		{Name: "__puus", Value: "fresh_puus"},
	})
	if !strings.Contains(merged, "__puus=fresh_puus") || strings.Contains(merged, "old_puus") || !strings.Contains(merged, "__pus=old_pus") {
		t.Fatalf("MergeSetCookies mismatch: %q", merged)
	}
	if !HasAuthCookie(merged) || HasAuthCookie("foo=bar") {
		t.Fatal("HasAuthCookie mismatch")
	}
	if !CredentialURL("https://dl-pc.quark.cn/file/1") || !CredentialURL("https://cdn.alibabausercontent.com/x") {
		t.Fatal("expected valid quark cdn host to allow cookies")
	}
	if CredentialURL("https://evilquark.cn/file/1") || CredentialURL("https://quark.cn.evil.example/a") {
		t.Fatal("lookalike host must not receive cookies")
	}
}

func TestParseMemberInfo(t *testing.T) {
	svip := ParseMemberInfo(`{"status":200,"code":0,"data":{"member_type":"SUPER_VIP"}}`)
	if !svip.LoggedIn || svip.Speed != core.SpeedFull || svip.Label != "SVIP" {
		t.Fatalf("svip mismatch: %+v", svip)
	}
	vip := ParseMemberInfo(`{"status":200,"code":0,"data":{"member_type":"VIP"}}`)
	if !vip.LoggedIn || vip.Speed != core.SpeedBoosted {
		t.Fatalf("vip mismatch: %+v", vip)
	}
	normal := ParseMemberInfo(`{"status":200,"code":0,"data":{"member_type":"NORMAL"}}`)
	if !normal.LoggedIn || normal.Speed != core.SpeedThrottled {
		t.Fatalf("normal mismatch: %+v", normal)
	}
}

func TestQuarkEndToEndStreamingFolderDownloadAndCleanup(t *testing.T) {
	var mu sync.Mutex
	var downloadReqUA string
	var dlFetchCookie, dlFetchUA, dlFetchReferer string
	var deletedFids []string
	var saveGroups int

	var apiSrv *httptest.Server
	apiSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/1/clouddrive/share/sharepage/token":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": 200, "code": 0, "message": "ok",
				"data": map[string]any{"stoken": "sample-stoken", "title": "测试资料包"},
			})
		case "/1/clouddrive/share/sharepage/detail":
			pdir := r.URL.Query().Get("pdir_fid")
			if pdir == "0" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status": 200, "code": 0,
					"data": map[string]any{
						"share": map[string]any{"title": "测试资料包"},
						"list": []map[string]any{
							{"fid": "f-root", "file_name": "readme.txt", "pdir_fid": "0", "size": 5, "file_type": 1, "file": true, "dir": false, "share_fid_token": "tok-root"},
							{"fid": "d-sub", "file_name": "subdir", "pdir_fid": "0", "size": 0, "file_type": 0, "file": false, "dir": true},
						},
					},
					"metadata": map[string]any{"_total": 2},
				})
				return
			}
			if pdir == "d-sub" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status": 200, "code": 0,
					"data": map[string]any{
						"list": []map[string]any{
							{"fid": "f-sub", "file_name": "archive.bin", "pdir_fid": "d-sub", "size": 7, "file_type": 1, "file": true, "dir": false, "share_fid_token": "tok-sub"},
						},
					},
					"metadata": map[string]any{"_total": 1},
				})
				return
			}
			http.NotFound(w, r)
		case "/1/clouddrive/file/sort":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": 200, "code": 0,
				"data": map[string]any{
					"list": []map[string]any{
						{"fid": "tmp-dir-01", "file_name": tempDirName, "file_type": 0, "dir": true},
					},
				},
			})
		case "/1/clouddrive/share/sharepage/save":
			var body struct {
				PdirFID string   `json:"pdir_fid"`
				FidList []string `json:"fid_list"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			saveGroups++
			mu.Unlock()
			saved := make([]string, len(body.FidList))
			for i, fid := range body.FidList {
				saved[i] = "saved-" + fid
			}
			// 模拟同步与异步两种返回路径。
			if body.PdirFID == "0" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status": 200, "code": 0,
					"data": map[string]any{
						"task_id":   "task-sync-1",
						"task_sync": true,
						"task_resp": map[string]any{
							"data": map[string]any{
								"status":  2,
								"save_as": map[string]any{"save_as_top_fids": saved},
							},
						},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": 200, "code": 0,
				"data": map[string]any{
					"task_id":   "task-async-2",
					"task_sync": false,
				},
			})
		case "/1/clouddrive/task":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": 200, "code": 0,
				"data": map[string]any{
					"status":  2,
					"save_as": map[string]any{"save_as_top_fids": []string{"saved-f-sub"}},
				},
			})
		case "/1/clouddrive/file/download":
			var body struct {
				Fids []string `json:"fids"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			downloadReqUA = r.UserAgent()
			mu.Unlock()
			// 模拟服务端刷新 __puus 临时鉴权 Cookie。
			http.SetCookie(w, &http.Cookie{Name: "__puus", Value: "refreshed_puus"})
			var entries []map[string]any
			for _, fid := range body.Fids {
				entries = append(entries, map[string]any{
					"fid":          fid,
					"file_name":    fid + ".dat",
					"size":         5,
					"download_url": apiSrv.URL + "/cdn/" + fid,
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": 200, "code": 0,
				"data": entries,
			})
		case "/1/clouddrive/file/delete":
			var body struct {
				Filelist []string `json:"filelist"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			deletedFids = append(deletedFids, body.Filelist...)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"status": 200, "code": 0})
		case "/cdn/saved-f-root":
			mu.Lock()
			dlFetchCookie = r.Header.Get("Cookie")
			dlFetchUA = r.UserAgent()
			dlFetchReferer = r.Header.Get("Referer")
			mu.Unlock()
			_, _ = w.Write([]byte("hello"))
		case "/cdn/saved-f-sub":
			_, _ = w.Write([]byte("archive"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiSrv.Close()

	origH, origPC, origMember := driveHBase, drivePCBase, driveMemberBase
	driveHBase, drivePCBase, driveMemberBase = apiSrv.URL, apiSrv.URL, apiSrv.URL
	defer func() {
		driveHBase, drivePCBase, driveMemberBase = origH, origPC, origMember
	}()

	outRoot := t.TempDir()
	manifestPath := filepath.Join(t.TempDir(), "manifests", "quark-task.json")
	task := &core.Task{
		ID:          "quark-task",
		URL:         "https://pan.quark.cn/s/SampleShare99?pwd=xxxx",
		Filename:    "测试资料包",
		SaveDir:     outRoot,
		OutputDir:   filepath.Join(outRoot, "测试资料包"),
		Protocol:    core.ProtocolNetdisk,
		Connections: 2,
		Cookies:     "__pus=sample_pus; __puus=old_puus",
		Netdisk: &core.NetdiskTaskMeta{
			Provider:     "quark",
			ShareURL:     "https://pan.quark.cn/s/SampleShare99?pwd=xxxx",
			ManifestPath: manifestPath,
			Scanning:     true,
		},
	}

	outcome := core.DownloadNetdiskBatch(task, "DefaultUA/1.0", core.NewLiveProgress(0, 0), core.NewControl(), core.NewLiveMeta(), core.NewDownloadLimiter(0), "")
	if outcome.Kind != core.OutcomeCompleted {
		t.Fatalf("DownloadNetdiskBatch outcome = %+v, want Completed", outcome)
	}

	// 验证嵌套目录文件均已完整落盘。
	b1, err := os.ReadFile(filepath.Join(task.OutputDir, "readme.txt"))
	if err != nil || string(b1) != "hello" {
		t.Fatalf("readme.txt mismatch: %q %v", string(b1), err)
	}
	b2, err := os.ReadFile(filepath.Join(task.OutputDir, "subdir", "archive.bin"))
	if err != nil || string(b2) != "archive" {
		t.Fatalf("subdir/archive.bin mismatch: %q %v", string(b2), err)
	}

	// 验证 file/download 与真实直链拉取均携带 PC 客户端 UA、Referer 与刷新后的 __puus。
	mu.Lock()
	uaSnap := downloadReqUA
	fetchCookie := dlFetchCookie
	fetchUA := dlFetchUA
	fetchRef := dlFetchReferer
	groups := saveGroups
	mu.Unlock()
	if uaSnap != PCClientUA || fetchUA != PCClientUA || fetchRef != Referer {
		t.Fatalf("headers mismatch: apiUA=%q fetchUA=%q ref=%q", uaSnap, fetchUA, fetchRef)
	}
	if !strings.Contains(fetchCookie, "__puus=refreshed_puus") {
		t.Fatalf("refreshed __puus cookie not forwarded to CDN download: %q", fetchCookie)
	}
	if groups < 2 {
		t.Fatalf("expected separate save groups per pdir_fid, got %d", groups)
	}

	// 验证 Manifest 保存了 stoken 与完整清单。
	saved, err := core.LoadNetdiskManifest(manifestPath)
	if err != nil || saved.Incomplete || len(saved.Items) != 2 || saved.Meta["stoken"] != "sample-stoken" {
		t.Fatalf("manifest mismatch: %+v err=%v", saved, err)
	}

	// 验证清理接口可正常工作。
	if err := DeleteFiles(t.Context(), "__pus=sample_pus", []string{"saved-f-root", "saved-f-sub"}); err != nil {
		t.Fatalf("DeleteFiles failed: %v", err)
	}
	mu.Lock()
	delCount := len(deletedFids)
	mu.Unlock()
	if delCount < 2 {
		t.Fatalf("expected deleted fids >= 2, got %d", delCount)
	}
}
