package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// ─── 测试辅助 ────────────────────────────────────────────

// authed 发一个带鉴权头的请求，返回 HTTP 状态码和解析后的 body。
// 现成的 doJSON 只回 body，这里要断言 403/404，所以必须拿到状态码。
func authed(t *testing.T, method, url, body, tok, dev string) (int, map[string]any) {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, url, rd)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("X-Device-Id", dev)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

// newFileTestServer 和 newTestServer 一样，但带上文件仓（下载/秒传要它）。
func newFileTestServer(t *testing.T) (*httptest.Server, *Store) {
	t.Helper()
	dir := t.TempDir()
	store, err := OpenStore(filepath.Join(dir, "test.db"), 3)
	if err != nil {
		t.Fatalf("打开数据库失败: %v", err)
	}
	t.Cleanup(func() { store.Close() })

	fs, err := NewFileStore(filepath.Join(dir, "files"), 1<<20)
	if err != nil {
		t.Fatalf("初始化文件目录失败: %v", err)
	}
	s := &Server{store: store, hub: NewHub(), files: fs, startedAt: time.Now()}
	ts := httptest.NewServer(s.routes())
	t.Cleanup(ts.Close)
	return ts, store
}

func uploadAs(t *testing.T, base, tok, dev, name string, data []byte) FileMeta {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest("POST", base+"/api/files", &buf)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("X-Device-Id", dev)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		File FileMeta `json:"file"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("解析上传响应失败: %v", err)
	}
	if out.File.ID == "" {
		t.Fatalf("上传失败: HTTP %d", resp.StatusCode)
	}
	return out.File
}

func downloadAs(t *testing.T, base, tok, dev, id string) (int, http.Header, []byte) {
	t.Helper()
	req, err := http.NewRequest("GET", base+"/api/files/"+id, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("X-Device-Id", dev)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, b
}

func readFrame(t *testing.T, conn *websocket.Conn, wantCmd int) Frame {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("读帧失败: %v", err)
		}
		var f Frame
		if json.Unmarshal(data, &f) != nil {
			continue
		}
		if f.Cmd == wantCmd {
			return f
		}
	}
}

// ─── 任务 1：会话对象授权的权限矩阵 ──────────────────────
//
// 四类身份 × 四个入口：自己（参与者）/ 会话里的对方 / 局外人 / 退群成员 / 无效 CID。
// 历史、已读、撤回走 HTTP（要断言 403 + 业务码），发送走 Store.SendMessage
// （HTTP 和 WS 都只是它的壳），WS 拉取单独一条。

func TestConversationAuthzMatrix(t *testing.T) {
	ts, store, _ := newTestServer(t)
	ctx := t.Context()

	keyA, _, uidA, _ := store.CreateAccessKey(ctx, "alice")
	keyB, _, uidB, _ := store.CreateAccessKey(ctx, "bob")
	keyC, _, uidC, _ := store.CreateAccessKey(ctx, "eve")
	tokA, devA := mustLogin(t, ts.URL, keyA, "", "fp-a")
	tokB, devB := mustLogin(t, ts.URL, keyB, "", "fp-b")
	tokC, devC := mustLogin(t, ts.URL, keyC, "", "fp-c")

	c2c := C2CID(uidA, uidB)
	g, err := store.CreateGroup(ctx, uidA, "授权矩阵群", []int64{uidB})
	if err != nil {
		t.Fatal(err)
	}
	grp := GroupCID(g.ID)

	msgC2C, _, err := store.SendMessage(ctx, c2c, uidA, "d", "seed-c2c", 1, "单聊里的一句话")
	if err != nil {
		t.Fatal(err)
	}
	msgGrp, _, err := store.SendMessage(ctx, grp, uidA, "d", "seed-grp", 1, "群里的一句话")
	if err != nil {
		t.Fatal(err)
	}

	// bob 退群 —— 这一格最容易漏：他在 group_members 里还有行，只是 status=1
	if err := store.LeaveGroup(ctx, g.ID, uidB); err != nil {
		t.Fatal(err)
	}

	t.Run("历史", func(t *testing.T) {
		cases := []struct {
			name, cid, tok, dev string
			want                int
		}{
			{"单聊参与者", c2c, tokA, devA, 200},
			{"单聊对方", c2c, tokB, devB, 200},
			{"单聊局外人", c2c, tokC, devC, 403},
			{"群成员", grp, tokA, devA, 200},
			{"退群成员", grp, tokB, devB, 403},
			{"群局外人", grp, tokC, devC, 403},
			{"无效 CID", "junk", tokA, devA, 403},
			{"伪造 CID", "c2c_1_2_3", tokA, devA, 403},
			{"不存在的群", "grp_987654", tokA, devA, 403},
			{"别人的单聊", C2CID(uidB, uidC), tokA, devA, 403},
		}
		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				status, body := authed(t, "GET",
					ts.URL+"/api/conversations/"+c.cid+"/messages", "", c.tok, c.dev)
				if status != c.want {
					t.Fatalf("状态码应为 %d，实际 %d: %v", c.want, status, body)
				}
				if c.want == 403 {
					if body["code"] != float64(codeNoAccess) {
						t.Fatalf("业务码应为 %d，实际 %v", codeNoAccess, body["code"])
					}
					if body["messages"] != nil {
						t.Fatal("被拒的请求不该带回任何消息")
					}
				} else if _, ok := body["messages"].([]any); !ok {
					t.Fatalf("应返回 messages 数组: %v", body)
				}
			})
		}
	})

	t.Run("发送", func(t *testing.T) {
		cases := []struct {
			name, cid string
			uid       int64
			wantErr   error
		}{
			{"单聊参与者", c2c, uidA, nil},
			{"单聊对方", c2c, uidB, nil},
			{"单聊局外人", c2c, uidC, ErrNoAccess},
			{"群成员", grp, uidA, nil},
			{"退群成员", grp, uidB, ErrNoAccess},
			{"群局外人", grp, uidC, ErrNoAccess},
			{"无效 CID", "not-a-cid", uidA, ErrNoAccess},
			{"别人的单聊", C2CID(uidB, uidC), uidA, ErrNoAccess},
			{"自造群号", "grp_987654", uidA, ErrNoAccess},
		}
		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				_, _, err := store.SendMessage(ctx, c.cid, c.uid, "d", "authz-"+c.name, 1, "hi")
				if !errors.Is(err, c.wantErr) {
					t.Fatalf("应为 %v，实际 %v", c.wantErr, err)
				}
			})
		}
		// 局外人那条不能落库
		msgs, err := store.MessagesAfter(ctx, C2CID(uidB, uidC), 0, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(msgs) != 0 {
			t.Fatalf("局外人的消息不该写进别人的会话，实际 %d 条", len(msgs))
		}
	})

	t.Run("已读", func(t *testing.T) {
		cases := []struct {
			name, cid, tok, dev string
			want                int
		}{
			{"单聊参与者", c2c, tokA, devA, 200},
			{"单聊对方", c2c, tokB, devB, 200},
			{"单聊局外人", c2c, tokC, devC, 403},
			{"群成员", grp, tokA, devA, 200},
			{"退群成员", grp, tokB, devB, 403},
			{"群局外人", grp, tokC, devC, 403},
			{"无效 CID", "c2c_x_y", tokA, devA, 403},
		}
		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				status, body := authed(t, "POST",
					ts.URL+"/api/conversations/"+c.cid+"/read", `{"seq":1}`, c.tok, c.dev)
				if status != c.want {
					t.Fatalf("状态码应为 %d，实际 %d: %v", c.want, status, body)
				}
				if c.want == 403 && body["code"] != float64(codeNoAccess) {
					t.Fatalf("业务码应为 %d，实际 %v", codeNoAccess, body["code"])
				}
			})
		}
	})

	t.Run("撤回", func(t *testing.T) {
		recall := func(tok, dev, cid string, msgID int64) (int, map[string]any) {
			return authed(t, "POST",
				fmt.Sprintf("%s/api/messages/%d/recall?cid=%s", ts.URL, msgID, cid), "", tok, dev)
		}

		// 局外人撤单聊消息：先被会话授权挡掉，而不是回"消息不存在"
		status, body := recall(tokC, devC, c2c, msgC2C.ID)
		if status != 403 || body["code"] != float64(codeNoAccess) {
			t.Fatalf("局外人撤单聊应 403/%d，实际 %d: %v", codeNoAccess, status, body)
		}
		// 退群成员撤群消息
		status, body = recall(tokB, devB, grp, msgGrp.ID)
		if status != 403 || body["code"] != float64(codeNoAccess) {
			t.Fatalf("退群成员撤群消息应 403/%d，实际 %d: %v", codeNoAccess, status, body)
		}
		// 本人撤自己的（窗口内）
		status, body = recall(tokA, devA, c2c, msgC2C.ID)
		if status != 200 {
			t.Fatalf("本人撤回应成功，实际 %d: %v", status, body)
		}
		// 群主撤群内别人的消息（授权通过后由 RecallMessage 判权限）
		status, body = recall(tokA, devA, grp, msgGrp.ID)
		if status != 200 {
			t.Fatalf("群主撤群消息应成功，实际 %d: %v", status, body)
		}
	})
}

// WS 侧的两个入口：CmdPull 和 CmdSend 也必须挡住局外人。
func TestWSPullAndSendAuthz(t *testing.T) {
	ts, store, _ := newTestServer(t)
	ctx := t.Context()

	keyA, _, uidA, _ := store.CreateAccessKey(ctx, "ws-a")
	keyB, _, uidB, _ := store.CreateAccessKey(ctx, "ws-b")
	keyC, _, _, _ := store.CreateAccessKey(ctx, "ws-c")
	_ = keyB
	tokA, devA := mustLogin(t, ts.URL, keyA, "", "fp-ws-a")
	tokC, devC := mustLogin(t, ts.URL, keyC, "", "fp-ws-c")

	cid := C2CID(uidA, uidB)
	if _, _, err := store.SendMessage(ctx, cid, uidA, "d", "ws-seed", 1, "只有我们俩看得到"); err != nil {
		t.Fatal(err)
	}

	wsBase := strings.Replace(ts.URL, "http://", "ws://", 1)
	dial := func(tok, dev string) *websocket.Conn {
		conn, _, err := websocket.DefaultDialer.Dial(wsBase+"/ws?token="+tok+"&device_id="+dev, nil)
		if err != nil {
			t.Fatalf("连接 WS 失败: %v", err)
		}
		t.Cleanup(func() { conn.Close() })
		return conn
	}
	send := func(conn *websocket.Conn, v map[string]any) {
		b, _ := json.Marshal(v)
		if err := conn.WriteMessage(websocket.TextMessage, b); err != nil {
			t.Fatalf("写帧失败: %v", err)
		}
	}

	// 局外人拉别人的会话
	connC := dial(tokC, devC)
	send(connC, map[string]any{"cmd": CmdPull, "seq": 1,
		"data": map[string]any{"cid": cid, "after_seq": 0}})
	f := readFrame(t, connC, CmdPull+1000)
	if f.Code != codeNoAccess {
		t.Fatalf("局外人拉取应回 %d，实际 %d", codeNoAccess, f.Code)
	}
	if strings.Contains(string(f.Data), "只有我们俩看得到") {
		t.Fatal("被拒的拉取不该带回消息内容")
	}

	// 局外人往别人的会话里发
	send(connC, map[string]any{"cmd": CmdSend, "seq": 2,
		"data": map[string]any{"client_msg_id": "x-1", "cid": cid, "content": "插一句"}})
	f = readFrame(t, connC, CmdSend+1000)
	if f.Code != codeNoAccess {
		t.Fatalf("局外人发送应回 %d，实际 %d", codeNoAccess, f.Code)
	}

	// 参与者照常
	connA := dial(tokA, devA)
	send(connA, map[string]any{"cmd": CmdPull, "seq": 1,
		"data": map[string]any{"cid": cid, "after_seq": 0}})
	f = readFrame(t, connA, CmdPull+1000)
	if f.Code != 0 {
		t.Fatalf("参与者拉取应成功，实际 code=%d", f.Code)
	}
	if !strings.Contains(string(f.Data), "只有我们俩看得到") {
		t.Fatalf("参与者应拿到消息: %s", string(f.Data))
	}
}

// ─── 任务 3：WS 握手（Origin / 凭据来源）────────────────

func TestWSHandshakeCredentialSources(t *testing.T) {
	ts, store, _ := newTestServer(t)
	key, _, _, _ := store.CreateAccessKey(t.Context(), "handshake")
	tok, dev := mustLogin(t, ts.URL, key, "", "fp-hs")
	wsBase := strings.Replace(ts.URL, "http://", "ws://", 1)

	// 1. Authorization 头（推荐路径）
	hdr := http.Header{}
	hdr.Set("Authorization", "Bearer "+tok)
	hdr.Set("X-Device-Id", dev)
	conn, _, err := websocket.DefaultDialer.Dial(wsBase+"/ws", hdr)
	if err != nil {
		t.Fatalf("Bearer 头应能连上: %v", err)
	}
	conn.Close()

	// 2. URL token（兼容老客户端）
	conn, _, err = websocket.DefaultDialer.Dial(wsBase+"/ws?token="+tok+"&device_id="+dev, nil)
	if err != nil {
		t.Fatalf("URL token 兼容路径应保留: %v", err)
	}
	conn.Close()

	// 3. 什么都不给 → 连不上
	if conn, _, err := websocket.DefaultDialer.Dial(wsBase+"/ws", nil); err == nil {
		conn.Close()
		t.Fatal("没有凭据不该握手成功")
	}
}

func TestWSOriginGuard(t *testing.T) {
	ts, store, _ := newTestServer(t)
	key, _, _, _ := store.CreateAccessKey(t.Context(), "origin")
	tok, dev := mustLogin(t, ts.URL, key, "", "fp-origin")
	url := strings.Replace(ts.URL, "http://", "ws://", 1) + "/ws?token=" + tok + "&device_id=" + dev

	dialOrigin := func(origin string) (*websocket.Conn, error) {
		hdr := http.Header{}
		if origin != "" {
			hdr.Set("Origin", origin)
		}
		conn, _, err := websocket.DefaultDialer.Dial(url, hdr)
		return conn, err
	}

	// 跨站页面发起的连接：拒
	if conn, err := dialOrigin("http://evil.example"); err == nil {
		conn.Close()
		t.Fatal("跨站 Origin 应被拒绝")
	}

	// 同源：放行
	if conn, err := dialOrigin(ts.URL); err != nil {
		t.Fatalf("同源 Origin 应放行: %v", err)
	} else {
		conn.Close()
	}

	// 白名单里的第三方源：放行
	t.Setenv("LOOM_ALLOWED_ORIGINS", "https://app.local, https://web.local")
	if conn, err := dialOrigin("https://app.local"); err != nil {
		t.Fatalf("白名单内的 Origin 应放行: %v", err)
	} else {
		conn.Close()
	}
	// 白名单外：拒
	if conn, err := dialOrigin("https://other.local"); err == nil {
		conn.Close()
		t.Fatal("白名单外的 Origin 应被拒绝")
	}

	// 没有 Origin（移动端 / 原生客户端）：放行，否则 App 连不上
	if conn, err := dialOrigin(""); err != nil {
		t.Fatalf("无 Origin 的客户端应放行: %v", err)
	} else {
		conn.Close()
	}
}

// ─── 任务 3：签名密钥不允许静默使用默认值 ────────────────

func TestTokenSecretRequiredOutsideDev(t *testing.T) {
	t.Setenv("LOOM_ENV", "production")
	t.Setenv("LOOM_SECRET", "")

	if !IsProductionEnv() {
		t.Fatal("LOOM_ENV=production 应被判定为非开发环境")
	}
	if err := CheckSecretConfig(); err == nil {
		t.Fatal("非开发环境缺 LOOM_SECRET 应拒绝启动")
	}
	if tok := IssueToken(1, "dev", 0, time.Hour); tok != "" {
		t.Fatalf("非开发环境缺密钥不应签发 token，实际签了 %q", tok)
	}

	// 配了密钥就正常
	t.Setenv("LOOM_SECRET", "s3cret-for-test")
	if err := CheckSecretConfig(); err != nil {
		t.Fatalf("配了 LOOM_SECRET 应通过: %v", err)
	}
	tok := IssueToken(7, "dev-x", 3, time.Hour)
	if tok == "" {
		t.Fatal("配了密钥应能签发")
	}
	c, err := ParseToken(tok)
	if err != nil || c.UID != 7 {
		t.Fatalf("签发的 token 应能验回: %v", err)
	}

	// 换了密钥，旧 token 立刻失效（说明没有退回默认密钥去验）
	t.Setenv("LOOM_SECRET", "another-secret")
	if _, err := ParseToken(tok); err == nil {
		t.Fatal("换密钥后旧 token 应该失效")
	}
}

func TestTokenSecretDevDefaultOnlyInDev(t *testing.T) {
	t.Setenv("APP_ENV", "")
	t.Setenv("LOOM_ENV", "")
	t.Setenv("LOOM_SECRET", "")

	if IsProductionEnv() {
		t.Fatal("什么都没设应按本地开发处理")
	}
	if err := CheckSecretConfig(); err != nil {
		t.Fatalf("开发环境不应拒绝启动: %v", err)
	}
	if tok := IssueToken(1, "dev", 0, time.Hour); tok == "" {
		t.Fatal("开发环境应能用开发默认密钥签发")
	}
}

// ─── 任务 2：附件访问 ────────────────────────────────────

func TestFileDownloadAuthz(t *testing.T) {
	ts, store := newFileTestServer(t)
	ctx := t.Context()

	keyA, _, uidA, _ := store.CreateAccessKey(ctx, "file-a")
	keyB, _, uidB, _ := store.CreateAccessKey(ctx, "file-b")
	keyC, _, _, _ := store.CreateAccessKey(ctx, "file-c")
	tokA, devA := mustLogin(t, ts.URL, keyA, "", "fp-fa")
	tokB, devB := mustLogin(t, ts.URL, keyB, "", "fp-fb")
	tokC, devC := mustLogin(t, ts.URL, keyC, "", "fp-fc")

	png := []byte("\x89PNG\r\n\x1a\n fake png payload")
	meta := uploadAs(t, ts.URL, tokA, devA, "pic.png", png)
	// uploader_uid 不往响应体里带（json:"-"），所以从库里核对
	stored, err := store.fileByID(ctx, meta.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.UploaderUID != uidA {
		t.Fatalf("应记住上传者 uid=%d，实际 %d", uidA, stored.UploaderUID)
	}
	if meta.Mime != "image/png" {
		t.Fatalf("mime 应猜成 image/png，实际 %s", meta.Mime)
	}

	// 上传者本人：能下，且是内联的图片
	status, hdr, body := downloadAs(t, ts.URL, tokA, devA, meta.ID)
	if status != 200 || !bytes.Equal(body, png) {
		t.Fatalf("上传者应能下载自己的文件，状态 %d，%d 字节", status, len(body))
	}
	if hdr.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("缺少 nosniff: %v", hdr)
	}
	if !strings.HasPrefix(hdr.Get("Content-Disposition"), "inline") {
		t.Fatalf("图片应内联呈现，实际 %q", hdr.Get("Content-Disposition"))
	}

	// 还没被任何消息引用：别人一律 404（不泄露存在性）
	for _, who := range []struct {
		name, tok, dev string
	}{{"会话里的另一个人", tokB, devB}, {"无关账号", tokC, devC}} {
		status, _, _ := downloadAs(t, ts.URL, who.tok, who.dev, meta.ID)
		if status != 404 {
			t.Fatalf("%s 在消息引用之前应 404，实际 %d", who.name, status)
		}
	}

	// a 把文件发进和 b 的单聊 → b 可下，c 仍然不可
	if _, _, err := store.SendMessage(ctx, C2CID(uidA, uidB), uidA, "d", "file-c2c", 2,
		fmt.Sprintf(`{"file_id":%q,"size":%d,"name":"pic.png"}`, meta.ID, meta.Size)); err != nil {
		t.Fatal(err)
	}
	if status, _, body := downloadAs(t, ts.URL, tokB, devB, meta.ID); status != 200 || !bytes.Equal(body, png) {
		t.Fatalf("会话内他人应能下载被引用的文件，状态 %d", status)
	}
	if status, _, _ := downloadAs(t, ts.URL, tokC, devC, meta.ID); status != 404 {
		t.Fatalf("无关账号应 404，实际 %d", status)
	}

	// 群聊：成员可下，非成员 / 退群成员不行
	g, err := store.CreateGroup(ctx, uidA, "文件授权群", []int64{uidB})
	if err != nil {
		t.Fatal(err)
	}
	grp := GroupCID(g.ID)
	grpMeta := uploadAs(t, ts.URL, tokA, devA, "group.png", []byte("group image bytes"))
	if _, _, err := store.SendMessage(ctx, grp, uidA, "d", "file-grp", 2,
		fmt.Sprintf(`{"file_id":%q}`, grpMeta.ID)); err != nil {
		t.Fatal(err)
	}
	if status, _, _ := downloadAs(t, ts.URL, tokB, devB, grpMeta.ID); status != 200 {
		t.Fatalf("群成员应能下载群里被引用的文件，实际 %d", status)
	}
	if status, _, _ := downloadAs(t, ts.URL, tokC, devC, grpMeta.ID); status != 404 {
		t.Fatalf("非群成员应 404，实际 %d", status)
	}
	// 退群之后就不该再有了
	if err := store.LeaveGroup(ctx, g.ID, uidB); err != nil {
		t.Fatal(err)
	}
	if status, _, _ := downloadAs(t, ts.URL, tokB, devB, grpMeta.ID); status != 404 {
		t.Fatalf("退群成员应 404，实际 %d", status)
	}

	// 非白名单类型：强制下载（attachment），不内联
	txt := uploadAs(t, ts.URL, tokA, devA, "note.txt", []byte("hello"))
	status, hdr, _ = downloadAs(t, ts.URL, tokA, devA, txt.ID)
	if status != 200 {
		t.Fatalf("上传者应能下自己的 txt，实际 %d", status)
	}
	if !strings.HasPrefix(hdr.Get("Content-Disposition"), "attachment") {
		t.Fatalf("text/plain 应作为附件，实际 %q", hdr.Get("Content-Disposition"))
	}
	if hdr.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal("附件也必须带 nosniff")
	}

	// 非法 / 不存在的 file_id：404，不 panic
	for _, id := range []string{"junk", "f_ZZZZZZZZZZZZZZZZ", "f_0123456789ABCDEF", "f_%25name"} {
		if status, _, _ := downloadAs(t, ts.URL, tokA, devA, id); status != 404 {
			t.Fatalf("%q 应 404，实际 %d", id, status)
		}
	}
}

// 头像走的是同一条下载通道：公开头像必须还能下，否则好友列表全是叉。
func TestFileDownloadAvatarStaysVisible(t *testing.T) {
	ts, store := newFileTestServer(t)
	ctx := t.Context()

	keyA, _, _, _ := store.CreateAccessKey(ctx, "av-a")
	keyB, _, uidB, _ := store.CreateAccessKey(ctx, "av-b")
	tokA, devA := mustLogin(t, ts.URL, keyA, "", "fp-ava")
	tokB, devB := mustLogin(t, ts.URL, keyB, "", "fp-avb")

	meta := uploadAs(t, ts.URL, tokB, devB, "avatar.png", []byte("avatar bytes"))
	avatar := meta.ID
	if err := store.UpdateProfile(ctx, uidB, nil, &avatar, nil, nil); err != nil {
		t.Fatal(err)
	}
	if status, _, _ := downloadAs(t, ts.URL, tokA, devA, meta.ID); status != 200 {
		t.Fatalf("公开头像应能被别人下载，实际 %d", status)
	}

	// 关掉资料公开：别人的头像就不该再能拿到
	public := false
	if err := store.UpdateProfile(ctx, uidB, nil, nil, nil, &public); err != nil {
		t.Fatal(err)
	}
	if status, _, _ := downloadAs(t, ts.URL, tokA, devA, meta.ID); status != 404 {
		t.Fatalf("资料不公开时头像应 404，实际 %d", status)
	}
	// 本人还是能下自己的
	if status, _, _ := downloadAs(t, ts.URL, tokB, devB, meta.ID); status != 200 {
		t.Fatalf("本人应能下载自己的头像，实际 %d", status)
	}
}

func TestFileCheckDoesNotLeak(t *testing.T) {
	ts, store := newFileTestServer(t)
	ctx := t.Context()

	keyA, _, uidA, _ := store.CreateAccessKey(ctx, "chk-a")
	keyB, _, uidB, _ := store.CreateAccessKey(ctx, "chk-b")
	keyC, _, _, _ := store.CreateAccessKey(ctx, "chk-c")
	tokA, devA := mustLogin(t, ts.URL, keyA, "", "fp-ca")
	tokB, devB := mustLogin(t, ts.URL, keyB, "", "fp-cb")
	tokC, devC := mustLogin(t, ts.URL, keyC, "", "fp-cc")

	meta := uploadAs(t, ts.URL, tokA, devA, "secret.png", []byte("private picture"))
	body := fmt.Sprintf(`{"md5":%q,"size":%d}`, meta.MD5, meta.Size)

	// 上传者：秒传照旧可用
	status, out := authed(t, "POST", ts.URL+"/api/files/check", body, tokA, devA)
	if status != 200 || out["hit"] != true {
		t.Fatalf("上传者本人应命中秒传，实际 %d: %v", status, out)
	}

	// 无关账号：拿着 md5+size 也问不出来
	status, out = authed(t, "POST", ts.URL+"/api/files/check", body, tokC, devC)
	if status != 200 {
		t.Fatalf("探测应返回 200 但不命中，实际 %d", status)
	}
	if out["hit"] != false || out["file"] != nil {
		t.Fatalf("无关账号不该命中元数据，实际 %v", out)
	}

	// 会话里能看到这个文件的人：命中是合理的（他本来就看得见）
	if _, _, err := store.SendMessage(ctx, C2CID(uidA, uidB), uidA, "d", "chk-1", 2,
		fmt.Sprintf(`{"file_id":%q}`, meta.ID)); err != nil {
		t.Fatal(err)
	}
	status, out = authed(t, "POST", ts.URL+"/api/files/check", body, tokB, devB)
	if status != 200 || out["hit"] != true {
		t.Fatalf("会话内他人应命中，实际 %d: %v", status, out)
	}
}
