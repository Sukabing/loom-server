package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sort"
	"sync"
	"time"
)

// ─── 输入状态（typing）──────────────────────────────────
//
// 输入状态是一次性的瞬时信号，全部只在内存里。落库只会把历史表、未读、
// 通知搅浑，而且重启后本来就该从零开始 —— 没人会在重启后还"正在输入"。
//
//	维护粒度：(cid, uid, device)，同一个人的手机和平板可以各自在打字
//	过期    ：到点即视为不在输入；查询/上报时惰性清扫 + 后台定时清扫
//	版本    ：按 cid 单调递增，由服务端在"收到上报的顺序"上分配，
//	          客户端据此丢弃延迟到达的旧事件
//
// 上行 1005（Typing），下行 3009（PushTyping）。

const (
	// typingTTLDefaultMS 是客户端省略 ttl_ms 时的存活时长。
	typingTTLDefaultMS = 8000
	// typingTTLMinMS / typingTTLMaxMS 是服务端允许的范围：
	// 太短会让面板来回闪，太长会让"正在输入"在对方已经停下后继续挂着。
	typingTTLMinMS = 2000
	typingTTLMaxMS = 15000
	// typingSweepEvery 是后台清扫周期。取 500ms：过期最多晚半秒收回。
	typingSweepEvery = 500 * time.Millisecond
	// typingProtocolVersion 是 /api/capabilities 报出去的协议版本。
	typingProtocolVersion = 1
)

// typingKey 是一台设备在一个会话里的身份。
type typingKey struct {
	uid    int64
	device string
}

// typingExpired 是一条被清掉的状态。调用方拿它补一条 broadcast false：
// 清掉状态和告诉别人"他停了"是两件事，只有后者能让对方的面板消失。
type typingExpired struct {
	CID     string
	UID     int64
	Device  string
	Version int64
}

// typingUser 是 HTTP 快照里的一条，按 uid 聚合（一个人只有一个面板）。
type typingUser struct {
	UID         int64 `json:"uid"`
	Typing      bool  `json:"typing"`
	RemainingMS int64 `json:"remaining_ms"`
}

// typingOutcome 是一次上报的结果。
//
// Changed=false 表示这条上报没有改变状态，只是把同一个状态续了期 ——
// 这种重复上报不分配新版本，只广播一次"续期"，否则每次心跳都会让别人
// 手里的状态"变旧"，白白制造乱序。
type typingOutcome struct {
	Version  int64
	ExpireAt int64
	Typing   bool
	Changed  bool
}

// TypingManager 是输入状态的唯一存放处。
//
// 一把锁就够：所有操作都是对两张 map 的短临界区访问，唯一的外部调用是
// 读时钟（clock），不会在锁里碰数据库或网络。
type TypingManager struct {
	mu       sync.Mutex
	versions map[string]int64               // cid → 已分配到的版本号
	states   map[string]map[typingKey]int64 // cid → 设备 → 过期时刻（毫秒）
	clock    func() time.Time               // 测试可注入，生产是 time.Now
}

func newTypingManager(clock func() time.Time) *TypingManager {
	if clock == nil {
		clock = time.Now
	}
	return &TypingManager{
		versions: make(map[string]int64),
		states:   make(map[string]map[typingKey]int64),
		clock:    clock,
	}
}

func (m *TypingManager) nowMS() int64 { return m.clock().UnixMilli() }

// bumpLocked 分配下一个版本号。版本只在"状态真的变了"的时候前进，
// 调用方必须已经持有 m.mu。
func (m *TypingManager) bumpLocked(cid string) int64 {
	m.versions[cid]++
	return m.versions[cid]
}

// apply 落一次上报。typing=false 立即清除该设备；typing=true 写入过期时刻，
// 同一设备重复上报只续期。
func (m *TypingManager) apply(cid string, uid int64, device string, typing bool, ttlMS int) typingOutcome {
	now := m.nowMS()
	m.mu.Lock()
	defer m.mu.Unlock()

	set := m.states[cid]
	k := typingKey{uid: uid, device: device}
	expireAt, exists := int64(0), false
	if set != nil {
		expireAt, exists = set[k]
	}
	alive := exists && expireAt > now

	if !typing {
		// 本来就没有这条状态：什么都不用做，也别浪费一个版本号。
		if !exists {
			return typingOutcome{Version: m.versions[cid], Typing: false, Changed: false}
		}
		delete(set, k)
		if len(set) == 0 {
			delete(m.states, cid)
		}
		// false 一定要带新版本：它要能压住此前任何一条 true。
		return typingOutcome{Version: m.bumpLocked(cid), Typing: false, Changed: true}
	}

	exp := now + int64(ttlMS)
	if set == nil {
		set = make(map[typingKey]int64, 2)
		m.states[cid] = set
	}
	set[k] = exp
	if alive {
		// 续期：版本不涨，别人手里的状态不变旧。
		return typingOutcome{Version: m.versions[cid], ExpireAt: exp, Typing: true, Changed: false}
	}
	return typingOutcome{Version: m.bumpLocked(cid), ExpireAt: exp, Typing: true, Changed: true}
}

// purgeLocked 清掉某个会话里已过期的条目，同一个 cid 只涨一个版本。
// 调用方必须已经持有 m.mu。
func (m *TypingManager) purgeLocked(cid string, now int64) []typingExpired {
	set := m.states[cid]
	if len(set) == 0 {
		return nil
	}
	var out []typingExpired
	for k, exp := range set {
		if exp > now {
			continue
		}
		delete(set, k)
		out = append(out, typingExpired{CID: cid, UID: k.uid, Device: k.device})
	}
	if len(set) == 0 {
		delete(m.states, cid)
	}
	if len(out) > 0 {
		v := m.bumpLocked(cid)
		for i := range out {
			out[i].Version = v
		}
	}
	return out
}

// snapshot 给 HTTP 查询用：只剩未过期且 typing=true 的条目。
// 顺手把过期的清掉，并把清单交给调用方去补广播。
func (m *TypingManager) snapshot(cid string) (version int64, users []typingUser, expired []typingExpired) {
	now := m.nowMS()
	m.mu.Lock()
	defer m.mu.Unlock()

	expired = m.purgeLocked(cid, now)
	// 一个人的多台设备合成一条：面板上只有一个"正在输入"，
	// 取最晚过期的那个，谁还在打字都算他在打字。
	best := make(map[int64]int64, 4)
	for k, exp := range m.states[cid] {
		if exp <= now {
			continue
		}
		if exp > best[k.uid] {
			best[k.uid] = exp
		}
	}
	users = make([]typingUser, 0, len(best))
	for uid, exp := range best {
		users = append(users, typingUser{UID: uid, Typing: true, RemainingMS: exp - now})
	}
	sort.Slice(users, func(i, j int) bool { return users[i].UID < users[j].UID })
	return m.versions[cid], users, expired
}

// purgeAll 清掉所有会话里已过期的条目，给后台清扫器用。
func (m *TypingManager) purgeAll() []typingExpired {
	now := m.nowMS()
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []typingExpired
	for cid := range m.states {
		out = append(out, m.purgeLocked(cid, now)...)
	}
	return out
}

// clearConn 在一台连接断开时收回它留下的所有状态，返回要补广播的清单。
func (m *TypingManager) clearConn(uid int64, device string) []typingExpired {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := typingKey{uid: uid, device: device}
	var out []typingExpired
	for cid, set := range m.states {
		if _, ok := set[k]; !ok {
			continue
		}
		delete(set, k)
		if len(set) == 0 {
			delete(m.states, cid)
		}
		out = append(out, typingExpired{CID: cid, UID: uid, Device: device, Version: m.bumpLocked(cid)})
	}
	return out
}

// ─── 挂到 Server 上 ─────────────────────────────────────

// typingState 懒初始化。服务端在测试里经常直接写成 &Server{...}，
// 不该为了让输入状态能用就在每个测试里补一行初始化。
func (s *Server) typingState() *TypingManager {
	s.typingOnce.Do(func() {
		s.typingMgr = newTypingManager(s.typingClock)
	})
	return s.typingMgr
}

// typingReq 是 1005（Typing）的 data。
//
// Typing 用指针是为了区分"显式 false"和"字段没给"：前者要立刻清状态，
// 后者是坏帧，得回错误而不是悄悄当成 false。
type typingReq struct {
	CID    string `json:"cid"`
	Typing *bool  `json:"typing"`
	TTLMS  int    `json:"ttl_ms"`
}

// clampTypingTTL 把客户端给的 ttl 夹进 [2000, 15000]，省略（或非正数）
// 用默认 8000。
func clampTypingTTL(ms int) int {
	switch {
	case ms <= 0:
		return typingTTLDefaultMS
	case ms < typingTTLMinMS:
		return typingTTLMinMS
	case ms > typingTTLMaxMS:
		return typingTTLMaxMS
	}
	return ms
}

// handleTyping 处理 1005：先过会话授权，再改内存状态，最后广播。
//
// 顺序不能反 —— 否则局外人也能把自己的"正在输入"塞进别人的会话。
// 被拒时只回发送者一个错误帧（cmd 2005 = 1005+1000），一条都不广播。
func (c *Client) handleTyping(seq int64, req typingReq) {
	if c.srv == nil || req.Typing == nil {
		c.respondErr(seq, CmdTyping+1000, 1002, "typing 字段无效")
		return
	}
	if req.CID == "" || len(req.CID) > 128 || c.uid <= 0 || c.device == "" {
		c.respondErr(seq, CmdTyping+1000, 1002, "cid 或设备信息无效")
		return
	}

	ctx := context.Background()
	if err := c.srv.store.AuthorizeConversation(ctx, req.CID, c.uid); err != nil {
		if errors.Is(err, ErrNoAccess) {
			c.respondErr(seq, CmdTyping+1000, codeNoAccess, "无权访问该会话")
		} else {
			c.respondErr(seq, CmdTyping+1000, 5001, "上报失败")
		}
		return
	}

	out := c.srv.typingState().apply(req.CID, c.uid, c.device, *req.Typing, clampTypingTTL(req.TTLMS))
	if !out.Typing && !out.Changed {
		// 本来就是"不在输入"，这次 false 什么都没改变 —— 不发帧。
		// 真要发也只能带一个更旧的版本号，对方还得先判断要不要丢。
		return
	}
	// 续期也要广播：接收端是靠 expire_at 自己计时的，不刷新的话
	// 对方还在打字，面板却先一步消失了。注意版本号不变。
	c.srv.broadcastTyping(ctx, req.CID, c.uid, c.device, out.Typing, out.Version, out.ExpireAt)
}

// broadcastTyping 把一次输入状态变化推给会话成员。
//
// 收件人里不含发送者本设备（自己知道自己在打字），但同账号的其他设备
// 要看得到 —— 手机上打字，平板上的会话列表也该显示。
func (s *Server) broadcastTyping(ctx context.Context, cid string, uid int64, device string, typing bool, version, expireAt int64) {
	if s.hub == nil || s.store == nil {
		return
	}
	if !typing {
		// false 一律带 0：客户端不该再看一个已经不成立的过期时刻
		expireAt = 0
	}
	frame := Frame{Cmd: PushTyping, Data: mustJSON(map[string]any{
		"cid":       cid,
		"uid":       uid,
		"device_id": device,
		"typing":    typing,
		"version":   version,
		"expire_at": expireAt,
	})}
	members, err := s.store.conversationMembers(ctx, cid)
	if err != nil {
		// 成员查不出来就不推：宁可丢这一帧，也不要推给错的人
		slog.Error("typing 广播查成员失败", "cid", cid, "err", err)
		return
	}
	for _, member := range members {
		if member == uid {
			s.hub.pushToExceptDevice(member, device, frame)
			continue
		}
		s.hub.pushTo(member, frame)
	}
}

// clearTypingForConn 在一条连接断开时收回它留下的所有输入状态。
// 不这么做的话，网断了的人会在对方屏幕上一直"正在输入"。
func (s *Server) clearTypingForConn(uid int64, device string) {
	if s == nil || s.store == nil || device == "" {
		return
	}
	expired := s.typingState().clearConn(uid, device)
	if len(expired) == 0 {
		return
	}
	ctx := context.Background()
	for _, ex := range expired {
		s.broadcastTyping(ctx, ex.CID, ex.UID, ex.Device, false, ex.Version, 0)
	}
}

// runTypingSweeper 定时把过期状态收掉并补一条 false。
// 惰性清扫只在有人查询/上报时才发生，掉线的人等不到那一刻。
func (s *Server) runTypingSweeper(ctx context.Context) {
	t := time.NewTicker(typingSweepEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.sweepTyping()
		}
	}
}

// sweepTyping 是清扫器的单步。测试里也直接调它，不必等真实时间。
func (s *Server) sweepTyping() {
	for _, ex := range s.typingState().purgeAll() {
		s.broadcastTyping(context.Background(), ex.CID, ex.UID, ex.Device, false, ex.Version, 0)
	}
}

// ─── HTTP ────────────────────────────────────────────────

// handleCapabilities 是能力探测端点。
//
// 老客户端（不认识 typing 的那批）也会来打它，所以返回必须稳定：
// 只加字段、不改字段含义，键名和值都写死，不查库、不带时间戳。
func (s *Server) handleCapabilities(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{
		"typing":         true,
		"typing_version": typingProtocolVersion,
		// 账号 ID：老客户端忽略未知字段，新客户端据此显示领取/修改入口。
		"custom_id": true,
		// false = 旧 4 位 alias 已经停止公开解析，客户端/Agent 应只认 custom_id。
		"legacy_alias": !s.store.legacyAliasDisabledNow(),
	})
}

// handleTypingSnapshot 是"现在谁在输入"的主动查询版：
// 客户端刚打开会话、或者本地状态丢了，靠它一次性对齐。
func (s *Server) handleTypingSnapshot(w http.ResponseWriter, r *http.Request) {
	cid := r.PathValue("cid")
	if cid == "" || len(cid) > 128 {
		writeErr(w, 400, 1002, "cid 无效")
		return
	}
	if !s.authorizeConversation(w, r, cid) {
		return
	}

	version, users, expired := s.typingState().snapshot(cid)
	// 有人来问，说明会话正开着：顺手把刚过期的补广播出去（惰性清理）。
	ctx := r.Context()
	for _, ex := range expired {
		s.broadcastTyping(ctx, ex.CID, ex.UID, ex.Device, false, ex.Version, 0)
	}
	writeJSON(w, 200, map[string]any{"version": version, "users": users})
}
