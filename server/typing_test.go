package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// ─── 测试夹具 ────────────────────────────────────────────

// fakeClock 让"过期"变成一次函数调用，测试不必真的睡两秒。
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{t: time.UnixMilli(1_700_000_000_000)}
}

func (f *fakeClock) now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.t
}

func (f *fakeClock) advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.t = f.t.Add(d)
}

type typingEnv struct {
	t     *testing.T
	ts    *httptest.Server
	store *Store
	srv   *Server
	hub   *Hub
	clock *fakeClock
}

// newTypingEnv 造一个能注入时钟的服务端。不能复用 newTestServer：
// 它不返回 *Server，测试就没法调 sweepTyping 或塞时钟。
func newTypingEnv(t *testing.T) *typingEnv {
	t.Helper()
	store, err := OpenStore(filepath.Join(t.TempDir(), "test.db"), 3)
	if err != nil {
		t.Fatalf("打开数据库失败: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	clock := newFakeClock()
	hub := NewHub()
	// 时钟必须在 httptest.NewServer 之前挂上：typingState 只在第一次
	// 用到时读它（sync.Once），晚了就成了数据竞争。
	srv := &Server{store: store, hub: hub, typingClock: clock.now}
	ts := httptest.NewServer(srv.routes())
	t.Cleanup(ts.Close)
	return &typingEnv{t: t, ts: ts, store: store, srv: srv, hub: hub, clock: clock}
}

// user 建一把密钥并登录，返回 (uid, token, device_id)。
func (e *typingEnv) user(name, fp string) (int64, string, string) {
	e.t.Helper()
	key, _, uid, err := e.store.CreateAccessKey(e.t.Context(), name)
	if err != nil {
		e.t.Fatalf("建密钥失败: %v", err)
	}
	tok, dev := mustLogin(e.t, e.ts.URL, key, "", fp)
	return uid, tok, dev
}

func (e *typingEnv) dial(tok, dev string) *websocket.Conn {
	e.t.Helper()
	u := strings.Replace(e.ts.URL, "http://", "ws://", 1) + "/ws?token=" + tok + "&device_id=" + dev
	conn, _, err := websocket.DefaultDialer.Dial(u, nil)
	if err != nil {
		e.t.Fatalf("连接 WS 失败: %v", err)
	}
	e.t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// sendTyping 发一帧 1005。ttlMS=0 表示省略 ttl_ms。
func (e *typingEnv) sendTyping(conn *websocket.Conn, seq int64, cid string, typing bool, ttlMS int) {
	e.t.Helper()
	data := map[string]any{"cid": cid, "typing": typing}
	if ttlMS > 0 {
		data["ttl_ms"] = ttlMS
	}
	b, _ := json.Marshal(map[string]any{"cmd": CmdTyping, "seq": seq, "data": data})
	if err := conn.WriteMessage(websocket.TextMessage, b); err != nil {
		e.t.Fatalf("写帧失败: %v", err)
	}
}

// typingPush 是 3009 的 data。
type typingPush struct {
	CID      string `json:"cid"`
	UID      int64  `json:"uid"`
	DeviceID string `json:"device_id"`
	Typing   bool   `json:"typing"`
	Version  int64  `json:"version"`
	ExpireAt int64  `json:"expire_at"`
}

func (e *typingEnv) readTyping(conn *websocket.Conn) typingPush {
	e.t.Helper()
	f := readFrame(e.t, conn, PushTyping)
	var p typingPush
	if err := json.Unmarshal(f.Data, &p); err != nil {
		e.t.Fatalf("3009 载荷解析失败: %v (%s)", err, string(f.Data))
	}
	return p
}

// expectNoTyping 断言在 d 之内没有 3009。读超时之后这条连接就作废了，
// 所以调用点都在各自用例的最后。
func (e *typingEnv) expectNoTyping(conn *websocket.Conn, d time.Duration) {
	e.t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(d))
	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			return // 超时就是我们想看到的"安静"
		}
		var f Frame
		if json.Unmarshal(data, &f) == nil && f.Cmd == PushTyping {
			e.t.Fatalf("不该收到输入状态推送: %s", string(data))
		}
	}
}

// snapshot 走 HTTP 拿快照。tok 空 = 不带凭据。
func (e *typingEnv) snapshot(cid, tok, dev string) (int, map[string]any) {
	e.t.Helper()
	url := e.ts.URL + "/api/conversations/" + cid + "/typing"
	if tok == "" {
		req, err := http.NewRequest("GET", url, nil)
		if err != nil {
			e.t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			e.t.Fatalf("请求快照失败: %v", err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}
	return authed(e.t, "GET", url, "", tok, dev)
}

func decodeTypingUsers(t *testing.T, body map[string]any) []typingUser {
	t.Helper()
	raw, err := json.Marshal(body["users"])
	if err != nil {
		t.Fatalf("users 字段序列化失败: %v", err)
	}
	var users []typingUser
	if err := json.Unmarshal(raw, &users); err != nil {
		t.Fatalf("users 字段形状不对: %v (%s)", err, string(raw))
	}
	return users
}

// ─── 1. 广播与鉴权 ───────────────────────────────────────

func TestWSTypingBroadcastAndAuthz(t *testing.T) {
	e := newTypingEnv(t)
	uidA, tokA, devA := e.user("typing-a", "fp-typing-a")
	uidB, tokB, devB := e.user("typing-b", "fp-typing-b")
	_, tokC, devC := e.user("typing-c", "fp-typing-c")
	cid := C2CID(uidA, uidB)

	connA := e.dial(tokA, devA)
	connB := e.dial(tokB, devB)

	// 成员上报 typing=true：对方收到 3009
	e.sendTyping(connA, 1, cid, true, 0)
	p1 := e.readTyping(connB)
	if p1.CID != cid || p1.UID != uidA || p1.DeviceID != devA || !p1.Typing {
		t.Fatalf("3009 载荷不对: %+v", p1)
	}
	if p1.Version != 1 {
		t.Fatalf("版本号应从 1 起，实际 %d", p1.Version)
	}
	if p1.ExpireAt != e.clock.now().UnixMilli()+typingTTLDefaultMS {
		t.Fatalf("省略 ttl_ms 时应按默认 %d 过期，实际 expire_at=%d", typingTTLDefaultMS, p1.ExpireAt)
	}

	// typing=false：版本递增，expire_at 归零
	e.sendTyping(connA, 2, cid, false, 0)
	p2 := e.readTyping(connB)
	if p2.Typing || p2.ExpireAt != 0 {
		t.Fatalf("false 应带 expire_at=0: %+v", p2)
	}
	if p2.Version <= p1.Version {
		t.Fatalf("版本必须递增: %d → %d", p1.Version, p2.Version)
	}

	// 群聊同样：成员之间广播，局外人被拒
	g, err := e.store.CreateGroup(t.Context(), uidA, "输入状态群", []int64{uidB})
	if err != nil {
		t.Fatalf("建群失败: %v", err)
	}
	gcid := GroupCID(g.ID)
	e.sendTyping(connA, 3, gcid, true, 8000)
	gp := e.readTyping(connB)
	if gp.CID != gcid || gp.UID != uidA || !gp.Typing || gp.Version != 1 {
		t.Fatalf("群里的 3009 不对: %+v", gp)
	}
	if gp.ExpireAt != e.clock.now().UnixMilli()+8000 {
		t.Fatalf("ttl_ms=8000 应按 8000 过期，实际 %d", gp.ExpireAt)
	}

	// 非成员上报：回错误码，且一条都不广播（单聊和群聊都验）
	connC := e.dial(tokC, devC)
	e.sendTyping(connC, 1, cid, true, 0)
	if f := readFrame(t, connC, CmdTyping+1000); f.Code != codeNoAccess {
		t.Fatalf("非成员上报应回 %d，实际 %d", codeNoAccess, f.Code)
	}
	e.sendTyping(connC, 2, gcid, true, 0)
	if f := readFrame(t, connC, CmdTyping+1000); f.Code != codeNoAccess {
		t.Fatalf("群局外人上报应回 %d，实际 %d", codeNoAccess, f.Code)
	}
	// 被拒的上报也不该动版本号
	if status, body := e.snapshot(cid, tokB, devB); status != 200 || body["version"].(float64) != float64(p2.Version) {
		t.Fatalf("被拒的上报不该改版本号，快照 = %d %v", status, body)
	}
	// 收尾才断言"安静"：读超时会让连接作废，connB 后面还要用。
	// 放在最后也顺便证明非成员的两条上报都没有漏给对方。
	e.expectNoTyping(connB, 300*time.Millisecond)
}

// ─── 2. 过期与立即清除 ───────────────────────────────────

// 惰性清理：有人来查快照时把过期的收掉，并顺手补一条 false。
func TestTypingExpiryLazyCleanupOnSnapshot(t *testing.T) {
	e := newTypingEnv(t)
	uidA, tokA, devA := e.user("expire-a", "fp-expire-a")
	uidB, tokB, devB := e.user("expire-b", "fp-expire-b")
	cid := C2CID(uidA, uidB)

	connA := e.dial(tokA, devA)
	connB := e.dial(tokB, devB)

	e.sendTyping(connA, 1, cid, true, 2000)
	p := e.readTyping(connB)
	if !p.Typing {
		t.Fatalf("应先收到 true: %+v", p)
	}

	// 快照里能看到，剩余时间就是 ttl
	status, body := e.snapshot(cid, tokB, devB)
	users := decodeTypingUsers(t, body)
	if status != 200 || len(users) != 1 || users[0].UID != uidA || !users[0].Typing {
		t.Fatalf("过期前快照应有 uid=%d，实际 %d %v", uidA, status, body)
	}
	if users[0].RemainingMS != 2000 {
		t.Fatalf("remaining_ms 应为 2000，实际 %d", users[0].RemainingMS)
	}

	// 时间跳过 ttl：快照不再返回，并补一条 false
	e.clock.advance(2500 * time.Millisecond)
	status, body = e.snapshot(cid, tokB, devB)
	if status != 200 {
		t.Fatalf("快照应 200，实际 %d %v", status, body)
	}
	if users := decodeTypingUsers(t, body); len(users) != 0 {
		t.Fatalf("过期后快照应为空，实际 %+v", users)
	}
	falsePush := e.readTyping(connB)
	if falsePush.Typing || falsePush.ExpireAt != 0 || falsePush.UID != uidA {
		t.Fatalf("过期后应广播 false: %+v", falsePush)
	}
	if falsePush.Version <= p.Version {
		t.Fatalf("过期的 false 也要带新版本: %d → %d", p.Version, falsePush.Version)
	}
	if int64(body["version"].(float64)) != falsePush.Version {
		t.Fatalf("快照版本应与广播一致: %v vs %d", body["version"], falsePush.Version)
	}
}

// 定时清理（sweepTyping）：没人来查也要把过期的收回去。
func TestTypingExpirySweeperBroadcastsFalse(t *testing.T) {
	e := newTypingEnv(t)
	uidA, tokA, devA := e.user("sweep-a", "fp-sweep-a")
	uidB, tokB, devB := e.user("sweep-b", "fp-sweep-b")
	cid := C2CID(uidA, uidB)

	connA := e.dial(tokA, devA)
	connB := e.dial(tokB, devB)

	e.sendTyping(connA, 1, cid, true, 2000)
	p1 := e.readTyping(connB)

	// 还没到点：清扫什么都不该发。第二条连接要在清扫之前建好，
	// 否则漏广播也看不出来。
	connB2 := e.dial(tokB, devB)
	e.srv.sweepTyping()
	e.expectNoTyping(connB2, 200*time.Millisecond)

	e.clock.advance(2500 * time.Millisecond)
	e.srv.sweepTyping()
	p2 := e.readTyping(connB)
	if p2.Typing || p2.DeviceID != devA || p2.Version <= p1.Version {
		t.Fatalf("清扫应补一条 false: %+v", p2)
	}
}

// typing=false 立即清除，快照里立刻消失。
func TestTypingFalseClearsImmediately(t *testing.T) {
	e := newTypingEnv(t)
	uidA, tokA, devA := e.user("clear-a", "fp-clear-a")
	uidB, tokB, devB := e.user("clear-b", "fp-clear-b")
	cid := C2CID(uidA, uidB)

	connA := e.dial(tokA, devA)
	connB := e.dial(tokB, devB)

	e.sendTyping(connA, 1, cid, true, 15000)
	p1 := e.readTyping(connB)
	if !p1.Typing || p1.ExpireAt == 0 {
		t.Fatalf("应先收到 true: %+v", p1)
	}

	// 时间还没走完，但发送者说停了
	e.sendTyping(connA, 2, cid, false, 0)
	p2 := e.readTyping(connB)
	if p2.Typing || p2.ExpireAt != 0 || p2.Version <= p1.Version {
		t.Fatalf("false 应立即生效: %+v", p2)
	}
	_, body := e.snapshot(cid, tokB, devB)
	if users := decodeTypingUsers(t, body); len(users) != 0 {
		t.Fatalf("false 之后快照应为空，实际 %+v", users)
	}
}

// ─── 3. 同一账号多台设备 ─────────────────────────────────

// 快照按 uid 聚合：任一设备还在打字，这个人就是"正在输入"。
func TestTypingSameUIDMultipleDevices(t *testing.T) {
	clock := newFakeClock()
	m := newTypingManager(clock.now)
	cid := "c2c_7_8"

	if out := m.apply(cid, 7, "phone", true, 2000); !out.Changed {
		t.Fatal("第一台设备上报应算状态变化")
	}
	if out := m.apply(cid, 7, "pad", true, 8000); !out.Changed {
		t.Fatal("第二台设备上报应算状态变化")
	}
	_, users, _ := m.snapshot(cid)
	if len(users) != 1 || users[0].UID != 7 || users[0].RemainingMS != 8000 {
		t.Fatalf("两台设备应合成一条 uid=7、remaining=8000，实际 %+v", users)
	}

	// 手机那条过期，平板还在 → 仍然算在打字
	clock.advance(2500 * time.Millisecond)
	_, users, expired := m.snapshot(cid)
	if len(expired) != 1 || expired[0].Device != "phone" {
		t.Fatalf("应先清掉手机那条，实际 %+v", expired)
	}
	if len(users) != 1 || users[0].UID != 7 || users[0].RemainingMS != 5500 {
		t.Fatalf("平板还在打字时应保留 uid=7、remaining=5500，实际 %+v", users)
	}

	// 全部过期 → 消失
	clock.advance(6000 * time.Millisecond)
	_, users, _ = m.snapshot(cid)
	if len(users) != 0 {
		t.Fatalf("全部过期后应为空，实际 %+v", users)
	}
}

// 广播只跳过发送者本设备，同账号的其他设备照收。
// 这里直接构造 Client：登录接口按设计一把密钥只保留一个登录位置，
// 造不出"同 uid 两台设备"。
func TestTypingBroadcastSkipsOnlySenderDevice(t *testing.T) {
	e := newTypingEnv(t)
	uidA, _, devA := e.user("multi-a", "fp-multi-a")
	uidB, _, devB := e.user("multi-b", "fp-multi-b")
	cid := C2CID(uidA, uidB)

	sender := &Client{uid: uidA, device: devA, send: make(chan []byte, 8), hub: e.hub, srv: e.srv}
	sibling := &Client{uid: uidA, device: "pad-2", send: make(chan []byte, 8), hub: e.hub, srv: e.srv}
	peer := &Client{uid: uidB, device: devB, send: make(chan []byte, 8), hub: e.hub, srv: e.srv}
	for _, c := range []*Client{sender, sibling, peer} {
		c := c
		e.hub.add(c)
		t.Cleanup(func() { e.hub.remove(c) })
	}

	sender.dispatch(Frame{Cmd: CmdTyping, Seq: 1, Data: mustJSON(map[string]any{
		"cid": cid, "typing": true, "ttl_ms": 8000,
	})})

	select {
	case b := <-sender.send:
		t.Fatalf("发送者本设备不该收到自己的输入状态: %s", string(b))
	default:
	}
	if p := drainTyping(t, sibling.send); p.UID != uidA || !p.Typing {
		t.Fatalf("同账号的另一台设备应收到: %+v", p)
	}
	if p := drainTyping(t, peer.send); p.UID != uidA || !p.Typing {
		t.Fatalf("会话对方应收到: %+v", p)
	}
}

func drainTyping(t *testing.T, ch chan []byte) typingPush {
	t.Helper()
	select {
	case b := <-ch:
		var f Frame
		if err := json.Unmarshal(b, &f); err != nil {
			t.Fatalf("帧解析失败: %v", err)
		}
		if f.Cmd != PushTyping {
			t.Fatalf("期望命令字 %d，实际 %d", PushTyping, f.Cmd)
		}
		var p typingPush
		if err := json.Unmarshal(f.Data, &p); err != nil {
			t.Fatalf("3009 载荷解析失败: %v", err)
		}
		return p
	case <-time.After(2 * time.Second):
		t.Fatal("没收到输入状态推送")
	}
	return typingPush{}
}

// ─── 4. 重复上报与顺序 ───────────────────────────────────

// 先 true 再 false：最终为 false；重复 true 只续期，不涨版本。
func TestTypingRefreshKeepsVersionAndOrdering(t *testing.T) {
	e := newTypingEnv(t)
	uidA, tokA, devA := e.user("order-a", "fp-order-a")
	uidB, tokB, devB := e.user("order-b", "fp-order-b")
	cid := C2CID(uidA, uidB)

	connA := e.dial(tokA, devA)
	connB := e.dial(tokB, devB)

	e.sendTyping(connA, 1, cid, true, 8000)
	first := e.readTyping(connB)
	if first.Version != 1 || first.ExpireAt != e.clock.now().UnixMilli()+8000 {
		t.Fatalf("第一次 true 应分配版本 1、过期 +8000: %+v", first)
	}

	// 心跳式重复上报：版本不动，过期时间往后推
	e.clock.advance(time.Second)
	e.sendTyping(connA, 2, cid, true, 8000)
	refresh := e.readTyping(connB)
	if refresh.Version != first.Version {
		t.Fatalf("重复 true 不该涨版本: %d → %d", first.Version, refresh.Version)
	}
	if refresh.ExpireAt != first.ExpireAt+1000 {
		t.Fatalf("重复 true 应把过期时间往后推 1000ms: %d → %d", first.ExpireAt, refresh.ExpireAt)
	}
	if !refresh.Typing {
		t.Fatalf("续期帧仍应是 typing=true: %+v", refresh)
	}

	// 紧接着的 true 再续一次，仍然同一个版本
	e.sendTyping(connA, 3, cid, true, 8000)
	if again := e.readTyping(connB); again.Version != first.Version {
		t.Fatalf("第三次 true 也不该涨版本，实际 %d", again.Version)
	}

	// 先 true 再 false（没有中间等待）：以服务端收到顺序为准，最终 false
	e.sendTyping(connA, 4, cid, false, 0)
	stop := e.readTyping(connB)
	if stop.Typing || stop.ExpireAt != 0 {
		t.Fatalf("false 应为终态: %+v", stop)
	}
	if stop.Version <= first.Version {
		t.Fatalf("false 必须比所有 true 新: %d vs %d", stop.Version, first.Version)
	}
	_, body := e.snapshot(cid, tokB, devB)
	if users := decodeTypingUsers(t, body); len(users) != 0 {
		t.Fatalf("最终应为不在输入，实际 %+v", users)
	}

	// 已经是 false 了再发一次 false：没有变化，不广播也不涨版本。
	// 这里必须盯住原来那条 connB：换一条新连接就测不出"漏广播"了。
	e.sendTyping(connA, 5, cid, false, 0)
	e.expectNoTyping(connB, 300*time.Millisecond)
	_, body = e.snapshot(cid, tokB, devB)
	if body["version"].(float64) != float64(stop.Version) {
		t.Fatalf("重复 false 不该涨版本: %v vs %d", body["version"], stop.Version)
	}
}

// ─── 5. 断线清理 ─────────────────────────────────────────

func TestTypingDisconnectClearsState(t *testing.T) {
	e := newTypingEnv(t)
	uidA, tokA, devA := e.user("close-a", "fp-close-a")
	uidB, tokB, devB := e.user("close-b", "fp-close-b")
	cid := C2CID(uidA, uidB)

	connA := e.dial(tokA, devA)
	connB := e.dial(tokB, devB)

	e.sendTyping(connA, 1, cid, true, 15000)
	p1 := e.readTyping(connB)
	if !p1.Typing {
		t.Fatalf("应先收到 true: %+v", p1)
	}

	// 断开连接：对方要收到 false，而不是等 ttl 到点
	if err := connA.Close(); err != nil {
		t.Fatalf("关闭连接失败: %v", err)
	}
	stop := e.readTyping(connB)
	if stop.Typing || stop.ExpireAt != 0 || stop.DeviceID != devA {
		t.Fatalf("断线应广播 false: %+v", stop)
	}
	if stop.Version <= p1.Version {
		t.Fatalf("断线的 false 也要带新版本: %d → %d", p1.Version, stop.Version)
	}
	_, body := e.snapshot(cid, tokB, devB)
	if users := decodeTypingUsers(t, body); len(users) != 0 {
		t.Fatalf("断线后快照应为空，实际 %+v", users)
	}
}

// ─── 6. HTTP ────────────────────────────────────────────

func TestTypingHTTPSnapshotAndCapabilities(t *testing.T) {
	e := newTypingEnv(t)
	uidA, tokA, devA := e.user("http-a", "fp-http-a")
	uidB, tokB, devB := e.user("http-b", "fp-http-b")
	_, tokC, devC := e.user("http-c", "fp-http-c")
	cid := C2CID(uidA, uidB)

	// 未登录 → 401
	if status, body := e.snapshot(cid, "", ""); status != 401 {
		t.Fatalf("未登录应 401，实际 %d %v", status, body)
	}
	// 非成员 → 403 + codeNoAccess
	status, body := e.snapshot(cid, tokC, devC)
	if status != 403 || body["code"].(float64) != float64(codeNoAccess) {
		t.Fatalf("非成员应 403/%d，实际 %d %v", codeNoAccess, status, body)
	}
	// 无效 cid → 403（和"没权限"共用一条路，别当探针）
	if status, body := e.snapshot("c2c_x_y", tokA, devA); status != 403 {
		t.Fatalf("无效 cid 应 403，实际 %d %v", status, body)
	}
	// 成员 → 200，形状固定
	status, body = e.snapshot(cid, tokB, devB)
	if status != 200 {
		t.Fatalf("成员查快照应 200，实际 %d %v", status, body)
	}
	if _, ok := body["version"].(float64); !ok {
		t.Fatalf("快照必须带 version: %v", body)
	}
	if users, ok := body["users"].([]any); !ok || len(users) != 0 {
		t.Fatalf("没人打字时 users 应是空数组，实际 %v", body["users"])
	}

	// 有人打字 → 形状正确
	connA := e.dial(tokA, devA)
	e.sendTyping(connA, 1, cid, true, 8000)
	status, body = e.snapshot(cid, tokB, devB)
	users := decodeTypingUsers(t, body)
	if status != 200 || len(users) != 1 {
		t.Fatalf("应返回 1 个正在输入的人，实际 %d %v", status, body)
	}
	if users[0].UID != uidA || !users[0].Typing || users[0].RemainingMS <= 0 || users[0].RemainingMS > 8000 {
		t.Fatalf("条目内容不对: %+v", users[0])
	}
	if body["version"].(float64) != 1 {
		t.Fatalf("快照版本应为 1，实际 %v", body["version"])
	}

	// capabilities：未登录 401，登录后稳定
	if r := doJSON(t, "GET", e.ts.URL+"/api/capabilities", "", nil); r["code"] == nil {
		t.Fatalf("未登录访问 capabilities 应回错误: %v", r)
	}
	for i := 0; i < 3; i++ {
		status, body := authed(t, "GET", e.ts.URL+"/api/capabilities", "", tokB, devB)
		if status != 200 || body["typing"] != true || body["typing_version"] != float64(typingProtocolVersion) {
			t.Fatalf("capabilities 必须稳定返回 typing 能力，实际 %d %v", status, body)
		}
		// 只加不改：新能力（custom_id / legacy_alias）可以出现在这里，老键必须保持原含义。
		if len(body) != 4 || body["custom_id"] != true || body["legacy_alias"] != true {
			t.Fatalf("capabilities 应为 typing / typing_version / custom_id / legacy_alias，实际 %v", body)
		}
	}
	// 老接口不受影响
	if r := doJSON(t, "GET", e.ts.URL+"/health", "", nil); r["ok"] != true {
		t.Fatalf("健康检查应照常: %v", r)
	}
}

// ─── 7. ttl 夹取 ────────────────────────────────────────

func TestTypingTTLClamp(t *testing.T) {
	cases := []struct{ in, want int }{
		{0, typingTTLDefaultMS},  // 省略 → 默认
		{-5, typingTTLDefaultMS}, // 非法 → 默认
		{1, typingTTLMinMS},
		{1999, typingTTLMinMS},
		{2000, typingTTLMinMS},
		{8000, 8000},
		{15000, typingTTLMaxMS},
		{15001, typingTTLMaxMS},
		{1 << 30, typingTTLMaxMS},
	}
	for _, c := range cases {
		if got := clampTypingTTL(c.in); got != c.want {
			t.Fatalf("clampTypingTTL(%d) = %d，期望 %d", c.in, got, c.want)
		}
	}

	// 端到端也验一次：ttl_ms=1 会被夹到 2000
	e := newTypingEnv(t)
	uidA, tokA, devA := e.user("ttl-a", "fp-ttl-a")
	uidB, tokB, devB := e.user("ttl-b", "fp-ttl-b")
	cid := C2CID(uidA, uidB)
	connA := e.dial(tokA, devA)
	connB := e.dial(tokB, devB)
	e.sendTyping(connA, 1, cid, true, 1)
	p := e.readTyping(connB)
	if p.ExpireAt != e.clock.now().UnixMilli()+typingTTLMinMS {
		t.Fatalf("ttl_ms=1 应被夹到 %d，实际 expire_at=%d", typingTTLMinMS, p.ExpireAt)
	}
}
