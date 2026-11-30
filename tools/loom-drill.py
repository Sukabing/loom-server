#!/usr/bin/env python3
"""Loom 服务端备份恢复与消息可靠性演练（隔离环境）。"""
import asyncio
import json
import os
import re
import shutil
import sqlite3
import subprocess
import sys
import time
from pathlib import Path

import requests
import websockets

ROOT = Path(os.environ.get("LOOM_DRILL_DIR", "/tmp/loom-drill"))
BIN = Path(os.environ.get("LOOM_DRILL_BIN", str(ROOT / "bin" / "loom-server")))
A = ROOT / "A"
B = ROOT / "B"
SECRET = "drill-secret-20261126"
PEPPER = "drill-pepper-20261126"
ENV = {**os.environ, "LOOM_SECRET": SECRET, "LOOM_KEY_PEPPER": PEPPER}
results = []


def check(name, cond, extra=""):
    results.append({"name": name, "ok": bool(cond), "extra": str(extra)[:300]})
    print(("PASS " if cond else "FAIL ") + name + (f" — {extra}" if extra and not cond else ""))


def wait_health(port, timeout=15):
    end = time.time() + timeout
    while time.time() < end:
        try:
            if requests.get(f"http://127.0.0.1:{port}/health", timeout=1).ok:
                return True
        except Exception:
            pass
        time.sleep(0.2)
    return False


def start(db, port, backup_dir=None, log="server.log"):
    args = [str(BIN), "-addr", f"127.0.0.1:{port}", "-db", str(db)]
    if backup_dir:
        args += ["-backup-dir", str(backup_dir)]
    logf = open(ROOT / log, "ab")
    p = subprocess.Popen(args, env=ENV, stdout=logf, stderr=subprocess.STDOUT)
    if not wait_health(port):
        p.kill()
        raise SystemExit(f"服务端没起来：{port}")
    return p


def stop(p):
    p.terminate()
    try:
        p.wait(10)
    except subprocess.TimeoutExpired:
        p.kill()
        p.wait(5)


def api(base, method, path, auth=None, **kw):
    """auth 是 login() 的返回值：token 和 device_id 必须成对出现。"""
    headers = kw.pop("headers", {})
    if auth:
        headers["Authorization"] = f"Bearer {auth['token']}"
        headers["X-Device-Id"] = str(auth["device_id"])
    return requests.request(method, base + path, headers=headers, timeout=15, **kw)


def login(base, key, fp, name, platform="linux"):
    r = api(base, "POST", "/api/auth/login", json={
        "key": key, "device_uuid": "", "device_fp": fp, "device_name": name, "platform": platform,
    })
    r.raise_for_status()
    return r.json()


class Client:
    def __init__(self, base_ws, token, device_id, cid_prefix):
        self.url = f"{base_ws}/ws?device_id={device_id}"
        self.token = token
        self.cid_prefix = cid_prefix
        self.seq = 0
        self.frames = []
        self.ws = None
        self.reader = None

    async def connect(self):
        self.ws = await websockets.connect(self.url, additional_headers={"Authorization": f"Bearer {self.token}"})
        self.frames = []
        self.reader = asyncio.create_task(self._read())
        return self

    async def _read(self):
        try:
            async for raw in self.ws:
                self.frames.append(json.loads(raw))
        except Exception:
            pass

    async def close(self):
        if self.ws:
            await self.ws.close()
        if self.reader:
            self.reader.cancel()

    async def _wait(self, cmd, seq, timeout=10):
        end = time.time() + timeout
        while time.time() < end:
            for f in list(self.frames):
                if f.get("cmd") == cmd and f.get("seq") == seq:
                    self.frames.remove(f)
                    return f
            await asyncio.sleep(0.05)
        raise TimeoutError(f"没等到 cmd={cmd} seq={seq}")

    async def send(self, cid, content, client_msg_id=None, kind=1):
        self.seq += 1
        msg_id = client_msg_id or f"drill-{os.getpid()}-{self.seq}-{int(time.time()*1000)}"
        frame = {"cmd": 1003, "seq": self.seq, "data": {
            "client_msg_id": msg_id, "cid": cid, "kind": kind, "content": content}}
        await self.ws.send(json.dumps(frame))
        ack = await self._wait(2003, self.seq)
        return msg_id, ack

    async def pull(self, cid, after_seq):
        self.seq += 1
        await self.ws.send(json.dumps({"cmd": 1004, "seq": self.seq, "data": {"cid": cid, "after_seq": after_seq}}))
        resp = await self._wait(2004, self.seq)
        return resp


def cleanup_stale():
    """把上一次演练残留的进程清掉，免得旧实例占着端口和新库对不上。"""
    for entry in Path("/proc").iterdir():
        if not entry.name.isdigit():
            continue
        try:
            argv = (entry / "cmdline").read_bytes().split(b"\0")
        except Exception:
            continue
        if argv and argv[0].decode(errors="ignore") == str(BIN):
            try:
                os.kill(int(entry.name), 15)
            except ProcessLookupError:
                pass


async def main():
    cleanup_stale()
    time.sleep(0.5)
    if ROOT.exists() and (ROOT / "A").exists():
        shutil.rmtree(ROOT / "A")
        shutil.rmtree(ROOT / "B", ignore_errors=True)
    A.mkdir(parents=True, exist_ok=True)
    B.mkdir(parents=True, exist_ok=True)

    # 1. 隔离实例 A：签发三把密钥
    out = subprocess.run([str(BIN), "-db", str(A / "loom.db"), "-keygen", "-count", "3",
                          "-names", "alice,bob,carol"], env=ENV, capture_output=True, text=True, check=True)
    keys = re.findall(r"(LOOM-[A-Z0-9-]+)\s+(\w+)\s+(\S+)\s+(\d+)", out.stdout)
    if len(keys) != 3:
        raise SystemExit("密钥解析失败：" + out.stdout)
    alice, bob, carol = [(k, alias, uid) for k, alias, _, uid in keys]

    base_a = "http://127.0.0.1:18091"
    ws_a = "ws://127.0.0.1:18091"
    srv = start(A / "loom.db", 18091, A / "backups", "A-server.log")

    la = login(base_a, alice[0], "fp-alice", "alice-pc")
    lb = login(base_a, bob[0], "fp-bob", "bob-pc")
    lc = login(base_a, carol[0], "fp-carol", "carol-pc")
    check("三个账号都能登录", all(x.get("token") for x in (la, lb, lc)))

    r = api(base_a, "GET", f"/api/users/{alice[2]}", la)
    check("用户资料可取", r.ok, r.text[:200])

    g = api(base_a, "POST", "/api/groups", la, json={"name": "演练群", "members": [int(bob[2])]})
    check("建群成功", g.ok, g.text[:200])
    gid = g.json()["group"]["id"]
    cid_grp = f"grp_{gid}"
    cid_priv = f"c2c_{min(int(alice[2]), int(bob[2]))}_{max(int(alice[2]), int(bob[2]))}"
    members = api(base_a, "GET", f"/api/groups/{gid}/members", la).json()["members"]
    check("群成员为 alice+bob", sorted(m["uid"] for m in members) == sorted([int(alice[2]), int(bob[2])]),
          members)

    ca = await Client(ws_a, la["token"], la["device_id"], cid_priv).connect()
    cb = await Client(ws_a, lb["token"], lb["device_id"], cid_priv).connect()

    _, ack = await ca.send(cid_priv, "私聊第一条")
    check("私聊发送有 ACK", ack.get("code") == 0, ack)
    _, ack = await ca.send(cid_grp, "群里第一条")
    check("群聊发送有 ACK", ack.get("code") == 0, ack)
    await ca.send(cid_grp, "群里第二条")

    # 附件：上传后发 kind=2
    payload = "Loom drill attachment 2026-11-26\n".encode()
    up = api(base_a, "POST", "/api/files", la,
             files={"file": ("drill-note.txt", payload, "text/plain")})
    check("附件上传成功", up.ok and up.json().get("file", {}).get("id"), up.text[:200])
    file_id = up.json()["file"]["id"]
    _, ack = await ca.send(cid_grp, json.dumps({"file_id": file_id, "name": "drill-note.txt"}), kind=2)
    check("附件消息发送成功", ack.get("code") == 0, ack)

    # 幂等：同一个 client_msg_id 再发一次
    duplicate_id = "drill-duplicate-0001"
    await ca.send(cid_grp, "重复发送测试", client_msg_id=duplicate_id)
    await ca.send(cid_grp, "重复发送测试", client_msg_id=duplicate_id)
    msgs = api(base_a, "GET", f"/api/conversations/{cid_grp}/messages?after_seq=0", la).json()
    dup = [m for m in msgs["messages"] if m.get("client_msg_id") == duplicate_id]
    check("重放同一 client_msg_id 只落一条", len(dup) == 1, len(dup))
    seqs = [m["seq"] for m in msgs["messages"]]
    check("seq 连续无空洞", seqs == list(range(1, len(seqs) + 1)), seqs)
    last_seq_grp = msgs["max_seq"]

    # 2. 断线补拉：bob 断开，alice 发三条，bob 重连后按 seq 补
    await cb.close()
    for i in range(3):
        await ca.send(cid_grp, f"断线期间第{i+1}条")
    cb2 = await Client(ws_a, lb["token"], lb["device_id"], cid_priv).connect()
    pulled = await cb2.pull(cid_grp, last_seq_grp)
    got = [m["content"] for m in pulled["data"]["messages"]]
    check("重连后补到断线期间的三条", got == ["断线期间第1条", "断线期间第2条", "断线期间第3条"], got)
    check("补拉后 max_seq 前进", pulled["data"]["max_seq"] == last_seq_grp + 3, pulled["data"]["max_seq"])
    last_seq_grp = pulled["data"]["max_seq"]

    await ca.close()
    await cb2.close()

    # 3. 重启一次并要求重新出备份：第一次备份是空库，这里清掉旧快照再等下一份。
    #    备份节奏是每周一次，进程内不会重复，所以清空后必须重启才会补一份。
    stop(srv)
    shutil.rmtree(A / "backups", ignore_errors=True)
    srv = start(A / "loom.db", 18091, A / "backups", "A-server.log")
    print("等待备份落盘（最多 130 秒）…")
    snap = None
    end = time.time() + 130
    while time.time() < end:
        dirs = [d for d in (A / "backups").glob("*") if d.is_dir() and not d.name.startswith(".")]
        good = [d for d in dirs if (d / "loom.db").is_file() and (d / "files").is_dir()]
        for d in sorted(good):
            if snapshot_ready(d, last_seq_grp, 1):
                snap = d
                break
        if snap:
            break
        time.sleep(3)
    check("产生了完整备份快照", snap is not None, snap)
    if snap is None:
        return finish(1)
    check("备份库 quick_check 通过",
          sqlite3.connect(snap / "loom.db").execute("PRAGMA quick_check").fetchone()[0] == "ok")
    check("备份里带上了附件", any((snap / "files").rglob("*")))

    stop(srv)

    # 4. 空目录恢复
    shutil.copytree(snap, B, dirs_exist_ok=True)
    check("恢复目录 SQLite quick_check 通过",
          sqlite3.connect(B / "loom.db").execute("PRAGMA quick_check").fetchone()[0] == "ok")
    snap_db = sqlite3.connect(snap / "loom.db")
    snap_msgs = snap_db.execute("SELECT COUNT(*) FROM messages").fetchone()[0]
    snap_files = snap_db.execute("SELECT COUNT(*) FROM files").fetchone()[0]
    snap_members = snap_db.execute("SELECT COUNT(*) FROM group_members").fetchone()[0]
    snap_devices = snap_db.execute("SELECT COUNT(*) FROM devices").fetchone()[0]
    snap_db.close()

    base_b = "http://127.0.0.1:18092"
    ws_b = "ws://127.0.0.1:18092"
    srv_b = start(B / "loom.db", 18092, None, "B-server.log")
    db_b = sqlite3.connect(B / "loom.db")
    check("恢复库消息数一致", db_b.execute("SELECT COUNT(*) FROM messages").fetchone()[0] == snap_msgs, snap_msgs)
    check("恢复库附件登记一致", db_b.execute("SELECT COUNT(*) FROM files").fetchone()[0] == snap_files, snap_files)
    check("恢复库群成员一致", db_b.execute("SELECT COUNT(*) FROM group_members").fetchone()[0] == snap_members, snap_members)
    check("恢复库设备记录一致（含 agent 设备行）",
          db_b.execute("SELECT COUNT(*) FROM devices").fetchone()[0] == snap_devices, snap_devices)
    db_b.close()

    # 旧 token 在恢复实例上仍然有效（LOOM_SECRET、设备与纪元都随库恢复）
    me = api(base_b, "GET", "/api/me", la)
    check("原 token 在恢复实例可用", me.ok, f"{me.status_code} {me.text[:120]}")
    # 恢复后重新登录（客户端换机/清缓存后的常规路径）
    la = login(base_b, alice[0], "fp-alice", "alice-pc")
    lb = login(base_b, bob[0], "fp-bob", "bob-pc")
    lc = login(base_b, carol[0], "fp-carol", "carol-pc")
    check("恢复实例上三个账号可重新登录", all(x.get("token") for x in (la, lb, lc)))

    m2 = api(base_b, "GET", f"/api/conversations/{cid_grp}/messages?after_seq=0", lb).json()
    check("恢复后群历史完整", len(m2["messages"]) == last_seq_grp and m2["max_seq"] == last_seq_grp,
          (len(m2["messages"]), m2["max_seq"]))
    texts = [x["content"] for x in m2["messages"]]
    check("恢复后消息内容一致", "群里第一条" in texts and "断线期间第3条" in texts)
    mm = api(base_b, "GET", f"/api/groups/{gid}/members", la).json()["members"]
    check("恢复后群成员正确", sorted(x["uid"] for x in mm) == sorted([int(alice[2]), int(bob[2])]))

    dl = api(base_b, "GET", f"/api/files/{file_id}", lb)
    check("恢复后群成员能下载附件且字节一致", dl.ok and dl.content == payload, dl.status_code)
    dl_bad = api(base_b, "GET", f"/api/files/{file_id}", lc)
    check("恢复后非成员访问附件被拒", not dl_bad.ok, dl_bad.status_code)

    # 非成员从 WS 也拉不到这个群
    cc = await Client(ws_b, lc["token"], lc["device_id"], "").connect()
    denied = await cc.pull(cid_grp, 0)
    check("非成员 WS 补拉被拒", denied.get("code") not in (0, None), denied)
    await cc.close()

    # 5. 服务重启后补拉不丢不重
    cb3 = await Client(ws_b, lb["token"], lb["device_id"], cid_priv).connect()
    before = await cb3.pull(cid_grp, last_seq_grp)
    check("重启后按游标补拉为空", before["data"]["messages"] == [] and before["data"]["max_seq"] == last_seq_grp)
    await cb3.close()
    stop(srv_b)

    srv_b2 = start(B / "loom.db", 18092, None, "B-server.log")
    cb4 = await Client(ws_b, lb["token"], lb["device_id"], cid_priv).connect()
    again = await cb4.pull(cid_grp, last_seq_grp)
    check("二次重启后仍然不重放旧消息", again["data"]["messages"] == [])
    ca2 = await Client(ws_b, la["token"], la["device_id"], cid_priv).connect()
    _, ack = await ca2.send(cid_grp, "恢复实例上新发的一条")
    check("恢复实例上继续发送成功", ack.get("code") == 0, ack)
    pull_new = await cb4.pull(cid_grp, last_seq_grp)
    check("新消息 seq 从原游标继续，只多一条",
          len(pull_new["data"]["messages"]) == 1 and pull_new["data"]["max_seq"] == last_seq_grp + 1,
          pull_new["data"])
    await ca2.close()
    await cb4.close()
    stop(srv_b2)

    return finish(0)


def snapshot_ready(path, want_seq, want_files):
    """快照里的数据是否已经覆盖本轮演练写入的内容。"""
    try:
        db = sqlite3.connect(f"file:{path / 'loom.db'}?mode=ro", uri=True)
        seq = db.execute("SELECT COALESCE(MAX(seq),0) FROM messages").fetchone()[0]
        files = db.execute("SELECT COUNT(*) FROM files").fetchone()[0]
        db.close()
        return seq >= want_seq and files >= want_files
    except Exception:
        return False


def finish(code):
    ok = sum(1 for r in results if r["ok"])
    print(f"\n{ok}/{len(results)} 项通过")
    (ROOT / "report.json").write_text(json.dumps(
        {"ok": code == 0, "passed": ok, "total": len(results), "items": results},
        ensure_ascii=False, indent=2))
    return code


if __name__ == "__main__":
    sys.exit(asyncio.run(main()))
