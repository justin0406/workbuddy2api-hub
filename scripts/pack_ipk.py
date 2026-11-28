#!/usr/bin/env python3
"""pack_ipk.py —— 把编译好的 wb2api 二进制打成 OpenWrt ipk（unified 格式，opkg 可装）。

为什么用 Python 手写 ar 而不是调 ar 命令：macOS 的 BSD ar 与 opkg 要求的 GNU ar
格式在符号表上不兼容，CI（GNU ar）能打、本机校验就废了；纯 Python 写 ar 头
60 行以内，两边一致，还能单测。

包内布局：
    /usr/bin/wb2api                  主程序（0755）
    /etc/wb2api-hub/config.json      配置（conffiles，升级不覆盖用户配置）
    /etc/init.d/wb2api-hub           procd 服务（0755）

用法：pack_ipk.py --binary <path> --arch aarch64|arm|x86_64 --version <v>
产出：wb2api-hub_<version>_<arch>.ipk
"""
import argparse
import gzip
import io
import os
import struct
import sys
import tarfile
import time

# ar 全局头：opkg 要求 GNU 格式（无符号表也能装，unified ipk 不带 symtab）。
AR_MAGIC = b"!<arch>\n"

INITD = """#!/bin/sh /etc/rc.common
START=99
STOP=10
USE_PROCD=1

start_service() {
    procd_open_instance
    procd_set_param command /usr/bin/wb2api
    procd_set_param env HOST=0.0.0.0:17863
    procd_set_param respawn 3600 5 5
    procd_set_param stdout 1
    procd_set_param stderr 1
    procd_close_instance
}
"""

# 徽标级说明：procd 只管进程；数据目录约定 /etc/wb2api-hub（config.json 同目录）。
CONFIG_NOTE = ""


def ar_entry(name: str, data: bytes) -> bytes:
    """一个 ar 成员：60 字节头 + 数据（2 字节对齐）。GNU 格式，无符号表。

    头布局（缺一字段整个包就废，opkg 直接拒装——首次校验时踩过）：
    name(16) mtime(12) uid(6) gid(6) mode(8) size(10) `\\n
    """
    if "/" not in name:
        name += "/"
    head = f"{name:<16}{0:<12}{0:<6}{0:<6}{0o100644:<8}{len(data):<10}`\n".encode()
    pad = b"\n" if len(data) % 2 else b""
    return head + data + pad


def tar_bytes(files) -> bytes:
    """files: [(name, mode, content_bytes)] → gzip 压缩的 tar。"""
    buf = io.BytesIO()
    with tarfile.open(fileobj=buf, mode="w") as tf:
        for name, mode, content in files:
            ti = tarfile.TarInfo(name)
            ti.size = len(content)
            ti.mode = mode
            ti.mtime = int(time.time())
            tf.addfile(ti, io.BytesIO(content))
    raw = buf.getvalue()
    out = io.BytesIO()
    with gzip.GzipFile(fileobj=out, mode="wb", mtime=0) as gz:
        gz.write(raw)
    return out.getvalue()


def pack(binary_path: str, arch: str, version: str) -> str:
    with open(binary_path, "rb") as fh:
        binary = fh.read()
    control = (
        f"Package: wb2api-hub\n"
        f"Version: {version}\n"
        f"Architecture: {arch}\n"
        f"Maintainer: justin0406\n"
        f"Depends: libc\n"
        f"Section: net\n"
        f"Description: WorkBuddy (CodeBuddy) multi-account OpenAI/Anthropic gateway.\n"
    ).encode()
    conffiles = b"/etc/wb2api-hub/config.json\n"
    initd = INITD.encode()

    control_tar = tar_bytes([
        ("./control", 0o644, control),
        ("./conffiles", 0o644, conffiles),
    ])
    data_tar = tar_bytes([
        ("./usr/bin/wb2api", 0o755, binary),
        ("./etc/init.d/wb2api-hub", 0o755, initd),
        ("./etc/wb2api-hub/", 0o755, b""),
    ])

    out_name = f"wb2api-hub_{version}_{arch}.ipk"
    with open(out_name, "wb") as fh:
        fh.write(AR_MAGIC)
        fh.write(ar_entry("debian-binary", b"2.0\n"))
        fh.write(ar_entry("control.tar.gz", control_tar))
        fh.write(ar_entry("data.tar.gz", data_tar))
    return out_name


def main() -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("--binary", required=True)
    ap.add_argument("--arch", required=True, choices=["aarch64", "arm", "x86_64"])
    ap.add_argument("--version", required=True)
    args = ap.parse_args()
    out = pack(args.binary, args.arch, args.version)
    print(out)
    return 0


if __name__ == "__main__":
    sys.exit(main())
