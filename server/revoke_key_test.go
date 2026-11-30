package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

const testAdminToken = "adm_test_token"

// newAdminTestServer 起一个带管理令牌的测试服务：
// 撤销接口要过 adminGuard，没有令牌的实例测不了 401 以外的路径。
func newAdminTestServer(t *testing.T) (*httptest.Server, *Store, *Hub) {
	t.Helper()
	store, err := OpenStore(filepath.Join(t.TempDir(), "test.db"), 3)
	if err != nil {
		t.Fatalf("打开数据库失败: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	hub := NewHub()
	s := &Server{
		store:      store,
		hub:        hub,
		adminToken: testAdminToken,
		startedAt:  time.Now(),
	}
	ts := httptest.NewServer(s.routes())
	t.Cleanup(ts.Close)
	return ts, store, hub
}

// adminCall 发一个管理接口请求，返回 HTTP 状态码和 JSON。
func adminCall(t *testing.T, method, url, body, token string) (int, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set(adminTokenHeader, token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

// userCall 发一个普通用户接口请求，返回 HTTP 状态码和 JSON。
func userCall(t *testing.T, method, url, body, token, device string) (int, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("X-Device-Id", device)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func waitOnline(t *testing.T, hub *Hub, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if hub.OnlineCount() == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("在线连接数 = %d，期望 %d", hub.OnlineCount(), want)
}

// readUntilClosed 读到连接出错为止。允许先收到 3008 掉线帧，
// 但不允许一直挂着 —— 撤销必须真的把连接断掉。
func readUntilClosed(t *testing.T, conn *websocket.Conn) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			return
		}
		var f Frame
		if json.Unmarshal(data, &f) == nil && f.Cmd == PushKick {
			continue
		}
	}
}

// TestAdminRemoveAccessKeyRevokesEverything 覆盖主路径：
// 在线账号被撤销后旧 token 401、旧密钥登不进、WS 断开，
// 而对方仍能收发、仍能读历史消息。
func TestAdminRemoveAccessKeyRevokesEverything(t *testing.T) {
	ts, store, hub := newAdminTestServer(t)
	ctx := t.Context()

	keyA, _, uidA, err := store.CreateAccessKey(ctx, "alice")
	if err != nil {
		t.Fatal(err)
	}
	keyB, _, uidB, err := store.CreateAccessKey(ctx, "bob")
	if err != nil {
		t.Fatal(err)
	}
	tokA, devA := mustLogin(t, ts.URL, keyA, "", "fp-a")
	tokB, devB := mustLogin(t, ts.URL, keyB, "", "fp-b")

	cid := C2CID(uidA, uidB)
	if _, _, err := store.SendMessage(ctx, cid, uidA, devA, "before-revoke", 1, "你好"); err != nil {
		t.Fatal(err)
	}

	// alice 开一条长连接，撤销要立刻把它断掉。
	wsURL := strings.Replace(ts.URL, "http://", "ws://", 1) +
		"/ws?token=" + tokA + "&device_id=" + devA
	connA, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("连接 WS 失败: %v", err)
	}
	defer connA.Close()
	waitOnline(t, hub, 1)

	var epochBefore int64
	if err := store.db.QueryRowContext(ctx,
		`SELECT session_epoch FROM users WHERE uid = ?`, uidA).Scan(&epochBefore); err != nil {
		t.Fatal(err)
	}

	// 无权限：没有管理令牌（以及令牌不对）都要 401。
	status, body := adminCall(t, "POST", ts.URL+"/admin/api/revoke",
		fmt.Sprintf(`{"uid":%d}`, uidA), "")
	if status != http.StatusUnauthorized || body["code"] != float64(3001) {
		t.Fatalf("无管理令牌 = %d %v", status, body)
	}
	status, _ = adminCall(t, "POST", ts.URL+"/admin/api/revoke",
		fmt.Sprintf(`{"uid":%d}`, uidA), "wrong-token")
	if status != http.StatusUnauthorized {
		t.Fatalf("错误管理令牌 = %d", status)
	}

	// 账号不存在：要明确 404，不能是 500。
	status, body = adminCall(t, "POST", ts.URL+"/admin/api/revoke",
		`{"uid":999999}`, testAdminToken)
	if status != http.StatusNotFound || body["code"] != float64(4002) {
		t.Fatalf("无效 UID = %d %v", status, body)
	}

	// 成功。
	status, body = adminCall(t, "POST", ts.URL+"/admin/api/revoke",
		fmt.Sprintf(`{"uid":%d}`, uidA), testAdminToken)
	if status != http.StatusOK || body["ok"] != true {
		t.Fatalf("移除密钥 = %d %v", status, body)
	}
	if body["uid"] != float64(uidA) || body["result"] != "removed" {
		t.Fatalf("移除密钥响应字段不对: %v", body)
	}
	if body["kicked"] != float64(1) {
		t.Fatalf("应踢掉 1 条在线连接，实际 %v", body["kicked"])
	}

	// 库里：key_hash 是占位值（不是旧密钥的 hash），status=2，纪元 +1。
	var keyHash string
	var statusDB int
	var epochAfter int64
	if err := store.db.QueryRowContext(ctx,
		`SELECT key_hash, status, session_epoch FROM users WHERE uid = ?`, uidA).
		Scan(&keyHash, &statusDB, &epochAfter); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(keyHash, removedKeyPrefix) {
		t.Fatalf("key_hash 未换成占位值: %s", keyHash)
	}
	if keyHash == hashKey(keyA) {
		t.Fatal("占位值不能等于旧密钥的 hash")
	}
	if strings.Contains(keyHash, normalizeKey(keyA)) {
		t.Fatal("占位值不能包含旧密钥")
	}
	if statusDB != 2 || epochAfter != epochBefore+1 {
		t.Fatalf("status=%d epoch=%d（之前 %d）", statusDB, epochAfter, epochBefore)
	}

	// WS 命令的门：撤销后旧连接的 sessionCurrent 必须自己判死，
	// 不能只靠 hub 把它关掉（CLI / 另一个进程改库时没有 hub 这条路）。
	stale := &Client{
		uid:    uidA,
		device: devA,
		session: &claims{
			UID: uidA, Dev: devA, Exp: time.Now().Add(time.Hour).Unix(), Epoch: epochBefore,
		},
		srv:  &Server{store: store},
		send: make(chan []byte, 4),
	}
	if stale.sessionCurrent() {
		t.Fatal("撤销后旧 WS 会话仍被视为有效")
	}

	// 旧 token 立刻失效：401。
	status, body = userCall(t, "GET", ts.URL+"/api/me", "", tokA, devA)
	if status != http.StatusUnauthorized || body["uid"] != nil {
		t.Fatalf("撤销后旧 token 仍可用: %d %v", status, body)
	}

	// 旧密钥不能再登录（hash 已不在库里，登录查不到这一行）。
	r := login(t, ts.URL, keyA, "", "fp-a2")
	if r["token"] != nil && r["token"] != "" {
		t.Fatalf("撤销后旧密钥仍能登录: %v", r)
	}

	// WS 立刻断开。
	readUntilClosed(t, connA)
	waitOnline(t, hub, 0)

	// 撤销后 WS 上的命令也不能再生效：连接已断，消息数不变。
	_ = connA.WriteJSON(Frame{Cmd: CmdSend, Seq: 9, Data: mustJSON(map[string]any{
		"cid": cid, "client_msg_id": "after-revoke", "content": "还能发吗",
	})})
	time.Sleep(50 * time.Millisecond)
	var msgs int
	if err := store.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM messages WHERE conversation_id = ?`, cid).Scan(&msgs); err != nil {
		t.Fatal(err)
	}
	if msgs != 1 {
		t.Fatalf("撤销后不应再写入消息，消息数 = %d", msgs)
	}

	// 另一个账号继续正常收发，历史消息还在。
	status, body = userCall(t, "GET", ts.URL+"/api/me", "", tokB, devB)
	if status != http.StatusOK || body["uid"] != float64(uidB) {
		t.Fatalf("另一账号被误伤: %d %v", status, body)
	}
	status, body = userCall(t, "GET",
		ts.URL+"/api/conversations/"+cid+"/messages?after_seq=0", "", tokB, devB)
	if status != http.StatusOK {
		t.Fatalf("撤销后对方读历史失败: %d %v", status, body)
	}
	list, _ := body["messages"].([]any)
	if len(list) != 1 {
		t.Fatalf("历史消息应保留 1 条，实际 %d: %v", len(list), body)
	}
	if _, _, err := store.SendMessage(ctx, cid, uidB, devB, "after-revoke-b", 1, "我还在"); err != nil {
		t.Fatalf("另一账号继续发消息失败: %v", err)
	}

	// 重复请求：明确的 409，不是 500。
	status, body = adminCall(t, "POST", ts.URL+"/admin/api/revoke",
		fmt.Sprintf(`{"uid":%d}`, uidA), testAdminToken)
	if status != http.StatusConflict || body["code"] != float64(4005) {
		t.Fatalf("重复移除 = %d %v", status, body)
	}
}

// TestRemoveAccessKeyFromAnotherProcess 模拟 CLI / 另一个进程直接改库：
// 没有 hub 主动踢人，已打开的 WS 也必须在下一次读到帧时察觉并断开。
func TestRemoveAccessKeyFromAnotherProcess(t *testing.T) {
	ts, store, hub := newAdminTestServer(t)
	ctx := t.Context()

	keyA, aliasA, uidA, err := store.CreateAccessKey(ctx, "cli-case")
	if err != nil {
		t.Fatal(err)
	}
	_, _, uidB, err := store.CreateAccessKey(ctx, "cli-peer")
	if err != nil {
		t.Fatal(err)
	}
	tokA, devA := mustLogin(t, ts.URL, keyA, "", "fp-cli")
	cid := C2CID(uidA, uidB)

	wsURL := strings.Replace(ts.URL, "http://", "ws://", 1) +
		"/ws?token=" + tokA + "&device_id=" + devA
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	waitOnline(t, hub, 1)

	// 等同于 `loom -revoke alias`：只写库，不经过服务进程的 hub。
	if _, err := store.RemoveAccessKey(ctx, aliasA); err != nil {
		t.Fatal(err)
	}
	if hub.OnlineCount() != 1 {
		t.Fatal("存储层不该替服务进程关连接")
	}

	// 客户端再发一个发消息帧：readLoop 先过 sessionCurrent，然后自己断开，
	// 帧不会进 dispatch。
	if err := conn.WriteJSON(Frame{Cmd: CmdSend, Seq: 1, Data: mustJSON(map[string]any{
		"cid": cid, "client_msg_id": "cli-after-revoke", "content": "还能发吗",
	})}); err != nil {
		t.Fatalf("写帧失败（连接应还未被服务端断开）: %v", err)
	}
	readUntilClosed(t, conn)
	waitOnline(t, hub, 0)

	var msgs int
	if err := store.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM messages WHERE conversation_id = ?`, cid).Scan(&msgs); err != nil {
		t.Fatal(err)
	}
	if msgs != 0 {
		t.Fatalf("撤销后的旧连接不该还能发消息，实际 %d", msgs)
	}
}

// TestRemoveAccessKeyUnactivatedKey 未激活（status=0、从没登录过）的密钥也能移除。
func TestRemoveAccessKeyUnactivatedKey(t *testing.T) {
	ts, store, _ := newAdminTestServer(t)
	ctx := t.Context()

	key, alias, uid, err := store.CreateAccessKey(ctx, "never-used")
	if err != nil {
		t.Fatal(err)
	}
	var status int
	if err := store.db.QueryRowContext(ctx,
		`SELECT status FROM users WHERE uid = ?`, uid).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != 0 {
		t.Fatalf("前置条件错误：新密钥应为未激活，实际 status=%d", status)
	}

	u, err := store.RemoveAccessKey(ctx, alias)
	if err != nil {
		t.Fatalf("未激活密钥应可移除: %v", err)
	}
	if u.UID != uid || u.Alias != alias {
		t.Fatalf("返回目标不对: %+v", u)
	}
	if r := login(t, ts.URL, key, "", "fp-never"); r["token"] != nil && r["token"] != "" {
		t.Fatalf("移除后旧密钥仍能登录: %v", r)
	}
	if _, err := store.RemoveAccessKey(ctx, alias); err != ErrAccessKeyRemoved {
		t.Fatalf("重复移除应返回 ErrAccessKeyRemoved，实际 %v", err)
	}
}

// TestRemoveAccessKeyLegacyRows 老库升级：老版本 -revoke 只改了 status，
// key_hash 还是真的。这种行要能补做一次清理，且不能撞坏 UNIQUE 约束。
func TestRemoveAccessKeyLegacyRows(t *testing.T) {
	ctx := t.Context()
	store, err := OpenStore(filepath.Join(t.TempDir(), "legacy.db"), 3)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	key, alias, uid, err := store.CreateAccessKey(ctx, "legacy")
	if err != nil {
		t.Fatal(err)
	}
	// 模拟旧版本撤销：status=2，key_hash 保持真实值，纪元不动。
	if _, err := store.db.ExecContext(ctx,
		`UPDATE users SET status = 2 WHERE uid = ?`, uid); err != nil {
		t.Fatal(err)
	}
	var before string
	if err := store.db.QueryRowContext(ctx,
		`SELECT key_hash FROM users WHERE uid = ?`, uid).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if before != hashKey(key) || isRemovedKeyHash(before) {
		t.Fatalf("前置条件错误: %s", before)
	}

	if _, err := store.RemoveAccessKey(ctx, alias); err != nil {
		t.Fatalf("老库行应能补做移除: %v", err)
	}
	var after string
	var st int
	var epoch int64
	if err := store.db.QueryRowContext(ctx,
		`SELECT key_hash, status, session_epoch FROM users WHERE uid = ?`, uid).
		Scan(&after, &st, &epoch); err != nil {
		t.Fatal(err)
	}
	if !isRemovedKeyHash(after) || st != 2 || epoch < 1 {
		t.Fatalf("补做结果不对: hash=%s status=%d epoch=%d", after, st, epoch)
	}
	// 唯一约束仍然有效：还能继续建新账号。
	if _, _, _, err := store.CreateAccessKey(ctx, "fresh"); err != nil {
		t.Fatalf("移除后唯一约束被破坏: %v", err)
	}
	// 老行补做后再来一次，必须是"已经移除过"。
	if _, err := store.RemoveAccessKey(ctx, alias); err != ErrAccessKeyRemoved {
		t.Fatalf("重复移除应返回 ErrAccessKeyRemoved，实际 %v", err)
	}
	// 旧签名入口走同一份逻辑。
	if err := store.RevokeKey(ctx, alias); err != ErrAccessKeyRemoved {
		t.Fatalf("RevokeKey 应复用 RemoveAccessKey，实际 %v", err)
	}
}

// auditCapture 收集 slog 记录，用来断言审计日志只含允许的字段。
type auditCapture struct {
	mu      sync.Mutex
	records []slog.Record
}

func (h *auditCapture) Enabled(context.Context, slog.Level) bool { return true }
func (h *auditCapture) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	h.records = append(h.records, r.Clone())
	h.mu.Unlock()
	return nil
}
func (h *auditCapture) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *auditCapture) WithGroup(string) slog.Handler      { return h }

func (h *auditCapture) auditRecords() []slog.Record {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]slog.Record, 0, len(h.records))
	for _, r := range h.records {
		if r.Message == "admin audit" {
			out = append(out, r)
		}
	}
	return out
}

// TestAdminRevokeAuditFields 审计日志只记时间、动作、目标别名、结果；
// 密钥 / token 一个字都不能进去。
func TestAdminRevokeAuditFields(t *testing.T) {
	ts, store, _ := newAdminTestServer(t)
	key, _, uid, err := store.CreateAccessKey(t.Context(), "audited")
	if err != nil {
		t.Fatal(err)
	}

	capture := &auditCapture{}
	old := slog.Default()
	slog.SetDefault(slog.New(capture))
	t.Cleanup(func() { slog.SetDefault(old) })

	adminCall(t, "POST", ts.URL+"/admin/api/revoke",
		fmt.Sprintf(`{"uid":%d}`, uid), testAdminToken)
	adminCall(t, "POST", ts.URL+"/admin/api/revoke",
		fmt.Sprintf(`{"uid":%d}`, uid), testAdminToken)
	adminCall(t, "POST", ts.URL+"/admin/api/revoke",
		`{"uid":999999}`, testAdminToken)

	records := capture.auditRecords()
	if len(records) != 3 {
		t.Fatalf("审计记录数 = %d，期望 3", len(records))
	}
	wantResults := []string{"removed", "already_removed", "not_found"}
	for i, rec := range records {
		if rec.Time.IsZero() {
			t.Fatal("审计记录缺时间")
		}
		attrs := map[string]string{}
		rec.Attrs(func(a slog.Attr) bool {
			attrs[a.Key] = a.Value.String()
			return true
		})
		if len(attrs) != 3 || attrs["action"] != "remove_access_key" ||
			attrs["result"] != wantResults[i] {
			t.Fatalf("审计字段不对: %v", attrs)
		}
		if i < 2 && attrs["target"] != strconv.FormatInt(uid, 10) {
			t.Fatalf("审计目标 UID 不对: %v", attrs)
		}
		for k, v := range attrs {
			if strings.Contains(strings.ToLower(k), "key") || strings.Contains(strings.ToLower(k), "token") {
				t.Fatalf("审计日志出现凭据字段 %q", k)
			}
			if strings.Contains(v, key) || strings.Contains(v, "LOOM-") {
				t.Fatalf("审计日志出现密钥: %v", attrs)
			}
		}
	}
}

// TestAdminPageRemoveKeyControl 管理台页面确实挂了按钮、确认文案和接口调用，
// 并且用户表接口返回的字段和页面消费的一致。
func TestAdminPageRemoveKeyControl(t *testing.T) {
	page := string(adminHTML)
	for _, want := range []string{
		"移除访问密钥",
		"旧密钥和现有登录会失效，聊天记录与账户历史保留",
		"api('revoke'",
		"u.custom_id",
		"uid: u.uid",
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("admin.html 缺少 %q", want)
		}
	}

	ts, store, _ := newAdminTestServer(t)
	_, _, uid, err := store.CreateAccessKey(t.Context(), "listed")
	if err != nil {
		t.Fatal(err)
	}
	status, body := adminCall(t, "GET", ts.URL+"/admin/api/users", "", testAdminToken)
	if status != http.StatusOK {
		t.Fatalf("用户表 = %d", status)
	}
	list, _ := body["users"].([]any)
	if len(list) != 1 {
		t.Fatalf("用户表行数 = %d", len(list))
	}
	row, _ := list[0].(map[string]any)
	if row["uid"] != float64(uid) || row["custom_id"] != "" || row["alias"] != nil ||
		row["display_name"] != "listed" || row["status"] != float64(0) {
		t.Fatalf("用户表字段与页面不一致: %v", row)
	}

	code, _ := adminCall(t, "POST", ts.URL+"/admin/api/revoke",
		fmt.Sprintf(`{"uid":%d}`, uid), testAdminToken)
	if code != http.StatusOK {
		t.Fatalf("移除密钥 = %d", code)
	}
	code, body = adminCall(t, "GET", ts.URL+"/admin/api/users", "", testAdminToken)
	list, _ = body["users"].([]any)
	if code != http.StatusOK || len(list) != 0 {
		t.Fatalf("已吊销账号仍显示在用户表: %d %v", code, list)
	}
}
