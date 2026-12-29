#!/usr/bin/env node
'use strict';
// 外部设备令牌供给器（X-Device-Token）：调用官方 WorkBuddy 桌面端自带的
// native/turing-sdk 生成 v3:... 令牌，原子写文件或推送给面板 API。
//
// 本仓库不内置、不下载官方 SDK / Node / Wine；请从自己已安装的官方桌面端目录
// 拷贝 native/turing-sdk（以及 Windows 版 node.exe）。外部每 3–4 分钟跑一次。
//
// 用法：
//   node generate.cjs --sdk <turing-sdk目录> --out <令牌文件>
//   node generate.cjs --sdk <...> --push http://127.0.0.1:7863 --api-key <面板api_key> [--uid <uid>] [--ttl 600]
//   node generate.cjs --sdk <...> --out <文件> --push <url> --api-key <key>   # 两者都做
// 可选：--channel 109144 --product WorkBuddy --version 5.13.2
//
// 宿主消息循环：TuringShield 的异步完成回调挂在宿主 UI 消息队列上（macOS CFRunLoop /
// Windows Win32 消息循环），纯 Node/libuv 不推它 fetchDeviceToken() 会超时。脚本会在
// 临时目录按需编译一个几 KB 的 N-API 泵（macOS 用 clang，Windows 用 cl / clang-cl）；
// 没有编译器时退回直连 SDK。参考上游 444cb9e / device_token_pump.go。
//
// 安全：令牌只写入文件或 HTTPS 请求头，永不打印到 stdout/stderr。
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const { execFileSync } = require('node:child_process');

const MAX_LEN = 65536; // 与网关默认 device_token_max_len 对齐（#441：真机 5.13.x 令牌实测 22–30KB，旧 4096 会误拒）

// 与 internal/upstream/device_token_pump.go 同源的极小 N-API 消息泵。
const CF_PUMP_SOURCE = `#include <CoreFoundation/CoreFoundation.h>
#include <stddef.h>
#include <stdint.h>
typedef struct napi_env__* napi_env;
typedef struct napi_value__* napi_value;
typedef struct napi_callback_info__* napi_callback_info;
typedef napi_value (*napi_callback)(napi_env, napi_callback_info);
extern int napi_create_function(napi_env env, const char* utf8name, size_t length, napi_callback cb, void* data, napi_value* result);
extern int napi_set_named_property(napi_env env, napi_value object, const char* utf8name, napi_value value);
extern int napi_get_undefined(napi_env env, napi_value* result);
static napi_value Pump(napi_env env, napi_callback_info info) {
    (void)info;
    CFRunLoopRunInMode(kCFRunLoopDefaultMode, 0.02, false);
    napi_value undef = NULL;
    napi_get_undefined(env, &undef);
    return undef;
}
__attribute__((visibility("default")))
napi_value napi_register_module_v1(napi_env env, napi_value exports) {
    napi_value fn = NULL;
    napi_create_function(env, "pump", 4, Pump, NULL, &fn);
    napi_set_named_property(env, exports, "pump", fn);
    return exports;
}`;

const WIN_PUMP_SOURCE = `#include <windows.h>
#include <stddef.h>
#include <stdint.h>
typedef struct napi_env__* napi_env;
typedef struct napi_value__* napi_value;
typedef struct napi_callback_info__* napi_callback_info;
typedef napi_value (*napi_callback)(napi_env, napi_callback_info);
typedef int (*napi_create_function_fn)(napi_env, const char*, size_t, napi_callback, void*, napi_value*);
typedef int (*napi_set_named_property_fn)(napi_env, napi_value, const char*, napi_value);
typedef int (*napi_get_undefined_fn)(napi_env, napi_value*);
static napi_create_function_fn p_create_function = NULL;
static napi_set_named_property_fn p_set_named_property = NULL;
static napi_get_undefined_fn p_get_undefined = NULL;
static void resolve_napi_from(HMODULE mod) {
    if (!mod) return;
    if (!p_create_function) p_create_function = (napi_create_function_fn)(void*)GetProcAddress(mod, "napi_create_function");
    if (!p_set_named_property) p_set_named_property = (napi_set_named_property_fn)(void*)GetProcAddress(mod, "napi_set_named_property");
    if (!p_get_undefined) p_get_undefined = (napi_get_undefined_fn)(void*)GetProcAddress(mod, "napi_get_undefined");
}
static void resolve_napi(void) {
    resolve_napi_from(GetModuleHandleW(NULL));
    if (!p_create_function) resolve_napi_from(GetModuleHandleW(L"node.dll"));
}
static napi_value Pump(napi_env env, napi_callback_info info) {
    MSG msg;
    int pumped = 0;
    (void)info;
    while (pumped < 256 && PeekMessageW(&msg, NULL, 0, 0, PM_REMOVE)) {
        TranslateMessage(&msg);
        DispatchMessageW(&msg);
        pumped++;
    }
    napi_value undef = NULL;
    if (p_get_undefined) p_get_undefined(env, &undef);
    return undef;
}
__declspec(dllexport)
napi_value napi_register_module_v1(napi_env env, napi_value exports) {
    napi_value fn = NULL;
    resolve_napi();
    if (p_create_function) p_create_function(env, "pump", 4, Pump, NULL, &fn);
    if (p_set_named_property && fn) p_set_named_property(env, exports, "pump", fn);
    return exports;
}`;

// compileMessagePump 在临时目录编译 pump.node；无可编译器/编译失败返回 ''（退回直连 SDK）。
function compileMessagePump(dir) {
  let srcName, src, attempts;
  const out = path.join(dir, 'pump.node');
  if (process.platform === 'darwin') {
    if (process.arch !== 'arm64' && process.arch !== 'x64') return '';
    srcName = 'cfpump.c';
    src = CF_PUMP_SOURCE;
    attempts = [['clang', ['-arch', process.arch, '-bundle', '-undefined', 'dynamic_lookup', '-O2',
      '-framework', 'CoreFoundation', '-o', out]]];
  } else if (process.platform === 'win32') {
    srcName = 'winpump.c';
    src = WIN_PUMP_SOURCE;
    attempts = [
      ['cl', ['/nologo', '/O2', '/LD', '/DUNICODE', '/D_UNICODE', '/Fe:' + out]],
      ['clang-cl', ['/nologo', '/O2', '/LD', '/DUNICODE', '/D_UNICODE', '/Fe:' + out]],
    ];
  } else {
    return '';
  }
  const srcPath = path.join(dir, srcName);
  try {
    fs.writeFileSync(srcPath, src, { mode: 0o600 });
  } catch {
    return '';
  }
  for (const [bin, args] of attempts) {
    try {
      execFileSync(bin, [...args, srcPath, ...(process.platform === 'win32' ? ['user32.lib'] : [])], {
        stdio: 'ignore', timeout: 60000, windowsHide: true,
      });
      const st = fs.statSync(out, { throwIfNoEntry: false });
      if (st && st.isFile() && st.size > 0) return out;
    } catch {}
  }
  return '';
}

function parseArgs(argv) {
  const out = {};
  for (let i = 0; i < argv.length; i++) {
    const a = argv[i];
    if (!a.startsWith('--')) continue;
    const eq = a.indexOf('=');
    if (eq > 0) {
      out[a.slice(2, eq)] = a.slice(eq + 1);
    } else {
      const next = argv[i + 1];
      out[a.slice(2)] = next && !next.startsWith('--') ? (i++, next) : 'true';
    }
  }
  return out;
}

function validToken(tok) {
  if (typeof tok !== 'string') return false;
  const t = tok.trim();
  if (!t || t.length > MAX_LEN) return false;
  for (let i = 0; i < t.length; i++) {
    const c = t.charCodeAt(i);
    if (c < 0x21 || c > 0x7e) return false;
  }
  return true;
}

async function fetchToken({ sdkDir, channel, product, version, timeoutMs }) {
  // 与内置供给器同口径：优先官方 index.cjs；国内客户端可能只有原生模块（社区实测缺
  // index.cjs），此时直载 build/Release/turing_sdk.node。
  const shim = path.join(sdkDir, 'index.cjs');
  const native = path.join(sdkDir, 'build', 'Release', 'turing_sdk.node');
  let entry = null;
  if (fs.existsSync(shim)) entry = shim;
  else if (fs.existsSync(native)) entry = native;
  if (!entry) throw new Error('SDK 目录缺少 index.cjs 与 build/Release/turing_sdk.node: ' + sdkDir);
  const binding = require(entry);
  if (typeof binding.isSupported === 'function' && !binding.isSupported()) {
    const why = typeof binding.getLoadError === 'function' ? binding.getLoadError() : 'unsupported';
    throw new Error('SDK 不支持当前平台: ' + why);
  }
  if (typeof binding.configure !== 'function' || typeof binding.fetchDeviceToken !== 'function') {
    throw new Error('SDK 缺少 configure / fetchDeviceToken');
  }
  // 4th/5th args (macOS): 关掉 SDK 系统钥匙串写入（false），不写桌面端凭据。
  if (process.platform === 'darwin') binding.configure(Number(channel), product, version, false, undefined);
  else binding.configure(Number(channel), product, version, false);

  // 官方 SDK 的异步完成回调挂在宿主 UI 消息循环上，libuv 不推它会一直等到超时。
  const pumpDir = fs.mkdtempSync(path.join(os.tmpdir(), 'wb-turing-pump-'));
  let pump = null;
  let timer = null;
  try {
    const pumpPath = compileMessagePump(pumpDir);
    if (pumpPath) {
      try {
        const mod = require(pumpPath);
        if (mod && typeof mod.pump === 'function') pump = mod.pump;
      } catch {}
    }
    if (pump) {
      timer = setInterval(() => { try { pump(); } catch {} }, 15);
      if (typeof timer.unref === 'function') timer.unref();
    }
    const token = await binding.fetchDeviceToken({
      usingCachedMessage: true,
      includesOutdatedMessage: true,
      includesDeviceInfo: true,
      timeoutMs,
    });
    const t = typeof token === 'string' ? token.trim() : '';
    if (!validToken(t)) throw new Error('SDK 返回空令牌或非法字符');
    return t;
  } finally {
    if (timer) clearInterval(timer);
    try { fs.rmSync(pumpDir, { recursive: true, force: true }); } catch {}
  }
}

function writeAtomic(file, token) {
  fs.mkdirSync(path.dirname(path.resolve(file)), { recursive: true });
  const tmp = `${file}.${process.pid}.tmp`;
  fs.writeFileSync(tmp, token + '\n', { mode: 0o600 });
  fs.renameSync(tmp, file);
}

async function pushToken({ base, apiKey, uid, token, ttl, timeoutMs }) {
  const url = base.replace(/\/+$/, '') + (uid ? `/panel/api/accounts/${encodeURIComponent(uid)}/device_token` : '/panel/api/device_token');
  const body = { token };
  if (ttl > 0) body.ttl_seconds = ttl;
  const res = await fetch(url, {
    method: 'PUT',
    headers: { 'Content-Type': 'application/json', Authorization: 'Bearer ' + apiKey },
    body: JSON.stringify(body),
    signal: AbortSignal.timeout(timeoutMs),
  });
  const text = await res.text();
  if (!res.ok) throw new Error(`面板 API ${res.status}: ${text.slice(0, 200)}`);
  return text;
}

async function main() {
  const args = parseArgs(process.argv.slice(2));
  if (args.help || (!args.sdk && !args.out && !args.push)) {
    process.stdout.write(fs.readFileSync(__filename, 'utf8').split('\n').slice(1, 16).join('\n') + '\n');
    return;
  }
  const sdkDir = args.sdk || process.env.WB_TURING_SDK_DIR;
  if (!sdkDir) throw new Error('缺少 --sdk（官方桌面端 native/turing-sdk 目录）');
  if (!args.out && !args.push) throw new Error('需要 --out 或 --push 至少一个');
  if (args.push && !args['api-key']) throw new Error('--push 需要 --api-key');

  const timeoutMs = Number(args['timeout-ms'] || 15000);
  const token = await fetchToken({
    sdkDir,
    channel: args.channel || process.env.WB_TURING_CHANNEL || '109144',
    product: args.product || process.env.WB_TURING_PRODUCT || 'WorkBuddy',
    version: args.version || process.env.WB_TURING_VERSION || '5.13.2',
    timeoutMs,
  });
  let wrote = '';
  if (args.out) {
    writeAtomic(args.out, token);
    wrote = '文件 ' + args.out;
  }
  if (args.push) {
    await pushToken({
      base: args.push,
      apiKey: args['api-key'],
      uid: args.uid || '',
      token,
      ttl: Number(args.ttl || 0),
      timeoutMs,
    });
    wrote += (wrote ? ' + ' : '') + (args.uid ? '推送账号 ' + args.uid : '推送全局');
  }
  // 只输出长度，不输出令牌正文。
  process.stdout.write(`device token ok: len=${token.length} -> ${wrote}\n`);
}

main().catch((err) => {
  process.stderr.write('device token failed: ' + (err && err.message ? err.message : String(err)) + '\n');
  process.exit(1);
});
