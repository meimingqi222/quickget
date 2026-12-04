const {
  isRestoredDownload,
  looksLikeHistoryReplay,
  shouldIntercept,
  readBaiduShareSession
} = require("./background.js");
const { readFileSync } = require("node:fs");
const { runInNewContext } = require("node:vm");

function assert(cond, msg) {
  if (!cond) {
    throw new Error(msg);
  }
}

const now = Date.parse("2026-08-25T17:29:42Z");
const workerStart = now;

assert(
  isRestoredDownload(
    { state: "in_progress", startTime: new Date(now - 60_000).toISOString(), bytesReceived: 0 },
    now,
    workerStart
  ),
  "minute-old startTime is restored"
);

assert(
  isRestoredDownload(
    { state: "in_progress", startTime: new Date(now).toISOString(), bytesReceived: 12_000 },
    now,
    workerStart
  ),
  "already received bytes is restored"
);

assert(
  !isRestoredDownload(
    { state: "in_progress", startTime: new Date(now).toISOString(), bytesReceived: 0 },
    now,
    workerStart
  ),
  "fresh click is not restored"
);

assert(
  looksLikeHistoryReplay([
    { host: "github.com", ref: "github.com" },
    { host: "dl.google.com", ref: "google.com" },
    { host: "pan.baidu.com", ref: "pan.baidu.com" },
    { host: "jetbrains.com", ref: "jetbrains.com" },
    { host: "takeout.google.com", ref: "" },
    { host: "quark.cn", ref: "quark.cn" }
  ]),
  "mixed hosts in 2s is history replay"
);

assert(
  !looksLikeHistoryReplay(
    Array.from({ length: 8 }, () => ({ host: "takeout.google.com", ref: "takeout.google.com" }))
  ),
  "same-site takeout burst is not replay"
);

assert(!shouldIntercept({ url: "https://a.com/app.wasm" }), "wasm skipped");
assert(!shouldIntercept({ url: "https://a.com/index.vue" }), "vue skipped");
assert(shouldIntercept({ url: "https://a.com/app.dmg" }), "dmg kept");

async function testBaiduShareSession() {
  global.location = new URL("https://pan.baidu.com/s/1sample#list/path=%2F");
  const sign = "a".repeat(40);
  const timestamp = Math.floor(Date.now() / 1000);
  global.window = { __DISK_SHARE_V2_LOCALS__: { sign, timestamp, jsToken: "page-token" } };
  global.fetch = async () => { throw new Error("unexpected signature request"); };
  const pageSession = await readBaiduShareSession(location.href);
  assert(pageSession.signature.sign === sign && pageSession.jsToken === "page-token", "reuses the current page signature");

  window.__DISK_SHARE_V2_LOCALS__.timestamp -= 300;
  global.document = { cookie: "BAIDUID=example%3A1" };
  let request;
  global.fetch = async (url, options) => {
    request = { url, options };
    return { ok: true, json: async () => ({ errno: 0, result: { sign, timestamp } }) };
  };
  const refreshed = await readBaiduShareSession(location.href);
  assert(request.url.pathname === "/share/tplconfig", "refreshes a stale signature");
  assert(request.url.searchParams.get("surl") === "1sample", "keeps the full share ID");
  assert(request.url.searchParams.get("logid") === btoa("example:1"), "uses the page cookie for logid");
  assert(request.options.credentials === "include", "uses the signed-in browser session");
  assert(refreshed.signature.timestamp === String(timestamp), "reads signature fields from result");

  global.fetch = async () => ({ ok: true, json: async () => { throw new SyntaxError("HTML"); } });
  const htmlResponse = await readBaiduShareSession(location.href);
  assert(!htmlResponse.signature && htmlResponse.jsToken === "page-token", "keeps the token when the endpoint returns HTML");
}

async function testBaiduMessageListener() {
  const shareUrl = "https://pan.baidu.com/s/1sample";
  const signature = { sign: "a".repeat(40), timestamp: "1700000000" };
  let onMessage, target, payload;
  const event = { addListener() {} };
  runInNewContext(readFileSync(require.resolve("./background.js"), "utf8"), {
    URL,
    navigator: { userAgent: "test browser" },
    fetch: async (_url, options) => {
      payload = JSON.parse(options.body);
      return { ok: true, json: async () => ({ ok: true }) };
    },
    chrome: {
      runtime: { onInstalled: event, onMessage: { addListener(listener) { onMessage = listener; } } },
      contextMenus: { onClicked: event },
      downloads: { onCreated: event, search: async () => [] },
      cookies: { getAll: async () => [] },
      scripting: {
        executeScript: async (options) => {
          target = options.target;
          return [{ result: { signature } }];
        }
      }
    }
  });
  const response = await new Promise((resolve) => {
    const keepOpen = onMessage(
      { type: "quickget-netdisk", shareUrl },
      { origin: "https://pan.baidu.com", tab: { id: 42 }, frameId: 3 },
      resolve
    );
    assert(keepOpen === true, "keeps the response channel open");
  });
  assert(response.ok, "submits the share successfully");
  assert(target.tabId === 42 && target.frameIds[0] === 3, "reads the signature from the sending frame");
  assert(payload.netdisk.baidu_signature.sign === signature.sign, "forwards the signature to QuickGet");
}

testBaiduShareSession().then(testBaiduMessageListener).then(() => console.log("ok"), (err) => {
  console.error(err);
  process.exitCode = 1;
});
