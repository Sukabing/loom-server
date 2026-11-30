package main

import (
	"context"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// ─── 在线状态（presence）─────────────────────────────────
//
// 在线状态只用于单聊："对方现在能不能马上收到消息"。
// 它不是一个可枚举的列表接口 —— 群聊里谁在线属于隐私边界之外的东西，
// 这里只回答"某一个 uid"和"我能不能问"。
//
// 判定依据是内存里的 WebSocket 连接，不落库、不写事件、不广播：
//
//	一条连接在 presenceHeartbeatTTL 内有过任何数据帧或心跳（pong），
//	就算"活跃且心跳有效"；同一账号有多条连接时任一有效即在线。
//	连接断开时 Hub 会把最后活跃时刻记进 lastSeen，作为离线时间的兜底。
//
// 心跳复用 ws.go 里已有的 ping/pong 与读超时，不另起一套计时器：
// 服务端每 wsPingEvery 发一次 ping，客户端回 pong 会刷新 lastActive；
// 连续三个周期没有任何动静就视为过期（不必等 TCP 超时把连接收掉）。

const (
	presenceStateOnline  = "online"
	presenceStateOffline = "offline"
	// presenceStateUnknown 表示本进程根本没有在线状态子系统（降级/未初始化）。
	// 客户端应当"不显示在线标记"，而不是把它当成一个确定的离线。
	presenceStateUnknown = "unknown"

	// presenceHeartbeatTTL 是心跳有效期：三个 ping 周期。
	// 取 90s 而不是 120s（读超时），让状态先于连接回收变成离线，
	// 避免"TCP 还挂着但对方早就收不到消息"的假在线。
	presenceHeartbeatTTL = 90 * time.Second
)

// handleUserRouteFallback 接管 /api/users/ 下没有被更具体路由命中的请求。
// 目前只有一条：GET /api/users/{uid}/online。
//
// 之所以需要它，见 routes() 里的注释 —— 是 net/http 路由树的具体性
// 判定和 by-alias 路径撞车，不是接口设计想绕路。
func (s *Server) handleUserRouteFallback(w http.ResponseWriter, r *http.Request) {
	rest, ok := strings.CutPrefix(r.URL.Path, "/api/users/")
	if ok && r.Method == http.MethodGet {
		if uidText, matched := strings.CutSuffix(rest, "/online"); matched && !strings.Contains(uidText, "/") {
			if uid, err := strconv.ParseInt(uidText, 10, 64); err == nil && uid > 0 {
				r.SetPathValue("uid", uidText)
				s.requireAuth(s.handleUserOnline)(w, r)
				return
			}
		}
	}
	http.NotFound(w, r)
}

// presenceWindow 返回心跳判定窗口。测试可以把它调小，生产用默认值。
func (s *Server) presenceWindow() time.Duration {
	if s.presenceTTL > 0 {
		return s.presenceTTL
	}
	return presenceHeartbeatTTL
}

// accountPresence 聚合某个账号的所有连接。
//
// 返回 lastActive 是"这个账号最近一次被看到的毫秒时刻"（包括已经断开的
// 连接留下的记录），online 表示当前是否存在心跳有效的连接。
//
// 函数内部持读锁遍历连接；lastActive 字段本身是 atomic，读它不用写锁。
func (h *Hub) accountPresence(uid int64, now time.Time, ttl time.Duration) (lastActive int64, online bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if seen := h.lastSeen[uid]; seen > lastActive {
		lastActive = seen
	}
	limit := now.UnixMilli() - ttl.Milliseconds()
	for c := range h.clients[uid] {
		ts := c.lastActive.Load()
		if ts > lastActive {
			lastActive = ts
		}
		if ts > limit {
			online = true
		}
	}
	return lastActive, online
}

// onlineAccounts 数"有心跳有效连接"的账号数。
//
// 它和 OnlineCount 不是一回事：同一个人在手机 + 平板上重连过，
// 连接数是 2，账号数是 1。状态页必须分开报，否则"在线人数"会虚高。
func (h *Hub) onlineAccounts(now time.Time, ttl time.Duration) int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	limit := now.UnixMilli() - ttl.Milliseconds()
	count := 0
	for _, set := range h.clients {
		for c := range set {
			if c.lastActive.Load() > limit {
				count++
				break
			}
		}
	}
	return count
}

// onlineConnections / onlineAccounts 是状态页用的两个数字，故意分开：
// 前者是"现在有几条 WS 连接"，后者是"现在有几个账号在线"。
func (s *Server) onlineConnections() int {
	if s.hub == nil {
		return 0
	}
	return s.hub.OnlineCount()
}

func (s *Server) onlineAccounts() int {
	if s.hub == nil {
		return 0
	}
	return s.hub.onlineAccounts(time.Now(), s.presenceWindow())
}

// presenceOf 给出单个账号的状态、最后活跃时间。
//
// 离线时 last_seen_at 退到 devices.last_seen：进程重启后内存里的记录
// 会丢，但"上次登录/活动"还在库里，比一律回 0 有用；确实没有记录才是 0。
func (s *Server) presenceOf(ctx context.Context, uid int64) (state string, online bool, lastSeenAt int64) {
	if s.hub == nil {
		return presenceStateUnknown, false, 0
	}
	lastActive, online := s.hub.accountPresence(uid, time.Now(), s.presenceWindow())
	if online {
		return presenceStateOnline, true, lastActive
	}
	var deviceSeen int64
	if err := s.store.db.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(last_seen), 0) FROM devices WHERE uid = ?`, uid).
		Scan(&deviceSeen); err == nil && deviceSeen > lastActive {
		lastActive = deviceSeen
	}
	return presenceStateOffline, false, lastActive
}

// handleUserOnline 是 GET /api/users/{uid}/online。
//
// 鉴权只有两条路（见 Store.AuthorizePresence）：互为好友，或者两人之间
// 已经有过单聊。其余情况 —— 包括"目标不存在" —— 一律 403 且文案相同，
// 免得这个接口被拿来枚举谁注册过。
func (s *Server) handleUserOnline(w http.ResponseWriter, r *http.Request) {
	target, err := strconv.ParseInt(r.PathValue("uid"), 10, 64)
	if err != nil || target <= 0 {
		writeErr(w, 400, 1001, "uid 非法")
		return
	}
	viewer := uidFrom(r)
	allowed, err := s.store.AuthorizePresence(r.Context(), viewer, target)
	if err != nil {
		slog.Error("authorize presence failed", "viewer", viewer, "target", target, "err", err)
		writeErr(w, 500, 5001, "服务端错误")
		return
	}
	if !allowed {
		writeErr(w, 403, codeNoAccess, "无权查询该用户的在线状态")
		return
	}
	state, online, lastSeen := s.presenceOf(r.Context(), target)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, map[string]any{
		"uid":          target,
		"online":       online,
		"state":        state,
		"last_seen_at": lastSeen,
	})
}
