package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestPrivateMessagingHandlers(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "test.db"), 3)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	_, _, sender, err := store.CreateAccessKey(t.Context(), "sender")
	if err != nil {
		t.Fatal(err)
	}
	_, alias, receiver, err := store.CreateAccessKey(t.Context(), "receiver")
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store, hub: NewHub()}
	resolve := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/peers/resolve", strings.NewReader(
		fmt.Sprintf(`{"alias":%q}`, alias),
	))
	s.handleResolve(resolve, req.WithContext(context.WithValue(req.Context(), ctxUID, sender)))
	if resolve.Code != http.StatusOK {
		t.Fatalf("resolve status = %d: %s", resolve.Code, resolve.Body.String())
	}
	cid := C2CID(sender, receiver)
	client := &Client{srv: s, hub: s.hub, uid: sender, send: make(chan []byte, 1)}
	payload, err := json.Marshal(map[string]any{
		"cid": cid, "client_msg_id": "test-first-msg", "content": "hello",
	})
	if err != nil {
		t.Fatal(err)
	}
	client.dispatch(Frame{Cmd: CmdSend, Seq: 1, Data: payload})
	select {
	case ack := <-client.send:
		var frame Frame
		if err := json.Unmarshal(ack, &frame); err != nil || frame.Code != 0 {
			t.Fatalf("send ack = %s, err = %v", ack, err)
		}
	default:
		t.Fatal("send returned no ack")
	}
	history := httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/conversations/"+cid+"/messages?after_seq=0", nil)
	req.SetPathValue("cid", cid)
	s.handleMessages(history, req.WithContext(context.WithValue(req.Context(), ctxUID, receiver)))
	var page struct {
		Messages []Message `json:"messages"`
	}
	if err := json.Unmarshal(history.Body.Bytes(), &page); err != nil ||
		history.Code != http.StatusOK || len(page.Messages) != 1 || page.Messages[0].Content != "hello" {
		t.Fatalf("history status = %d, body = %s, err = %v", history.Code, history.Body.String(), err)
	}
}

// TestStickerMessageRoundTrip 验证表情消息（kind=2 + sticker 元数据）能原样落库并读回。
//
// 服务端对非文本消息只要求 file_id，不解析 sticker 等未知字段，也不新增 kind/表/接口。
// 这个测试兜住「新客户端发表情、老客户端按普通图显示」这条跨端契约的服务端半边。
func TestStickerMessageRoundTrip(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "test.db"), 3)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	_, _, sender, err := store.CreateAccessKey(t.Context(), "sender")
	if err != nil {
		t.Fatal(err)
	}
	_, alias, receiver, err := store.CreateAccessKey(t.Context(), "receiver")
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store, hub: NewHub()}
	resolve := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/peers/resolve", strings.NewReader(
		fmt.Sprintf(`{"alias":%q}`, alias),
	))
	s.handleResolve(resolve, req.WithContext(context.WithValue(req.Context(), ctxUID, sender)))
	if resolve.Code != http.StatusOK {
		t.Fatalf("resolve status = %d: %s", resolve.Code, resolve.Body.String())
	}
	cid := C2CID(sender, receiver)
	client := &Client{srv: s, hub: s.hub, uid: sender, send: make(chan []byte, 1)}

	// 服务端要求「非文本消息引用的 file_id 必须是发送者能读的附件」，
	// 所以先落一条 sender 上传的文件记录，再发引用它的表情消息。
	const fileID = "f_0123456789abcdef"
	if _, err := store.db.ExecContext(context.Background(),
		`INSERT INTO files(id, md5, size, mime, uploader_uid, created_at) VALUES(?,?,?,?,?,?)`,
		fileID, "d41d8cd98f00b204e9800998ecf8427e", 123, "image/gif", sender, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}

	stickerContent := `{"file_id":"` + fileID + `","size":123,"name":"在听.gif","width":320,"height":320,"sticker":true,"sticker_name":"在听","sticker_desc":"侧耳倾听","at":[]}`
	payload, err := json.Marshal(map[string]any{
		"cid": cid, "client_msg_id": "sticker-1", "kind": 2, "content": stickerContent,
	})
	if err != nil {
		t.Fatal(err)
	}
	client.dispatch(Frame{Cmd: CmdSend, Seq: 1, Data: payload})
	select {
	case ack := <-client.send:
		var frame Frame
		if err := json.Unmarshal(ack, &frame); err != nil || frame.Code != 0 {
			t.Fatalf("send ack = %s, err = %v", ack, err)
		}
	default:
		t.Fatal("send returned no ack")
	}
	history := httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/conversations/"+cid+"/messages?after_seq=0", nil)
	req.SetPathValue("cid", cid)
	s.handleMessages(history, req.WithContext(context.WithValue(req.Context(), ctxUID, receiver)))
	var page struct {
		Messages []Message `json:"messages"`
	}
	if err := json.Unmarshal(history.Body.Bytes(), &page); err != nil ||
		history.Code != http.StatusOK || len(page.Messages) != 1 {
		t.Fatalf("history status = %d, body = %s, err = %v", history.Code, history.Body.String(), err)
	}
	if page.Messages[0].Kind != 2 || page.Messages[0].Content != stickerContent {
		t.Fatalf("sticker content 被改动：kind=%d content=%q", page.Messages[0].Kind, page.Messages[0].Content)
	}
}

// TestMain 让测试用独立的临时数据库
func newTestServer(t *testing.T) (*httptest.Server, *Store, *Hub) {
	t.Helper()
	dir := t.TempDir()
	store, err := OpenStore(filepath.Join(dir, "test.db"), 3)
	if err != nil {
		t.Fatalf("打开数据库失败: %v", err)
	}
	t.Cleanup(func() { store.Close() })

	hub := NewHub()
	s := &Server{store: store, hub: hub}
	ts := httptest.NewServer(s.routes())
	t.Cleanup(ts.Close)
	return ts, store, hub
}

func doJSON(t *testing.T, method, url, body string, headers map[string]string) map[string]any {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return out
}

// login 模拟客户端登录：key + 已有 device_id（可空）+ 设备指纹
func login(t *testing.T, base, key, deviceID, deviceFP string) map[string]any {
	t.Helper()
	return doJSON(t, "POST", base+"/api/auth/login",
		fmt.Sprintf(`{"key":%q,"device_uuid":%q,"device_fp":%q,"device_name":"测试机","platform":"linux"}`,
			key, deviceID, deviceFP), nil)
}

func mustLogin(t *testing.T, base, key, deviceID, deviceFP string) (string, string) {
	t.Helper()
	r := login(t, base, key, deviceID, deviceFP)
	tok, _ := r["token"].(string)
	dev, _ := r["device_id"].(string)
	if tok == "" {
		t.Fatalf("登录失败: %v", r)
	}
	return tok, dev
}

// ─── 认证：密钥 + 设备双向绑定 ────────────────────────────

func TestLoginBindsDevice(t *testing.T) {
	ts, store, _ := newTestServer(t)
	ctx := t.Context()

	key, alias, _, err := store.CreateAccessKey(ctx, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(key, "LOOM-") || len(alias) != 4 {
		t.Fatalf("密钥或别名格式异常: key=%s alias=%s", key, alias)
	}

	// 首次登录 → 绑定成功
	r := login(t, ts.URL, key, "", "fp-device-A")
	if r["token"] == nil {
		t.Fatalf("首次登录应成功，实际: %v", r)
	}

	// M1：换设备不再被拒，而是分配新设备（默认上限 3 台）
	r = login(t, ts.URL, key, "", "fp-device-B")
	if r["token"] == nil {
		t.Fatalf("多设备模式下换设备应放行，实际: %v", r)
	}
	if r["device_id"] == r["device_id"] && r["device_id"] == "" {
		t.Fatalf("应分配 device_id")
	}

	// 同一设备 → 成功，且密钥大小写/连字符不敏感
	weird := strings.ToLower(strings.ReplaceAll(key, "-", ""))
	r = login(t, ts.URL, weird, "", "fp-device-A")
	if r["token"] == nil {
		t.Fatalf("同设备重复登录应成功，实际: %v", r)
	}
}

func TestTokenDeviceMustMatch(t *testing.T) {
	ts, store, _ := newTestServer(t)
	ctx := t.Context()

	key, _, _, _ := store.CreateAccessKey(ctx, "bob")
	tok, devID := mustLogin(t, ts.URL, key, "", "fp-device-X")

	// 正确设备
	r := doJSON(t, "GET", ts.URL+"/api/me", "",
		map[string]string{"Authorization": "Bearer " + tok, "X-Device-Id": devID})
	if r["code"] != nil {
		t.Fatalf("设备匹配却失败: %v", r)
	}

	// 错误设备 —— token 被拷走的场景
	r = doJSON(t, "GET", ts.URL+"/api/me", "",
		map[string]string{"Authorization": "Bearer " + tok, "X-Device-Id": "device-Y"})
	if r["code"] != float64(2003) {
		t.Fatalf("设备不匹配应被拒(2003)，实际: %v", r)
	}
}

func TestRevokedKey(t *testing.T) {
	ts, store, _ := newTestServer(t)
	ctx := t.Context()

	key, alias, _, _ := store.CreateAccessKey(ctx, "carol")
	if err := store.RevokeKey(ctx, alias); err != nil {
		t.Fatal(err)
	}
	r := login(t, ts.URL, key, "", "fp-device-Z")
	// 新撤销语义会把 key_hash 换成占位值，登录按 hash 查不到这一行，
	// 所以是 3001（密钥无效）而不是旧版的 3002（已被吊销）。
	// 这里只认"发不出 token"；具体错误码留给客户端做文案。
	if tok, _ := r["token"].(string); tok != "" {
		t.Fatalf("吊销的密钥仍能登录: %v", r)
	}
	if r["code"] != float64(3001) && r["code"] != float64(3002) {
		t.Fatalf("吊销的密钥应被拒，实际: %v", r)
	}
}

// 单位置：一把密钥同一时刻只保持一个登录。
//
//	同设备再登录 → device_id 不变，旧 token 立刻失效
//	换设备登录   → 接管，旧 token 失效，设备数仍然是 1
func TestSinglePositionTakeover(t *testing.T) {
	ts, store, _ := newTestServer(t)
	key, _, _, _ := store.CreateAccessKey(t.Context(), "single")

	tokA, devA := mustLogin(t, ts.URL, key, "", "fp-1")
	if devA == "" {
		t.Fatal("首次登录应下发 device_id")
	}

	// 同一台设备再登录：设备不变，token 换代
	tokA2, devA2 := mustLogin(t, ts.URL, key, devA, "fp-1")
	if devA2 != devA {
		t.Fatalf("同一指纹应复用设备 %s，实际 %s", devA, devA2)
	}
	if tokA2 == "" {
		t.Fatal("同设备重新登录应拿到 token")
	}
	// 同一台设备上的多个客户端共用一个登录位置：
	// 不能互相踢，否则 Loom 本体和两个 dsh 插件会登一个死一个。
	if r := doJSON(t, "GET", ts.URL+"/api/me", "",
		map[string]string{"Authorization": "Bearer " + tokA, "X-Device-Id": devA}); r["uid"] == nil {
		t.Fatalf("同设备重新登录不该踢掉本机其他客户端，实际: %v", r)
	}

	// 换设备：接管
	r := login(t, ts.URL, key, "", "fp-2")
	tokB, _ := r["token"].(string)
	devB, _ := r["device_id"].(string)
	if tokB == "" {
		t.Fatalf("换设备登录应放行并接管，实际: %v", r)
	}
	if devB == devA {
		t.Fatal("不同指纹不该复用同一 device_id")
	}
	if r["device_count"] != float64(1) {
		t.Fatalf("单位置下设备数应恒为 1，实际: %v", r["device_count"])
	}
	if r2 := doJSON(t, "GET", ts.URL+"/api/me", "",
		map[string]string{"Authorization": "Bearer " + tokA2, "X-Device-Id": devA2}); r2["code"] != float64(2004) {
		t.Fatalf("被接管后旧 token 应失效(2004)，实际: %v", r2)
	}
	if r3 := doJSON(t, "GET", ts.URL+"/api/me", "",
		map[string]string{"Authorization": "Bearer " + tokB, "X-Device-Id": devB}); r3["uid"] == nil {
		t.Fatalf("新设备 token 应可用，实际: %v", r3)
	}
}

// ─── 消息：幂等 / seq / 推送 ──────────────────────────────

func TestMessageIdempotentAndSeq(t *testing.T) {
	ts, store, _ := newTestServer(t)
	ctx := t.Context()

	keyA, aliasA, uidA, _ := store.CreateAccessKey(ctx, "alice")
	keyB, aliasB, uidB, _ := store.CreateAccessKey(ctx, "bob")

	tokA, devA := mustLogin(t, ts.URL, keyA, "", "fp-dev-a")
	tokB, devB := mustLogin(t, ts.URL, keyB, "", "fp-dev-b")

	// 别名寻址：显示名不参与
	r := doJSON(t, "POST", ts.URL+"/api/peers/resolve",
		fmt.Sprintf(`{"alias":"@%s"}`, aliasB),
		map[string]string{"Authorization": "Bearer " + tokA, "X-Device-Id": devA})
	if r["uid"] != float64(uidB) {
		t.Fatalf("别名解析失败: %v", r)
	}
	_ = aliasA

	cid := C2CID(uidA, uidB)

	// bob 连上 WS 收推送
	wsURL := strings.Replace(ts.URL, "http://", "ws://", 1) +
		"/ws?token=" + tokB + "&device_id=" + devB
	connB, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("bob 连接 WS 失败: %v", err)
	}
	defer connB.Close()

	pushed := make(chan Message, 16)
	go func() {
		for {
			_, data, err := connB.ReadMessage()
			if err != nil {
				close(pushed)
				return
			}
			var f Frame
			if json.Unmarshal(data, &f) != nil {
				continue
			}
			if f.Cmd == PushNewMessage {
				var m Message
				if json.Unmarshal(f.Data, &m) == nil {
					pushed <- m
				}
			}
		}
	}()

	// alice 连上 WS 发消息
	wsURL_A := strings.Replace(ts.URL, "http://", "ws://", 1) +
		"/ws?token=" + tokA + "&device_id=" + devA
	connA, _, err := websocket.DefaultDialer.Dial(wsURL_A, nil)
	if err != nil {
		t.Fatalf("alice 连接 WS 失败: %v", err)
	}
	defer connA.Close()

	type sendCase struct {
		clientMsgID string
		text        string
	}
	cases := []sendCase{
		{"cm-1", "在吗"},
		{"cm-2", "帮我看个东西"},
		{"cm-2", "帮我看个东西"}, // 重发，必须被幂等吃掉
		{"cm-3", "收到回我"},
	}

	for i, c := range cases {
		frame := map[string]any{
			"cmd": CmdSend,
			"seq": i + 1,
			"data": map[string]any{
				"client_msg_id": c.clientMsgID,
				"cid":           cid,
				"content":       c.text,
			},
		}
		b, _ := json.Marshal(frame)
		if err := connA.WriteMessage(websocket.TextMessage, b); err != nil {
			t.Fatalf("发送失败: %v", err)
		}
		time.Sleep(80 * time.Millisecond)
	}

	// 校验服务端存储
	msgs, err := store.MessagesAfter(ctx, cid, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 3 {
		t.Fatalf("幂等失败：4 次发送应只落 3 条，实际 %d 条", len(msgs))
	}
	for i, m := range msgs {
		if m.Seq != int64(i+1) {
			t.Fatalf("seq 不连续：期望 %d，实际 %d", i+1, m.Seq)
		}
	}

	// 校验推送
	got := 0
	timeout := time.After(2 * time.Second)
	for got < 3 {
		select {
		case m, ok := <-pushed:
			if !ok {
				t.Fatalf("推送通道关闭，只收到 %d 条", got)
			}
			got++
			_ = m
		case <-timeout:
			t.Fatalf("推送超时，只收到 %d 条（期望 3）", got)
		}
	}
}

// ─── seq 原子性：并发发消息不能出重复 ─────────────────────

func TestSeqAtomicUnderConcurrency(t *testing.T) {
	_, store, _ := newTestServer(t)
	ctx := t.Context()

	_, _, uidA, _ := store.CreateAccessKey(ctx, "x")
	_, _, uidB, _ := store.CreateAccessKey(ctx, "y")
	cid := C2CID(uidA, uidB)

	const n = 50
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		go func(i int) {
			_, _, err := store.SendMessage(ctx, cid, uidA, "dev-test",
				fmt.Sprintf("cm-%d", i), 1, fmt.Sprintf("msg %d", i))
			errs <- err
		}(i)
	}
	for i := 0; i < n; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("并发发送失败: %v", err)
		}
	}

	msgs, err := store.MessagesAfter(ctx, cid, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != n {
		t.Fatalf("并发写入丢失：期望 %d 条，实际 %d 条", n, len(msgs))
	}
	seen := map[int64]bool{}
	for _, m := range msgs {
		if seen[m.Seq] {
			t.Fatalf("seq 重复！%d 出现了两次", m.Seq)
		}
		seen[m.Seq] = true
	}
	if len(seen) != n {
		t.Fatalf("seq 有空洞：期望 %d 个不同值，实际 %d", n, len(seen))
	}
}

// ─── 会话 ID 确定性 ──────────────────────────────────────

func TestC2CIDStable(t *testing.T) {
	if C2CID(1, 2) != C2CID(2, 1) {
		t.Fatal("A→B 和 B→A 必须得到同一个会话 ID")
	}
	if C2CID(1, 2) != "c2c_1_2" {
		t.Fatalf("格式不对: %s", C2CID(1, 2))
	}
}

// ─── peer 解析 ───────────────────────────────────────────

func TestParsePeer(t *testing.T) {
	cid := C2CID(3, 7)
	if p, ok := parsePeer(cid, 3); !ok || p != 7 {
		t.Fatalf("从 %s 里给 3 找对方应为 7，实际 %d", cid, p)
	}
	if p, ok := parsePeer(cid, 7); !ok || p != 3 {
		t.Fatalf("从 %s 里给 7 找对方应为 3，实际 %d", cid, p)
	}
	if _, ok := parsePeer(cid, 99); ok {
		t.Fatal("局外人不应解析出 peer")
	}
}

// ─── 设备指纹：重装自动恢复、换机拒绝 ────────────────────

// 同一台手机卸载重装：客户端 device_id 丢了，但指纹没变。
// M1 按指纹认设备，所以会**复用同一台设备**（不是分配新的）——
// 重装后沿用设备身份与推送路由。
func TestReinstallSameFingerprintRecovers(t *testing.T) {
	ts, store, _ := newTestServer(t)
	ctx := t.Context()

	key, _, _, _ := store.CreateAccessKey(ctx, "erin")

	r := login(t, ts.URL, key, "", "fp-pixel-7")
	dev1, _ := r["device_id"].(string)
	if dev1 == "" {
		t.Fatalf("首次登录应由服务端分配 device_id: %v", r)
	}

	// 正常再用：带 device_id
	r = login(t, ts.URL, key, dev1, "fp-pixel-7")
	if r["token"] == nil || r["device_id"] != dev1 {
		t.Fatalf("同一指纹再登录应复用同一设备，实际: %v", r)
	}

	// 卸载重装：device_id 丢了（传空），指纹仍相同
	r = login(t, ts.URL, key, "", "fp-pixel-7")
	dev2, _ := r["device_id"].(string)
	if r["token"] == nil {
		t.Fatalf("同指纹重装应自动恢复，实际: %v", r)
	}
	if dev2 != dev1 {
		t.Fatalf("同指纹应复用设备 %s，实际新建了 %s", dev1, dev2)
	}

	// 换一台手机：指纹不同 → 接管，同一把密钥还是只有一个登录位置
	r = login(t, ts.URL, key, "", "fp-iphone-15")
	if r["token"] == nil {
		t.Fatalf("换机登录应接管，实际: %v", r)
	}
	if r["device_id"] == dev1 {
		t.Fatal("不同指纹不该复用同一设备")
	}
	if r["device_count"] != float64(1) {
		t.Fatalf("单位置下设备数应恒为 1，实际: %v", r["device_count"])
	}
}

func TestMissingFingerprintRejected(t *testing.T) {
	ts, store, _ := newTestServer(t)
	key, _, _, _ := store.CreateAccessKey(t.Context(), "frank")
	r := login(t, ts.URL, key, "", "")
	if r["code"] != float64(1002) {
		t.Fatalf("缺指纹应被拒(1002)，实际: %v", r)
	}
}

// ─── 别人发来的新会话，接收方必须能在列表里看到 ─────────
//
// 这是个只有真发一条消息才会暴露的 bug：
// 原来 ListConversations 只查"我发过消息的会话"，
// 于是 B 发给 A 的第一条消息，A 的会话列表里根本不出现。

func TestInboundOnlyConversationAppears(t *testing.T) {
	_, store, _ := newTestServer(t)
	ctx := t.Context()

	_, _, uidA, _ := store.CreateAccessKey(ctx, "receiver")
	_, _, uidB, _ := store.CreateAccessKey(ctx, "sender")
	cid := C2CID(uidA, uidB)

	// B 单方面发给 A，A 从未发过任何消息
	if _, _, err := store.SendMessage(ctx, cid, uidB, "dev-test", "cm-in-1", 1, "在吗"); err != nil {
		t.Fatal(err)
	}

	listA, err := store.ListConversations(ctx, uidA)
	if err != nil {
		t.Fatal(err)
	}
	if len(listA) != 1 || listA[0].ID != cid {
		t.Fatalf("接收方应看到 1 个会话 %s，实际 %d 个: %+v", cid, len(listA), listA)
	}
	if listA[0].LastText != "在吗" {
		t.Fatalf("会话预览不对: %q", listA[0].LastText)
	}

	listB, err := store.ListConversations(ctx, uidB)
	if err != nil {
		t.Fatal(err)
	}
	if len(listB) != 1 || listB[0].ID != cid {
		t.Fatalf("发送方也应看到该会话")
	}

	// 局外人看不到
	_, _, uidC, _ := store.CreateAccessKey(ctx, "outsider")
	listC, _ := store.ListConversations(ctx, uidC)
	if len(listC) != 0 {
		t.Fatalf("局外人不应看到别人的会话，实际 %d 个", len(listC))
	}
}

func TestReadCountsIncomingMessages(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "test.db"), 3)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := t.Context()
	_, _, a, err := store.CreateAccessKey(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	_, _, b, err := store.CreateAccessKey(ctx, "b")
	if err != nil {
		t.Fatal(err)
	}
	cid := C2CID(a, b)
	for i, from := range []int64{a, b, a, b} {
		if _, _, err := store.SendMessage(ctx, cid, from, "", fmt.Sprint(i), 1, "message"); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.MarkRead(ctx, a, cid, 2); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetConversationState(ctx, a, cid)
	if err != nil || got.LastReadSeq != 2 || got.Unread != 1 {
		t.Fatalf("state = %+v, err = %v", got, err)
	}
	if err := store.MarkRead(ctx, a, cid, 4); err != nil {
		t.Fatal(err)
	}
	got, err = store.GetConversationState(ctx, a, cid)
	if err != nil || got.LastReadSeq != 4 || got.Unread != 0 {
		t.Fatalf("state = %+v, err = %v", got, err)
	}
}
