package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// ─── 撤回 ───────────────────────────────────────────────
//
// 三个校验，缺一不可：
//   1. 时间窗：**服务端**时间，客户端时间随便改都能绕过
//   2. 权限：本人可撤，群管理员/群主可撤他人的（要留 recalled_by 审计）
//   3. 幂等：重复撤回返回成功，不报错
//
// 撤回后消息不物理删除，只把 status 置 1 并清空正文。
// 客户端渲染成「xxx 撤回了一条消息」占位。

const RecallWindow = 2 * time.Minute

// RecallMessage 撤回一条消息。
func (s *Store) RecallMessage(ctx ctxT, cid string, operator, msgID int64) (*Message, error) {
	var m Message
	var status int
	var createdAt int64
	err := s.db.QueryRowContext(ctx, `
SELECT id, conversation_id, seq, from_uid, client_msg_id, kind, content, created_at, COALESCE(status,0)
  FROM messages WHERE id = ? AND conversation_id = ?`, msgID, cid).
		Scan(&m.ID, &m.ConversationID, &m.Seq, &m.FromUID, &m.ClientMsgID,
			&m.Kind, &m.Content, &createdAt, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errors.New("消息不存在")
	}
	if err != nil {
		return nil, err
	}

	// 幂等：已撤回直接当成功
	if status == 1 {
		m.Status = 1
		return &m, nil
	}

	// 权限
	if operator != m.FromUID {
		if gid, isGroup := parseGroupCID(cid); isGroup {
			role, ok, _ := s.memberRole(ctx, gid, operator)
			if !ok || role < RoleAdmin {
				return nil, ErrRecallPerm
			}
		} else {
			return nil, ErrRecallPerm
		}
	}

	// 时间窗 —— 只对撤回自己的消息生效；管理员清理违规消息不受限
	if operator == m.FromUID && nowMs()-createdAt > RecallWindow.Milliseconds() {
		return nil, ErrRecallWindow
	}

	now := nowMs()
	if _, err := s.db.ExecContext(ctx, `
UPDATE messages SET status = 1, recalled_at = ?, recalled_by = ? WHERE id = ?`,
		now, operator, msgID); err != nil {
		return nil, err
	}

	m.Status = 1
	m.RecalledBy = operator
	m.RecalledAt = now
	m.Content = "" // 广播出去时不带原文
	return &m, nil
}

// RecallPayload 给客户端渲染占位用的最小信息。
func RecallPayload(m *Message, operator int64) map[string]any {
	op, _ := json.Marshal(operator)
	_ = op
	return map[string]any{
		"cid":         m.ConversationID,
		"msg_id":      m.ID,
		"seq":         m.Seq,
		"operator":    operator,
		"recalled_at": m.RecalledAt,
	}
}

// ─── @ 提及 ─────────────────────────────────────────────
//
// 存在消息 content 的 JSON 里：
//   {"text":"@张三 看这个","at":[3]}
//
// 服务端只做两件事：
//   1. 把被 @ 的 uid 抽出来，给在线端推强提醒
//   2. 校验 at 里的 uid 确实在群里（防止乱 @ 陌生人）

// ParseMentions 从消息内容里取 at 列表。
func ParseMentions(content string) []int64 {
	var body struct {
		At []int64 `json:"at"`
	}
	if err := json.Unmarshal([]byte(content), &body); err != nil {
		return nil
	}
	out := make([]int64, 0, len(body.At))
	seen := map[int64]bool{}
	for _, uid := range body.At {
		if uid > 0 && !seen[uid] {
			seen[uid] = true
			out = append(out, uid)
		}
	}
	return out
}

// FilterMentions 只保留真正的群成员。
func (s *Store) FilterMentions(ctx ctxT, cid string, uids []int64) []int64 {
	if len(uids) == 0 {
		return nil
	}
	gid, isGroup := parseGroupCID(cid)
	if !isGroup {
		// 单聊不支持 @，全部过滤掉
		return nil
	}
	members, err := s.conversationMembers(ctx, cid)
	if err != nil {
		return nil
	}
	ok := map[int64]bool{}
	for _, uid := range members {
		ok[uid] = true
	}
	out := make([]int64, 0, len(uids))
	for _, uid := range uids {
		if ok[uid] {
			out = append(out, uid)
		}
	}
	_ = gid
	return out
}
