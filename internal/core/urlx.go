package core

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unicode"
	"unicode/utf8"
)

type Protocol uint8

const (
	ProtocolHTTP Protocol = iota
	ProtocolFTP
	ProtocolHLS
	ProtocolMagnet
	ProtocolUnknown
)

// 与 Rust 版 tasks.json 的枚举名保持一致。
var protocolNames = [...]string{"Http", "Ftp", "Hls", "Magnet", "Unknown"}

func (p Protocol) MarshalJSON() ([]byte, error) {
	if int(p) >= len(protocolNames) {
		p = ProtocolUnknown
	}
	return json.Marshal(protocolNames[p])
}

func (p *Protocol) UnmarshalJSON(b []byte) error {
	var name string
	if err := json.Unmarshal(b, &name); err != nil {
		return err
	}
	for i, n := range protocolNames {
		if n == name {
			*p = Protocol(i)
			return nil
		}
	}
	return fmt.Errorf("未知协议：%s", name)
}

func (p Protocol) Label() string {
	switch p {
	case ProtocolHTTP:
		return "HTTP"
	case ProtocolFTP:
		return "FTP"
	case ProtocolHLS:
		return "HLS"
	case ProtocolMagnet:
		return "BT"
	default:
		return "?"
	}
}

// ExtractURLs 从用户粘贴的原始文本抽出一条或多条链接。
func ExtractURLs(raw string) []string {
	var out []string
	for _, line := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		t := strings.TrimSpace(line)
		if t == "" {
			continue
		}
		if u, ok := NormalizeURL(t); ok {
			out = append(out, u)
		}
	}
	if len(out) == 0 {
		if u, ok := NormalizeURL(strings.TrimSpace(raw)); ok {
			out = append(out, u)
		}
	}
	return out
}

// NormalizeURL 补全协议、去掉包裹引号与空白。磁力链接原样返回。
func NormalizeURL(raw string) (string, bool) {
	s := strings.Trim(strings.TrimSpace(raw), "\"'<>`")
	if s == "" {
		return "", false
	}
	lower := strings.ToLower(s)
	switch {
	case strings.HasPrefix(lower, "magnet:"), strings.HasPrefix(lower, "file://"), looksLikeTorrentPath(s):
		return s, true
	case strings.HasPrefix(lower, "http://"), strings.HasPrefix(lower, "https://"),
		strings.HasPrefix(lower, "ftp://"), strings.HasPrefix(lower, "ftps://"):
		return s, true
	case looksLikeHostPath(s):
		// 看起来像域名或 IP 的，默认补 https。
		return "https://" + s, true
	}
	return "", false
}

func beforeQuery(s string) string {
	if i := strings.IndexAny(s, "?#"); i >= 0 {
		return s[:i]
	}
	return s
}

func looksLikeTorrentPath(s string) bool {
	path := beforeQuery(s)
	lower := strings.ReplaceAll(strings.ToLower(path), `\`, "/")
	if !strings.HasSuffix(lower, ".torrent") {
		return false
	}
	if strings.ContainsAny(path, `/\`) || (runtime.GOOS == "windows" && len(path) >= 3 && path[1] == ':') {
		return true
	}
	info, err := os.Stat(s)
	return err == nil && info.Mode().IsRegular()
}

func looksLikeHostPath(s string) bool {
	host, _, _ := strings.Cut(s, "/")
	if strings.ContainsAny(host, " \t") {
		return false
	}
	return strings.ContainsAny(host, ".:")
}

func DetectProtocol(u string) Protocol {
	lower := strings.ToLower(u)
	switch {
	case strings.HasPrefix(lower, "magnet:"):
		return ProtocolMagnet
	case strings.HasPrefix(lower, "ftp://"), strings.HasPrefix(lower, "ftps://"):
		return ProtocolFTP
	case strings.Contains(lower, ".m3u8"), strings.Contains(lower, "m3u8?"), strings.Contains(lower, "/m3u8"):
		return ProtocolHLS
	case LooksLikeTorrent(u):
		return ProtocolMagnet
	case strings.HasPrefix(lower, "http://"), strings.HasPrefix(lower, "https://"):
		return ProtocolHTTP
	}
	return ProtocolUnknown
}

func LooksLikeTorrent(u string) bool {
	lower := strings.ToLower(u)
	if strings.HasPrefix(lower, "magnet:") {
		return false
	}
	if strings.HasPrefix(lower, "file://") {
		return looksLikeTorrentPath(lower)
	}
	return strings.HasSuffix(strings.ReplaceAll(beforeQuery(lower), `\`, "/"), ".torrent")
}

// FilenameFromURL 从 URL 路径抽出文件名，百分号解码，清洗非法字符。
func FilenameFromURL(raw string) string {
	path := raw
	if u, err := url.Parse(raw); err == nil && u.Scheme != "" {
		path = u.EscapedPath()
	}
	segs := strings.Split(strings.ReplaceAll(path, `\`, "/"), "/")
	last := "download"
	for i := len(segs) - 1; i >= 0; i-- {
		if segs[i] != "" {
			last = segs[i]
			break
		}
	}
	clean := SanitizeFilename(percentDecodeLossy(last))
	if clean == "" || clean == "download" {
		return "download.bin"
	}
	return clean
}

// FilenameFromMagnet 是磁力链接还没拿到元数据时的标题：有 dn 就用，否则先叫 BT。
func FilenameFromMagnet(u string) string {
	if dn, ok := magnetDisplayName(u); ok {
		return dn
	}
	return "BT"
}

// IsBtPlaceholder 判断标题是否还是占位名，没换成种子真名。
func IsBtPlaceholder(name string) bool {
	t := strings.TrimSpace(name)
	if strings.EqualFold(t, "bt") || strings.EqualFold(t, "torrent") {
		return true
	}
	rest, ok := strings.CutPrefix(strings.ToLower(t), "magnet-")
	if !ok || rest == "" {
		return false
	}
	for _, c := range rest {
		if !(c == ' ' || (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func magnetDisplayName(raw string) (string, bool) {
	if u, err := url.Parse(raw); err == nil {
		for k, vs := range u.Query() {
			if !strings.EqualFold(k, "dn") {
				continue
			}
			for _, v := range vs {
				if s := SanitizeFilename(v); s != "" && !IsBtPlaceholder(s) {
					return s, true
				}
			}
		}
	}
	if dn, ok := magnetQuery(raw, "dn"); ok {
		s := SanitizeFilename(percentDecodeLossy(strings.ReplaceAll(dn, "+", " ")))
		if s != "" && !IsBtPlaceholder(s) {
			return s, true
		}
	}
	return "", false
}

// FilenameFromSource 按协议挑一个还没拿到远端元数据时能用的文件名。
func FilenameFromSource(u string) string {
	if strings.HasPrefix(strings.ToLower(u), "magnet:") {
		return FilenameFromMagnet(u)
	}
	if LooksLikeTorrent(u) {
		name := FilenameFromURL(u)
		if stripped, ok := strings.CutSuffix(name, ".torrent"); ok {
			name = stripped
		} else if stripped, ok := strings.CutSuffix(name, ".TORRENT"); ok {
			name = stripped
		}
		if s := SanitizeFilename(name); s != "" {
			return s
		}
		return "torrent"
	}
	return FilenameFromURL(u)
}

func magnetQuery(u, key string) (string, bool) {
	_, q, ok := strings.Cut(u, "?")
	if !ok {
		return "", false
	}
	for _, part := range strings.Split(q, "&") {
		k, v, _ := strings.Cut(part, "=")
		if strings.EqualFold(k, key) && v != "" {
			return v, true
		}
	}
	return "", false
}

// FilenameFromDisposition 解析 Content-Disposition: attachment; filename="x"; filename*=UTF-8”x。
func FilenameFromDisposition(header string) (string, bool) {
	// filename* 优先（RFC 5987）。
	if star, ok := findParam(header, "filename*"); ok {
		v := strings.Trim(star, `"`)
		decoded := v
		if rest, ok := strings.CutPrefix(v, "UTF-8''"); ok {
			decoded = percentDecodeLossy(rest)
		} else if rest, ok := strings.CutPrefix(v, "utf-8''"); ok {
			decoded = percentDecodeLossy(rest)
		}
		if s := SanitizeFilename(decoded); s != "" {
			return s, true
		}
	}
	if plain, ok := findParam(header, "filename"); ok {
		if s := SanitizeFilename(strings.Trim(strings.Trim(plain, `"`), "'")); s != "" {
			return s, true
		}
	}
	return "", false
}

func findParam(header, name string) (string, bool) {
	key := name + "="
	idx := strings.Index(strings.ToLower(header), key)
	if idx < 0 {
		return "", false
	}
	rest := header[idx+len(key):]
	if end := strings.IndexByte(rest, ';'); end >= 0 {
		rest = rest[:end]
	}
	return strings.TrimSpace(rest), true
}

func SanitizeFilename(name string) string {
	var b strings.Builder
	for _, c := range name {
		switch {
		case strings.ContainsRune("/\\\x00\n\r:*?\"<>|", c), unicode.IsControl(c):
			b.WriteRune('_')
		default:
			b.WriteRune(c)
		}
	}
	s := strings.Trim(strings.TrimSpace(b.String()), ".")
	if utf8.RuneCountInString(s) > 180 {
		s = string([]rune(s)[:180])
	}
	return s
}

// SanitizeRelativePath 清洗网盘目录层级里的每一级，拒绝 `..` / 绝对路径逃出保存目录。
func SanitizeRelativePath(path string) string {
	var parts []string
	for _, part := range strings.Split(strings.ReplaceAll(path, `\`, "/"), "/") {
		clean := SanitizeFilename(part)
		if clean == "" {
			continue
		}
		if clean == ".." {
			clean = "_"
		}
		parts = append(parts, clean)
	}
	return strings.Join(parts, "/")
}

// URLIdentity 去掉 query / fragment，用来判断是不是同一个资源。
// 地理空间数据云的 sid 每次都会变，比完整 URL 才能去重；磁力链接用 infohash（xt）去重。
func URLIdentity(raw string) string {
	if strings.HasPrefix(strings.ToLower(raw), "magnet:") {
		if xt, ok := magnetQuery(raw, "xt"); ok {
			return "magnet:" + strings.ToLower(xt)
		}
		return strings.ToLower(raw)
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" {
		return beforeQuery(raw)
	}
	path := u.EscapedPath()
	if path == "" && u.Host != "" {
		path = "/"
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Hostname()) + path
}

// UniquePath：目标目录里已有同名文件时，变成 `name (1).ext`。
func UniquePath(dir, filename string) (string, string) {
	return UniquePathReserved(dir, filename, nil)
}

// PathReservationKey 是 UniquePathReserved 占位表使用的规范化目标路径键。
func PathReservationKey(dir, filename string) string {
	key := filepath.Clean(filepath.Join(dir, filename))
	if runtime.GOOS == "windows" {
		key = strings.ToLower(key)
	}
	return key
}

// UniquePathReserved 在 UniquePath 基础上额外避开 reserved 里的目标路径，
// 并在选中后立即占位。批量添加网盘文件时成品还没落盘，只靠文件系统会让同批重名。
func UniquePathReserved(dir, filename string, reserved map[string]bool) (string, string) {
	reserve := func(name string) {
		if reserved == nil {
			return
		}
		// 成品和对应的 .part 临时文件都不能撞同批另一个成品路径。
		reserved[PathReservationKey(dir, name)] = true
		reserved[PathReservationKey(dir, name+".part")] = true
	}
	available := func(name, dest string) bool {
		if exists(dest) || exists(dest+".part") || !parentDirsAvailable(dest) {
			return false
		}
		if reserved == nil {
			return true
		}
		return !reserved[PathReservationKey(dir, name)] && !reserved[PathReservationKey(dir, name+".part")]
	}
	dest := filepath.Join(dir, filename)
	if available(filename, dest) {
		reserve(filename)
		return filename, dest
	}
	stem, ext := splitName(filename)
	parentBlocked := !parentDirsAvailable(dest)
	for i := 1; i < 10_000; i++ {
		var candidate string
		if parentBlocked {
			candidate = suffixFirstPathComponent(filename, i)
		} else {
			candidate = fmt.Sprintf("%s (%d)", stem, i)
			if ext != "" {
				candidate += "." + ext
			}
		}
		p := filepath.Join(dir, candidate)
		if available(candidate, p) {
			reserve(candidate)
			return candidate, p
		}
	}
	return filename, dest
}

// parentDirsAvailable 找到第一个已存在的父路径；它是文件时，MkdirAll 会失败。
func parentDirsAvailable(dest string) bool {
	dir := filepath.Dir(dest)
	for {
		info, err := os.Stat(dir)
		if err == nil {
			return info.IsDir()
		}
		if !os.IsNotExist(err) {
			return false
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return true
		}
		dir = parent
	}
}

// suffixFirstPathComponent 处理“分享文件夹名被本地文件占用”的冲突：
// dir/file.zip 要改成 dir (1)/file.zip，而不是仍在 dir/ 下给叶子改名。
func suffixFirstPathComponent(path string, index int) string {
	if slash := strings.IndexByte(path, '/'); slash >= 0 {
		return fmt.Sprintf("%s (%d)%s", path[:slash], index, path[slash:])
	}
	return fmt.Sprintf("%s (%d)", path, index)
}

func splitName(filename string) (string, string) {
	i := strings.LastIndexByte(filename, '.')
	if i > 0 && i < len(filename)-1 && isFileExtension(filename[i+1:]) {
		return filename[:i], filename[i+1:]
	}
	return filename, ""
}

// isFileExtension 把纯数字后缀当成版本号（`Ubuntu 24.04`），不当成扩展名。
func isFileExtension(ext string) bool {
	if n := utf8.RuneCountInString(ext); n == 0 || n > 8 {
		return false
	}
	hasLetter := false
	for _, c := range ext {
		switch {
		case (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z'):
			hasLetter = true
		case c >= '0' && c <= '9':
		default:
			return false
		}
	}
	return hasLetter
}

// percentDecodeLossy 与 Rust percent_decode_str(..).decode_utf8_lossy() 一致：
// 非法转义原样保留，非法 UTF-8 替换成 U+FFFD。
func percentDecodeLossy(s string) string {
	buf := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) && isHex(s[i+1]) && isHex(s[i+2]) {
			buf = append(buf, unhex(s[i+1])<<4|unhex(s[i+2]))
			i += 2
			continue
		}
		buf = append(buf, s[i])
	}
	return strings.ToValidUTF8(string(buf), "�")
}

func isHex(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func unhex(c byte) byte {
	switch {
	case c >= '0' && c <= '9':
		return c - '0'
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10
	default:
		return c - 'A' + 10
	}
}

// fileStem 与 Rust Path::file_stem 一致：只去掉最后一个扩展名，点开头的隐藏名整段保留。
func fileStem(p string) string {
	base := filepath.Base(p)
	if i := strings.LastIndexByte(base, '.'); i > 0 {
		return base[:i]
	}
	return base
}
