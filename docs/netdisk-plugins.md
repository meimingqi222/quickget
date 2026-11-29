# 网盘插件扩展指南

QuickGet 桌面端与 `quickgetd` 守护进程共享同一套网盘插件抽象层（`internal/core/providers.go`），支持两种扩展方式：

1. **编译期 Go 插件**：直接实现 Go 接口并通过 `core.RegisterProvider(...)` 注册，零进程开销、单二进制分发；
2. **运行时外部进程插件（热插拔）**：把 `plugin.json` 和任意语言编写的可执行程序/脚本放进插件目录即可自动加载，**无需重新编译主程序**，跨 Windows / macOS / Linux。

两种方式都会自动获得：
- 单文件直链高速多线程分片下载；
- 多文件/海量嵌套文件夹聚合任务、侧车 Manifest 持久化、断点续传与单文件失败隔离；
- 滑动窗口按需换链（防直链过期）与“边扫边下”流式调度（若实现流式能力）；
- `quickgetd` 通用 HTTP API（`/v1/netdisk/providers`、`scan`、`list`、`resolve`、`cleanup`）。

---

## 一、接口分级（按需实现）

| 级别 | 接口 | 适用场景 |
| :--- | :--- | :--- |
| **基础必填** | `ShareProvider` | 单文件或中小分享，只需实现 `Matches` + `Resolve` 即可接入全部下载与聚合能力。 |
| **批量解耦** | `ShareBatchProvider` | 海量文件，将「枚举目录树」与「按需分批换直链」解耦，避免直链过期。 |
| **流式边扫边下** | `ShareStreamProvider` | 超大嵌套目录，实现 `ProbeRoot`（<1s 探测）+ `StreamEnumerate`（分批回调）+ `PrepareSession`（续传免重扫）。 |
| **下载策略（可选）** | `ShareDownloadPolicy` | 按直链域名控制 UA、分片大小、Referer 及允许发送的 Cookie 子集。 |
| **转存清理（可选）** | `ShareTransferCleaner` | 若采用“先转存再下载”方案，下载完毕后自动清理网盘临时副本。 |

---

## 二、方式 A：编写编译期 Go 插件（独立隔离包）

内置网盘插件统一放在 `internal/providers/<网盘名>/` 独立包下（可参考首个隔离插件 [internal/providers/baidu](../internal/providers/baidu/)），通过 `init()` 自动注册，并在 [internal/providers/all/all.go](../internal/providers/all/all.go) 增加一行 blank import 即可在桌面端与 `quickgetd` 同时生效，无需修改 `internal/core`、UI 或守护进程：

```go
package quark

import "github.com/meimingqi222/quickget/internal/core"

func init() {
	core.RegisterProvider(Quark{})
	// 可选：若直链 CDN 需要专用 UA 或分片上限，也可注册直链规则：
	// core.RegisterDirectURLRule("quark", func(u string) (string, uint64, bool) { ... })
}

type Quark struct{}

func (Quark) ID() string          { return "quark" }
func (Quark) DisplayName() string { return "夸克网盘" }
func (Quark) Matches(u string) bool {
	return strings.HasPrefix(u, "https://pan.quark.cn/s/")
}
func (Quark) DownloadUA() string  { return core.DefaultUA() }
func (Quark) MaxPartSize() uint64 { return 0 }
func (Quark) CheckLogin(cookies, ua string) (core.AccountInfo, error) {
	return core.AccountInfo{}, nil
}
func (Quark) Resolve(req core.NetdiskRequest, cookies, ua string) ([]core.ResolvedFile, error) {
	// 返回解析后的直链列表（可含 RelPath、FsID、NeedsCookies、ExpiresAt）
	return nil, nil
}
```

然后在 `internal/providers/all/all.go` 追加一行：
```go
_ "github.com/meimingqi222/quickget/internal/providers/quark"
```

如需大文件夹「边扫边下」，再按需补充 `core.ShareStreamProvider` / `core.ShareDownloadPolicy` / `core.ShareTransferCleaner` 方法即可（会话私有数据放 `core.ShareEnumResult.State` 中，不污染内核结构体）。

---

## 三、方式 B：编写运行时外部进程插件（零编译热插拔）

### 1. 目录位置
- 默认目录：`<AppDir>/plugins/<插件名>/plugin.json`（或根目录 `*.plugin.json`）；
- 自定义目录：设置环境变量 `QUICKGET_PLUGINS_DIR=/path/to/plugins`。

QuickGet 桌面端与 `quickgetd` 启动时会自动扫描加载，可通过 `GET /v1/netdisk/providers` 查看已生效插件。

### 2. `plugin.json` 清单格式

```json
{
  "id": "example-pan",
  "display_name": "示例网盘",
  "url_patterns": [
    "https://pan.example.com/s/*"
  ],
  "command": ["python3", "./provider.py"],
  "download_ua": "Mozilla/5.0 ...",
  "max_part_size": 0,
  "cookie_domains": [".example.com"],
  "capabilities": ["check_login", "stream", "cleanup"],
  "timeout_secs": 60
}
```

字段说明：
- `command`：首项若为相对路径（含 `/` 或 `\`），会按 `plugin.json` 所在目录解析；
- `cookie_domains`：仅当直链域名匹配该白名单后缀且文件标记 `needs_cookies: true` 时才附带 Cookie；
- `capabilities`：按插件实际实现声明，可选值 `"check_login"`、`"batch"`、`"stream"`、`"cleanup"`；留空表示仅实现最基础的 `"resolve"`。

### 3. JSON over stdio 通信协议

主程序启动 `command` 后，向 `stdin` 写入 **1 行 JSON** 并关闭 `stdin`，从 `stdout` 读取响应。

#### 动作 1：`resolve`（基础必填）
请求：
```json
{"action":"resolve","request":{"provider":"example-pan","share_url":"https://pan.example.com/s/abc","fids":[],"dir":""},"cookies":"...","ua":"..."}
```
响应（1 行 JSON）：
```json
{"ok":true,"files":[{"fs_id":"101","filename":"guide.pdf","rel_path":"docs/guide.pdf","size":1048576,"dlink":"https://dl.example.com/101","needs_cookies":true,"expires_at":1760000000}]}
```

#### 动作 2：`probe` / `enumerate` / `prepare` / `resolve_batch`（声明 `"stream"` 能力时）
- `probe`（<1s 轻量顶层探测）：
  - 响应：`{"ok":true,"root_name":"资料包","single_file":false,"meta":{"stoken":"..."},"items":[...]}`
  - 若顶层只有单个普通文件，可返回 `"single_file":true` 并填好 `items`（1 项），主程序将走单文件快路径。
- `enumerate`（**NDJSON 流式多行输出**，支持边扫边下）：
  ```json
  {"type":"batch","files":[{"fs_id":"101","name":"a.pdf","rel_path":"a.pdf","size":1024,"dlink":"可选直链"}]}
  {"type":"progress","dirs_scanned":5,"files_found":120,"total_bytes":10485760}
  {"type":"done","root_name":"资料包","total_size":10485760}
  ```
- `prepare`（续传时跳过目录重扫，重建会话）：
  - 请求附带 `"meta":{...}`，响应 `{"ok":true,"meta":{...}}`。
- `resolve_batch`（按滑动窗口批量换取新鲜直链）：
  - 请求附带 `"session":{...}` 与 `"items":[...]`，响应 `{"ok":true,"files":[...]}`。

#### 动作 3：`check_login`（可选）与 `cleanup`（可选）
- `check_login` 响应：`{"ok":true,"logged_in":true,"speed":"full","label":"VIP"}`（`speed` 取值 `unknown`/`throttled`/`boosted`/`full`）。
- `cleanup` 请求附带 `"paths":[...]`，响应 `{"ok":true}`。

---

## 四、浏览器扩展同步接入（可选）

如果希望在浏览器分享页也显示“QuickGet 下载”浮动按钮：
1. 在 `extension/manifest.json` 的 `content_scripts[0].matches` 中添加对应网盘分享页匹配模式；
2. 在 `extension/background.js` 的 `NETDISK_SITES` 数组中增加一条 `{ id, hosts, cookieDomain }` 配置即可。
