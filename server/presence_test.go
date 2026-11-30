package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// presenceEnv 是一个带真实 HTTP/WS 端口的测试环境。
// 在线状态必须走真实连接：心跳、断开、聚合都是连接层的事，mock 掉就白测了。
type presenceEnv struct {
	t       *testing.T
	store   *Store
	srv     *Server
	hub     *Hub
	handler http.Handler
	ts      *httptest.Server
}

func newPresenceEnv(t *testing.T) *presenceEnv {
	t.Helper()
	t.Setenv("LOOM_ENV", "production")
	t.Setenv("LOOM_SECRET", "local-test-secret")
	store, err := OpenStore(filepath.Join(t.TempDir(), "test.db"), 3)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	hub := NewHub()
	// 状态页默认每 15s 才刷新一次；测试要看到"刚刚发生的变化"，
	// 所以把缓存窗口压到 1ns（仍旧走同一套快照代码）。
	srv := &Server{store: store, hub: hub, startedAt: time.Now(), statusCacheTTL: time.Nanosecond}
	handler := srv.routes()
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	return &presenceEnv{t: t, store: store, srv: srv, hub: hub, handler: handler, ts: ts}
}

// user 建一把密钥、登录、返回 (uid, token, device_id)。
func (e *presenceEnv) user(name, fp string) (int64, string, string) {
	e.t.Helper()
	key, _, uid, err := e.store.CreateAccessKey(e.t.Context(), name)
	if err != nil {
		e.t.Fatalf("建密钥失败: %v", err)
	}
	tok, dev := mustLogin(e.t, e.ts.URL, key, "", fp)
	return uid, tok, dev
}

type onlinePayload struct {
	UID        int64  `json:"uid"`
	Online     bool   `json:"online"`
	State      string `json:"state"`
	LastSeenAt int64  `json:"last_seen_at"`
}

// getOnline 走完整路由（含 requireAuth）。
func (e *presenceEnv) getOnline(tok, dev string, target int64) (int, onlinePayload, []byte) {
	e.t.Helper()
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/users/%d/online", target), nil)
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("X-Device-Id", dev)
	}
	res := httptest.NewRecorder()
	e.handler.ServeHTTP(res, req)
	var payload onlinePayload
	body := res.Body.Bytes()
	_ = json.Unmarshal(body, &payload)
	return res.Code, payload, body
}

func (e *presenceEnv) dial(tok, dev string) *websocket.Conn {
	e.t.Helper()
	u := strings.Replace(e.ts.URL, "http://", "ws://", 1) +
		"/ws?token=" + url.QueryEscape(tok) + "&device_id=" + url.QueryEscape(dev)
	conn, _, err := websocket.DefaultDialer.Dial(u, nil)
	if err != nil {
		e.t.Fatalf("连接 WS 失败: %v", err)
	}
	e.t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// clientsOf 取某账号当前的连接，用来模拟"这一条心跳过期了"。
func (e *presenceEnv) clientsOf(uid int64) []*Client {
	e.hub.mu.RLock()
	defer e.hub.mu.RUnlock()
	out := make([]*Client, 0, len(e.hub.clients[uid]))
	for c := range e.hub.clients[uid] {
		out = append(out, c)
	}
	return out
}

func waitFor(t *testing.T, what string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("等待超时：%s", what)
}

func (e *presenceEnv) befriend(a, b int64) {
	e.t.Helper()
	req, err := e.store.SendFriendRequest(e.t.Context(), a, b, "")
	if err != nil {
		e.t.Fatalf("发好友申请失败: %v", err)
	}
	if _, err := e.store.AcceptFriendRequest(e.t.Context(), req.ID, b); err != nil {
		e.t.Fatalf("同意好友申请失败: %v", err)
	}
}

// ─── 鉴权 ────────────────────────────────────────────────

func TestOnlineStatusRequiresRelationship(t *testing.T) {
	e := newPresenceEnv(t)
	alice, aliceTok, aliceDev := e.user("alice", "fp-alice")
	bob, _, _ := e.user("bob", "fp-bob")
	carol, carolTok, carolDev := e.user("carol", "fp-carol")

	// 未登录
	if code, _, _ := e.getOnline("", "", bob); code != http.StatusUnauthorized {
		t.Fatalf("未登录查询应为 401，实际 %d", code)
	}

	// 非联系人 → 403，并且和"uid 不存在"的响应一字不差
	codeNonFriend, _, bodyNonFriend := e.getOnline(carolTok, carolDev, alice)
	codeMissing, _, bodyMissing := e.getOnline(carolTok, carolDev, 999999)
	if codeNonFriend != http.StatusForbidden || codeMissing != http.StatusForbidden {
		t.Fatalf("非联系人/不存在都应为 403，实际 %d / %d", codeNonFriend, codeMissing)
	}
	if string(bodyNonFriend) != string(bodyMissing) {
		t.Fatalf("403 文案必须一致（否则成了通讯录探针）：%s vs %s", bodyNonFriend, bodyMissing)
	}

	// 契约只允许"互为好友 / 已有单聊"，自己不在允许清单里
	if code, _, _ := e.getOnline(aliceTok, aliceDev, alice); code != http.StatusForbidden {
		t.Fatalf("自查应为 403（按契约字面），实际 %d", code)
	}

	// 只有群关系不算
	if _, err := e.store.CreateGroup(t.Context(), alice, "只有群关系", []int64{carol}); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := e.getOnline(carolTok, carolDev, alice); code != http.StatusForbidden {
		t.Fatalf("仅同群不该获得在线查询权，实际 %d", code)
	}

	// 好友 → 200 / offline（bob 登录了但没连 WS）
	e.befriend(alice, bob)
	code, payload, body := e.getOnline(aliceTok, aliceDev, bob)
	if code != http.StatusOK {
		t.Fatalf("好友查询应为 200，实际 %d: %s", code, body)
	}
	if payload.UID != bob || payload.Online || payload.State != presenceStateOffline {
		t.Fatalf("未连接时状态不对：%+v", payload)
	}
	if payload.LastSeenAt <= 0 {
		t.Fatalf("登录过的人 last_seen_at 不该是 0：%+v", payload)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil || len(raw) != 4 {
		t.Fatalf("响应字段必须恰好是契约里的 4 个，实际 %v (%s)", raw, body)
	}

	// 已有单聊 → 200（不需要是好友）
	if _, _, err := e.store.SendMessage(t.Context(), C2CID(alice, carol), alice, "d", "seed", 1, "打个招呼"); err != nil {
		t.Fatal(err)
	}
	code, payload, body = e.getOnline(carolTok, carolDev, alice)
	if code != http.StatusOK || payload.UID != alice || payload.State == "" {
		t.Fatalf("有单聊的双方应可互查，实际 %d %+v %s", code, payload, body)
	}
	if code, _, _ := e.getOnline(aliceTok, aliceDev, carol); code != http.StatusOK {
		t.Fatalf("单聊是双向的，反向也应 200，实际 %d", code)
	}
}

// ─── 连接聚合 / 断开 / 心跳 ──────────────────────────────

func TestOnlineStatusAggregatesConnectionsAndTracksDisconnect(t *testing.T) {
	e := newPresenceEnv(t)
	alice, aliceTok, aliceDev := e.user("alice", "fp-alice")
	bob, bobTok, bobDev := e.user("bob", "fp-bob")
	e.befriend(alice, bob)

	conn1 := e.dial(bobTok, bobDev)
	conn2 := e.dial(bobTok, bobDev)
	waitFor(t, "两条连接都注册上", func() bool { return len(e.clientsOf(bob)) == 2 })
	waitFor(t, "bob 在线", func() bool {
		_, p, _ := e.getOnline(aliceTok, aliceDev, bob)
		return p.Online && p.State == presenceStateOnline
	})

	// 一条连接心跳过期，另一条仍然有效 → 账号依然在线（任一有效即在线）
	clients := e.clientsOf(bob)
	expired := time.Now().Add(-2 * e.srv.presenceWindow()).UnixMilli()
	clients[0].lastActive.Store(expired)
	if _, p, _ := e.getOnline(aliceTok, aliceDev, bob); !p.Online {
		t.Fatal("还有一条有效连接时不该判离线")
	}

	// 两条都过期（连接还挂着）→ 转离线，不必等 TCP 断
	clients[1].lastActive.Store(expired)
	waitFor(t, "心跳过期转离线", func() bool {
		_, p, _ := e.getOnline(aliceTok, aliceDev, bob)
		return !p.Online && p.State == presenceStateOffline
	})

	// 补一帧心跳 → 立刻回到在线
	if err := conn1.WriteMessage(websocket.TextMessage, []byte(`{"cmd":1002,"seq":1}`)); err != nil {
		t.Fatalf("发心跳失败: %v", err)
	}
	waitFor(t, "心跳刷新回到在线", func() bool {
		_, p, _ := e.getOnline(aliceTok, aliceDev, bob)
		return p.Online && p.State == presenceStateOnline
	})

	// 断线 → 离线，并且 last_seen_at 有值
	_ = conn1.Close()
	_ = conn2.Close()
	waitFor(t, "断线后没有连接", func() bool { return len(e.clientsOf(bob)) == 0 })
	waitFor(t, "断线转离线", func() bool {
		code, p, _ := e.getOnline(aliceTok, aliceDev, bob)
		return code == http.StatusOK && !p.Online && p.State == presenceStateOffline && p.LastSeenAt > 0
	})
}

// TestOnlineStatusHeartbeatWindow 用真实时间验证窗口本身：
// 连上之后什么都不发，超过窗口就该变离线；窗口大小由 presenceTTL 注入。
func TestOnlineStatusHeartbeatWindow(t *testing.T) {
	e := newPresenceEnv(t)
	e.srv.presenceTTL = time.Second
	alice, aliceTok, aliceDev := e.user("alice", "fp-alice")
	bob, bobTok, bobDev := e.user("bob", "fp-bob")
	e.befriend(alice, bob)

	e.dial(bobTok, bobDev)
	waitFor(t, "bob 刚连上应在线", func() bool {
		_, p, _ := e.getOnline(aliceTok, aliceDev, bob)
		return p.Online
	})
	waitFor(t, "静默超过窗口后转离线", func() bool {
		_, p, _ := e.getOnline(aliceTok, aliceDev, bob)
		return !p.Online && p.State == presenceStateOffline
	})
}
