package pan115

import (
	"testing"

	"github.com/meimingqi222/quickget/internal/core"
)

func TestParseShareLink(t *testing.T) {
	cases := []struct {
		raw         string
		code        string
		receiveCode string
		wantErr     bool
	}{
		{"https://115.com/s/swabcd12345?password=abcd", "swabcd12345", "abcd", false},
		{"https://115cdn.com/s/swabcd12345?password=abcd", "swabcd12345", "abcd", false},
		{"https://115.com/s/abc123", "abc123", "", false},
		{"https://115.com/s/abc123?pwd=zz", "abc123", "zz", false},
		{"https://www.115.com/s/ABCdef123", "ABCdef123", "", false},
		{"https://115.com/s/", "", "", true},
		{"https://115.com/s/abc-INVALID!", "", "", true},
		{"https://example.com/s/abc123", "", "", true},
		{"https://115.com/?cid=0", "", "", true}, // 个人网盘链接不是分享链接
	}
	for _, c := range cases {
		code, pwd, err := ParseShareLink(c.raw)
		if c.wantErr {
			if err == nil {
				t.Errorf("ParseShareLink(%q) 应报错", c.raw)
			}
			continue
		}
		if err != nil || code != c.code || pwd != c.receiveCode {
			t.Errorf("ParseShareLink(%q) = %q,%q,%v", c.raw, code, pwd, err)
		}
	}
}

func TestParseDriveURL(t *testing.T) {
	cases := []struct {
		raw     string
		cid     string
		wantErr bool
	}{
		{"https://115.com/?cid=0&offset=0&mode=wangpan", "0", false},
		{"https://115.com/?cid=123456789012345678", "123456789012345678", false},
		{"https://115.com/storage/allfiles?cid=123", "123", false},
		{"https://115.com/storage/allfiles", "0", false},
		{"https://www.115.com/?cid=42", "42", false},
		// 负面：无 cid 的落地页不匹配。
		{"https://115.com/", "", true},
		{"https://115.com/about", "", true},
		// 分享链接不属于个人网盘模式。
		{"https://115.com/s/swabcd12345", "", true},
		{"https://115cdn.com/?cid=1", "", true},
		{"https://115.com/?cid=abc", "", true},
	}
	for _, c := range cases {
		cid, err := ParseDriveURL(c.raw)
		if c.wantErr {
			if err == nil {
				t.Errorf("ParseDriveURL(%q) 应报错", c.raw)
			}
			continue
		}
		if err != nil || cid != c.cid {
			t.Errorf("ParseDriveURL(%q) = %q,%v", c.raw, cid, err)
		}
	}
}

func TestMatches(t *testing.T) {
	p := Pan115{}
	yes := []string{
		"https://115.com/s/swabcd12345?password=abcd",
		"https://115cdn.com/s/swabcd12345",
		"https://115.com/?cid=0&offset=0&mode=wangpan",
		"https://115.com/storage/allfiles?cid=123",
	}
	no := []string{
		"https://115.com/",
		"https://pan.quark.cn/s/abc",
		"https://cdnnode1.115cdn.net/token/file.zip",
	}
	for _, u := range yes {
		if !p.Matches(u) {
			t.Errorf("Matches(%q) 应为 true", u)
		}
	}
	for _, u := range no {
		if p.Matches(u) {
			t.Errorf("Matches(%q) 应为 false", u)
		}
	}
}

func TestDirectURLAndCredential(t *testing.T) {
	if !IsDirectDownloadURL("https://cdnnode1.115cdn.net/t/file.zip?u=1") {
		t.Error("cdnnode1.115cdn.net 应识别为直链")
	}
	if IsDirectDownloadURL("https://115.com/s/abc") {
		t.Error("115.com 页面不应识别为 CDN 直链")
	}
	if !CredentialURL("https://cdnnode1.115cdn.net/x") || !CredentialURL("https://dl.115cdn.net/x") {
		t.Error("115cdn.net 应允许携带 Cookie")
	}
	if CredentialURL("https://evil-115cdn.net.evil.com/x") || CredentialURL("https://evil.com/x") {
		t.Error("无关域名不允许携带 Cookie")
	}
	ua, part, ok := core.MatchDirectURLRule("https://cdnnode1.115cdn.net/t/f.zip")
	if !ok || ua != BrowserUA || part != 0 {
		t.Errorf("DirectURLRule = %q,%d,%v", ua, part, ok)
	}
	if _, _, ok := core.MatchDirectURLRule("https://example.com/a.zip"); ok {
		t.Error("无关域名不应命中 pan115 直链规则")
	}
}

func TestHasAuthCookie(t *testing.T) {
	if !HasAuthCookie("UID=1; CID=2; SEID=3; KID=4") {
		t.Error("UID+CID+SEID 三件套应视为已登录")
	}
	if HasAuthCookie("UID=1; CID=2") {
		t.Error("缺 SEID 不应视为已登录")
	}
	if HasAuthCookie("") {
		t.Error("空 Cookie 不应视为已登录")
	}
}

func TestParseVIPInfo(t *testing.T) {
	free := ParseVIPInfo(`{"state":true,"data":{"user_limit":{"level":"0","level_name":"原石会员"}}}`)
	if !free.LoggedIn || free.Speed != core.SpeedThrottled || free.Label != "原石会员" {
		t.Errorf("免费档解析错误：%+v", free)
	}
	vip := ParseVIPInfo(`{"state":true,"data":{"user_limit":{"level":"2","level_name":"年费VIP"}}}`)
	if !vip.LoggedIn || vip.Speed != core.SpeedFull || vip.Label != "年费VIP" {
		t.Errorf("VIP 档解析错误：%+v", vip)
	}
	unknown := ParseVIPInfo(`{"state":false}`)
	if unknown.Speed != core.SpeedUnknown {
		t.Errorf("异常响应应为 SpeedUnknown：%+v", unknown)
	}
	bad := ParseVIPInfo(`not json`)
	if bad.Speed != core.SpeedUnknown {
		t.Errorf("非 JSON 应为 SpeedUnknown：%+v", bad)
	}
}

func TestSelectCookies(t *testing.T) {
	got := SelectCookies("UID=1; CID=2; ; bad; UID=3")
	if got != "UID=3; CID=2" {
		t.Errorf("SelectCookies 去重/清洗错误：%q", got)
	}
}

func TestProviderRegistration(t *testing.T) {
	p, ok := core.FindProvider("", "https://115.com/s/swabcd12345")
	if !ok || p.ID() != "115" || p.DisplayName() != "115网盘" {
		t.Fatalf("FindProvider = %v,%v", p, ok)
	}
	if _, ok := core.FindProvider("", "https://115.com/storage/allfiles?cid=9"); !ok {
		t.Fatal("个人网盘链接未被认领")
	}
	var _ core.ShareStreamProvider = Pan115{}
}
