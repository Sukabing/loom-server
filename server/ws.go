package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

// ─── 命令字────
const (
	CmdHandshake = 1001
	CmdPing      = 1002
	CmdSend      = 1003
	CmdPull      = 1004
	CmdTyping    = 1005 // 输入状态上报（服务端不写库，只在内存里记一下）

	PushNewMessage = 3001
	PushReadSync   = 3002 // 已读同步：某端读了，其他端清红点
	PushFriendReq  = 3003 // 有人加我
	PushEvents     = 3004 // 有离线事件待拉
	PushRecall     = 3005 // 消息被撤回
	PushMention    = 3006 // 被 @ 了
	PushKick       = 3008
	PushTyping     = 3009 // 会话里有人开始/停止输入
)

type Frame struct {
	Cmd  int             `json:"cmd"`
	Seq  int64           `json:"seq,omitempty"`
	Code int             `json:"code"`
	Data json.RawMessage `json:"data,omitempty"`
}

// ─── Hub ─────────────────────────────────────────────────

type Hub struct {
	mu      sync.RWMutex
	clients map[int64]map[*Client]struct{} // uid → clients
	// lastSeen 记"这条账号最后一次被看到"的毫秒时刻。它只在连接加入/离开时
	// 更新（而不是每条消息都写），因为在线判定读的是连接上的 atomic 时间，
	// 这里只需要在连接断开后还能回答"离线多久了"。
	lastSeen map[int64]int64
}

func NewHub() *Hub {
	return &Hub{
		clients:  make(map[int64]map[*Client]struct{}),
		lastSeen: make(map[int64]int64),
	}
}

func (h *Hub) add(c *Client) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.clients[c.uid] == nil {
		h.clients[c.uid] = make(map[*Client]struct{})
	}
	h.clients[c.uid][c] = struct{}{}
	if h.lastSeen == nil {
		h.lastSeen = make(map[int64]int64)
	}
	if ts := c.lastActive.Load(); ts > h.lastSeen[c.uid] {
		h.lastSeen[c.uid] = ts
	}
}

func (h *Hub) remove(c *Client) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if m, ok := h.clients[c.uid]; ok {
		delete(m, c)
		if len(m) == 0 {
			delete(h.clients, c.uid)
		}
	}
	// 记最后活跃时刻而不是"现在"：心跳过期的连接被回收时，
	// 真正的离线时间早就过去了。
	if h.lastSeen == nil {
		h.lastSeen = make(map[int64]int64)
	}
	if ts := c.lastActive.Load(); ts > h.lastSeen[c.uid] {
		h.lastSeen[c.uid] = ts
	}
}

// pushTo 给某个用户的所有连接推送。非阻塞：
// 缓冲区满就丢弃，客户端靠 seq 空洞检测补回来。
func (h *Hub) pushTo(uid int64, frame Frame) {
	b, err := json.Marshal(frame)
	if err != nil {
		return
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	for c := range h.clients[uid] {
		c.enqueue(b)
	}
}

// pushToExceptDevice 是 pushTo 的"少推一台设备"版本。
// 输入状态要排除发送者本设备（它自己知道自己在打字），但同一账号的
// 其他设备必须收到 —— 手机上打字，平板的会话列表也该亮起来。
func (h *Hub) pushToExceptDevice(uid int64, device string, frame Frame) {
	b, err := json.Marshal(frame)
	if err != nil {
		return
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	for c := range h.clients[uid] {
		if device != "" && c.device == device {
			continue
		}
		c.enqueue(b)
	}
}

// kickNow 推送掉线帧后立刻关闭该账号的所有连接，返回关掉的条数。
//
// 单进程里撤销密钥要"立即断开"，不能等下一次读或 30 秒心跳。
// 多进程（比如 CLI 直接改库）时这条路径走不到，已打开的连接靠
// sessionCurrent 在下一次读 / 心跳时察觉 —— 最迟 30 秒，请求与命令都不会成功。
//
// 只关连接、不从 Hub 摘除：readLoop 的退出路径会自己 remove，
// 这样不会和并发的 pushTo 抢 send 通道的关闭时机。
func (h *Hub) kickNow(uid int64, frame Frame) int {
	h.pushTo(uid, frame)
	h.mu.RLock()
	conns := make([]*Client, 0, len(h.clients[uid]))
	for c := range h.clients[uid] {
		conns = append(conns, c)
	}
	h.mu.RUnlock()
	for _, c := range conns {
		if c.conn != nil {
			_ = c.conn.Close()
		}
	}
	return len(conns)
}

func (h *Hub) onlineCount() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	n := 0
	for _, m := range h.clients {
		n += len(m)
	}
	return n
}

// OnlineCount 是给管理控制台用的公开版本：当前活着的连接数。
// 注意这是"连接数"不是"人数"，同一台手机上重连过就会有两条。
func (h *Hub) OnlineCount() int { return h.onlineCount() }

// OnlineEntry 是一条在线连接的快照，给控制台列出来。
type OnlineEntry struct {
	UID    int64  `json:"uid"`
	Device string `json:"device_id"`
}

// Snapshot 把在线连接摊平成一串。控制台想按 uid 分组由前端做，
// 因为分组的键（别名、显示名）在数据库里，Hub 不该反过来依赖 Store。
func (h *Hub) Snapshot() []OnlineEntry {
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make([]OnlineEntry, 0, len(h.clients))
	for uid, set := range h.clients {
		for c := range set {
			out = append(out, OnlineEntry{UID: uid, Device: c.device})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].UID != out[j].UID {
			return out[i].UID < out[j].UID
		}
		return out[i].Device < out[j].Device
	})
	return out
}

// ─── Client ──────────────────────────────────────────────

type Client struct {
	uid         int64
	session     *claims
	device      string
	conn        *websocket.Conn
	send        chan []byte
	queuedBytes atomic.Int64
	// lastActive 是最近一次读到客户端数据/心跳的毫秒时刻，在线判定用它
	// 和 presenceHeartbeatTTL 比较。用 atomic 是为了让状态查询不抢 Hub 锁。
	lastActive atomic.Int64
	hub        *Hub
	srv        *Server
}

// touch 记一次"还活着"。数据帧和 pong 都会走到这里。
func (c *Client) touch() { c.lastActive.Store(nowMs()) }

// mustJSON 只用于构造推送帧，失败也不可能（都是简单 map）
func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return b
}

var upgrader = websocket.Upgrader{
	ReadBufferSize:  4096,
	WriteBufferSize: 4096,
	// CheckOrigin 在这里故意留空：gorilla 的默认实现是同源校验，
	// 而真正的判断要按请求做（读环境变量），所以 handleWS 会拷一份
	// upgrader 再挂上 Server.checkWSOrigin。
}

// 长连接的心跳节奏。在线状态的判定窗口（presenceHeartbeatTTL）建立在
// 这两个值之上：每 30s 一次 ping，连续三个周期没 pong 就算心跳过期。
const (
	wsPingEvery   = 30 * time.Second
	wsReadTimeout = 120 * time.Second
)

// ─── 跨站 WebSocket 防护 ─────────────────────────────────
//
// 浏览器发起 WS 握手时一定带 Origin，而 WS 不受 CORS 约束 —— 也就是说
// 只要 CheckOrigin 返回 true，"某个恶意页面里的脚本"就能拿用户的浏览器
// 当跳板连上来。之前这里是 `return true`，等于全放行。

// checkWSOrigin 决定这次握手放不放行。
//
//	有 Origin → 必须和本次请求同源，或在 LOOM_ALLOWED_ORIGINS 里
//	没有 Origin → 放行
//
// 为什么放行"没有 Origin"：Origin 是浏览器专属的头。移动端和原生客户端
// （Flutter 的 dart:io WebSocket、Loom 插件、curl、各种 SDK）根本不发它，
// 一刀切要求 Origin 会让整个 App 连不上。而"没 Origin 的客户端"无法被
// 第三方页面借用（页面里发起的请求一定带 Origin），真正的边界是 token，
// 所以这里放行不降低安全性。
func (s *Server) checkWSOrigin(r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	// 显式白名单：手机壳应用、Web 版、反向代理后的页面都可能和 API 不同源
	for _, o := range strings.Split(os.Getenv("LOOM_ALLOWED_ORIGINS"), ",") {
		if o = strings.TrimSpace(o); o != "" && strings.EqualFold(o, origin) {
			return true
		}
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	// 同源：和这次请求打到的 Host 比。浏览器不允许页面伪造 Origin，
	// 所以这里可以信它。
	return strings.EqualFold(u.Host, r.Host)
}

// wsURLTokenWarn 让"用 URL 传 token"的兼容告警每个进程只打一次，
// 否则每条连接刷一行日志。
var wsURLTokenWarn sync.Once

// handleWS 是长连接入口。
//
// 鉴权信息优先走 Authorization: Bearer（和 HTTP 接口一致）；为了不打死
// 已经发出去的老客户端，仍然接受 ?token=xxx，但会记一次警告 —— URL 上的
// 凭据会被代理日志、浏览器历史、Referer 记下来。
// device_id 同样支持 query 和 X-Device-Id 头两种写法。
//
// 握手阶段就把人拒掉：不会出现"连上了却不能收消息"的中间态。
func (s *Server) handleWS(w http.ResponseWriter, r *http.Request) {
	tok := ""
	fromURL := false
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		tok = strings.TrimSpace(strings.TrimPrefix(h, "Bearer "))
	} else if q := r.URL.Query().Get("token"); q != "" {
		tok, fromURL = q, true
	}
	if fromURL {
		wsURLTokenWarn.Do(func() {
			slog.Warn("WebSocket 连接把 token 放在 URL 里（兼容模式），建议改用 Authorization: Bearer")
		})
	}
	dev := r.URL.Query().Get("device_id")
	if dev == "" {
		dev = r.Header.Get("X-Device-Id")
	}

	c, err := ParseToken(tok)
	if err != nil {
		writeErr(w, 401, 2002, "token 无效或已过期")
		return
	}
	if err := VerifyDevice(c, dev); err != nil {
		writeErr(w, 403, 2003, "设备与 token 不匹配")
		return
	}
	if epoch, err := s.store.sessionEpoch(r.Context(), c.UID); err != nil {
		writeErr(w, 401, 2002, "token 无效或已过期")
		return
	} else if err := VerifyEpoch(c, epoch); err != nil {
		writeErr(w, 401, 2004, "该账号已在其他设备登录")
		return
	}
	if alive, err := s.store.sessionAlive(r.Context(), c.UID, dev); err != nil || !alive {
		writeErr(w, 401, 2004, "该账号已在其他设备登录")
		return
	}

	// 拷一份再挂 CheckOrigin：包级 upgrader 是共享的，直接改字段会和
	// 其他并发握手构成数据竞争。
	up := upgrader
	up.CheckOrigin = s.checkWSOrigin
	conn, err := up.Upgrade(w, r, nil)
	if err != nil {
		slog.Warn("upgrade failed", "err", err)
		return
	}

	cli := &Client{
		uid:     c.UID,
		session: c,
		device:  dev,
		conn:    conn,
		send:    make(chan []byte, 16),
		hub:     s.hub,
		srv:     s,
	}
	cli.touch()
	s.hub.add(cli)
	slog.Info("ws connected", "uid", cli.uid, "device", dev, "online", s.hub.onlineCount())

	go cli.writeLoop()
	cli.readLoop()
}

// 长连接不沿用握手时的授权状态。设备撤销和账号纪元更新也适用于已有连接。
func (c *Client) sessionCurrent() bool {
	if c.session.Exp < time.Now().Unix() {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var current bool
	err := c.srv.store.db.QueryRowContext(ctx, `
SELECT EXISTS (
 SELECT 1 FROM users u JOIN devices d ON d.uid = u.uid
 WHERE u.uid = ? AND u.session_epoch = ? AND u.status = 1 AND d.device_id = ?
)`, c.uid, c.session.Epoch, c.device).Scan(&current)
	return err == nil && current
}

func (c *Client) readLoop() {
	defer func() {
		c.hub.remove(c)
		// 断线要把这台设备留下的"正在输入"收回去，否则对方会一直看着
		// 一个已经掉线的人在打字。必须排在 hub.remove 之后：广播不能
		// 再往这条正在关闭的连接的 send 里塞东西。
		c.srv.clearTypingForConn(c.uid, c.device)
		c.conn.Close()
		close(c.send)
		slog.Info("ws disconnected", "uid", c.uid, "online", c.hub.onlineCount())
	}()

	c.conn.SetReadLimit(128 << 10)
	_ = c.conn.SetReadDeadline(time.Now().Add(wsReadTimeout))
	c.conn.SetPongHandler(func(string) error {
		c.touch()
		return c.conn.SetReadDeadline(time.Now().Add(wsReadTimeout))
	})

	for {
		_, data, err := c.conn.ReadMessage()
		if err != nil {
			return
		}
		// 收到任何帧都算"客户端还在"：状态页/在线接口不用再猜。
		c.touch()
		if !c.sessionCurrent() {
			return
		}
		_ = c.conn.SetReadDeadline(time.Now().Add(wsReadTimeout))

		var f Frame
		if err := json.Unmarshal(data, &f); err != nil {
			c.respondErr(0, 0, 1001, "帧格式错误")
			continue
		}
		c.dispatch(f)
	}
}

func (c *Client) writeLoop() {
	defer c.conn.Close()
	ping := time.NewTicker(wsPingEvery)
	defer ping.Stop()
	for {
		select {
		case b, ok := <-c.send:
			if !ok || !c.sessionCurrent() {
				return
			}
			_ = c.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
			err := c.conn.WriteMessage(websocket.TextMessage, b)
			c.queuedBytes.Add(-int64(len(b)))
			if err != nil {
				return
			}
		case <-ping.C:
			if !c.sessionCurrent() {
				return
			}
			_ = c.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if err := c.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}

// 将正在写出的帧也计入预算。慢连接主动断开，让客户端按序号补拉。
func (c *Client) enqueue(b []byte) {
	n := int64(len(b))
	if c.queuedBytes.Add(n) <= 1<<20 {
		select {
		case c.send <- b:
			return
		default:
		}
	}
	c.queuedBytes.Add(-n)
	if c.conn != nil {
		_ = c.conn.Close()
	}
}

func (c *Client) respond(reqSeq int64, cmd int, data any) {
	raw, _ := json.Marshal(data)
	b, _ := json.Marshal(Frame{Cmd: cmd, Seq: reqSeq, Code: 0, Data: raw})
	c.enqueue(b)
}

func (c *Client) respondErr(reqSeq int64, cmd, code int, msg string) {
	raw, _ := json.Marshal(map[string]any{"message": msg})
	b, _ := json.Marshal(Frame{Cmd: cmd, Seq: reqSeq, Code: code, Data: raw})
	c.enqueue(b)
}

func (c *Client) dispatch(f Frame) {
	switch f.Cmd {
	case CmdPing:
		c.respond(f.Seq, CmdPing+1000, map[string]any{"ts": time.Now().UnixMilli()})

	case CmdSend:
		var req struct {
			ClientMsgID string `json:"client_msg_id"`
			CID         string `json:"cid"`
			Kind        int    `json:"kind"`
			Content     string `json:"content"`
		}
		if err := json.Unmarshal(f.Data, &req); err != nil {
			c.respondErr(f.Seq, 2003, 1001, "帧内容格式错误")
			return
		}
		kind := req.Kind
		if kind == 0 {
			kind = 1 // 老客户端不带 kind，默认文本
		}
		c.handleSend(f.Seq, req.ClientMsgID, req.CID, kind, req.Content)

	case CmdPull:
		var req struct {
			CID      string `json:"cid"`
			AfterSeq int64  `json:"after_seq"`
		}
		if err := json.Unmarshal(f.Data, &req); err != nil {
			c.respondErr(f.Seq, 2004, 1001, "帧内容格式错误")
			return
		}
		ctx := context.Background()
		// 和 HTTP 那边同一个关卡：不是这个会话的人，一条也不给拉
		if err := c.srv.store.AuthorizeConversation(ctx, req.CID, c.uid); err != nil {
			if errors.Is(err, ErrNoAccess) {
				c.respondErr(f.Seq, 2004, codeNoAccess, "无权访问该会话")
			} else {
				c.respondErr(f.Seq, 2004, 5001, "拉取失败")
			}
			return
		}
		msgs, err := c.srv.store.MessagesAfter(ctx, req.CID, req.AfterSeq, 200)
		if err != nil {
			c.respondErr(f.Seq, 2004, 5001, "拉取失败")
			return
		}
		maxSeq, _ := c.srv.store.MaxSeq(ctx, req.CID)
		c.respond(f.Seq, 2004, map[string]any{
			"messages": msgs,
			"max_seq":  maxSeq,
			"cid":      req.CID,
		})

	case CmdTyping:
		var req typingReq
		if err := json.Unmarshal(f.Data, &req); err != nil {
			c.respondErr(f.Seq, CmdTyping+1000, 1001, "帧内容格式错误")
			return
		}
		c.handleTyping(f.Seq, req)

	default:
		c.respondErr(f.Seq, f.Cmd+1000, 1009, "未知命令字")
	}
}

func (c *Client) handleSend(seq int64, clientMsgID, cid string, kind int, content string) {
	if clientMsgID == "" || cid == "" || len(clientMsgID) > 128 || len(cid) > 128 {
		c.respondErr(seq, 2003, 1002, "client_msg_id 或 cid 无效")
		return
	}
	// 文本限长 5000 字；其他类型（图片/文件）content 是 JSON，只做结构校验
	if kind == 1 {
		if n := len([]rune(content)); n == 0 || n > 5000 {
			c.respondErr(seq, 2003, 1003, "消息长度需要 1~5000 字符")
			return
		}
	} else if len(content) > 16<<10 {
		c.respondErr(seq, 2003, 1008, "附件消息元信息过大")
		return
	} else if err := ValidateMessageContent(kind, content); err != nil {
		c.respondErr(seq, 2003, 1008, err.Error())
		return
	}

	ctx := context.Background()
	msg, isDup, err := c.srv.store.SendMessage(ctx, cid, c.uid, c.device, clientMsgID, kind, content)
	if err != nil {
		// 授权失败是"你没资格进这个会话"，别混进 5002 的"发送失败"里，
		// 否则客户端只会以为是自己网络的问题一直重试。
		if errors.Is(err, ErrNoAccess) {
			c.respondErr(seq, 2003, codeNoAccess, "无权访问该会话")
			return
		}
		c.respondErr(seq, 2003, 5002, "发送失败")
		slog.Error("send failed", "err", err)
		return
	}

	// 先 ack 给发送方
	c.respond(seq, 2003, map[string]any{
		"client_msg_id": clientMsgID,
		"msg_id":        msg.ID,
		"seq":           msg.Seq,
		"created_at":    msg.CreatedAt,
	})

	// 重发不重复 fanout
	if isDup {
		return
	}

	if c.srv.mobilePushWake != nil {
		select {
		case c.srv.mobilePushWake <- struct{}{}:
		default:
		}
	}

	// 推给会话内所有人
	push := Frame{Cmd: PushNewMessage}
	raw, _ := json.Marshal(msg)
	push.Data = raw

	members, _ := c.srv.store.conversationMembers(ctx, cid)
	for _, uid := range members {
		c.hub.pushTo(uid, push)
	}

	// @ 提醒：只推给被 @ 且确实在群里的人
	mentions := c.srv.store.FilterMentions(ctx, cid, ParseMentions(content))
	for _, uid := range mentions {
		if uid == c.uid {
			continue
		}
		c.hub.pushTo(uid, Frame{Cmd: PushMention, Data: mustJSON(map[string]any{
			"cid": cid, "c2c": false, "seq": msg.Seq,
			"from_uid": c.uid, "content": content,
		})})
	}
}

// parsePeer 从 c2c_A_B 里取出"对方"的 uid。
func parsePeer(cid string, me int64) (int64, bool) {
	a, b, ok := parseC2CPair(cid)
	if !ok {
		return 0, false
	}
	switch me {
	case a:
		return b, true
	case b:
		return a, true
	}
	return 0, false
}
