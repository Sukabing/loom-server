package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"
)

const evMessageEdit = 7

var errEditConflict = errors.New("消息已修改，请重新打开编辑")
var errEditForbidden = errors.New("只能编辑自己未撤回的文本消息")

func (s *Store) editMessage(ctx ctxT, cid string, uid, id, expected int64, text string, members []int64) (Message, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Message{}, err
	}
	defer tx.Rollback()
	m, err := scanMessage(tx.QueryRowContext(ctx, messageSelect+" WHERE m.conversation_id = ? AND m.id = ?", cid, id))
	if err != nil {
		return m, err
	}
	if m.FromUID != uid || m.Kind != 1 || m.Status != 0 {
		return m, errEditForbidden
	}

	content := text
	var fields map[string]json.RawMessage
	var previous string
	if json.Unmarshal([]byte(m.Content), &fields) == nil &&
		strings.HasPrefix(string(fields["text"]), "\"") &&
		json.Unmarshal(fields["text"], &previous) == nil {
		if previous == text {
			return m, nil
		}
		fields["text"], _ = json.Marshal(text)
		encoded, err := json.Marshal(fields)
		if err != nil {
			return m, err
		}
		content = string(encoded)
	}
	if content == m.Content {
		return m, nil
	}
	if m.EditedAt != expected {
		return m, errEditConflict
	}

	editedAt := max(nowMs(), m.EditedAt+1)
	updated, err := tx.ExecContext(ctx, "UPDATE messages SET content = ?, edited_at = ? WHERE id = ? AND status = 0 AND edited_at = ?", content, editedAt, id, expected)
	if err != nil {
		return m, err
	}
	if n, err := updated.RowsAffected(); err != nil || n != 1 {
		return m, errEditConflict
	}
	payload, err := json.Marshal(map[string]any{"cid": cid, "msg_id": id})
	if err != nil {
		return m, err
	}
	for _, member := range members {
		if _, err := tx.ExecContext(ctx, "INSERT INTO offline_events(uid,kind,payload,created_at) VALUES(?,?,?,?)", member, evMessageEdit, string(payload), editedAt); err != nil {
			return m, err
		}
	}
	if err := tx.Commit(); err != nil {
		return m, err
	}
	m.Content, m.EditedAt = content, editedAt
	return m, nil
}

func (s *Server) handleEditMessage(w http.ResponseWriter, r *http.Request) {
	cid := r.PathValue("cid")
	if !s.authorizeConversation(w, r, cid) {
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	var body struct {
		Text     string `json:"text"`
		EditedAt int64  `json:"edited_at"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err != nil || id <= 0 || decode(r, &body) != nil || body.EditedAt < 0 {
		writeErr(w, 400, 1001, "编辑请求格式错误")
		return
	}
	text := strings.TrimSpace(body.Text)
	if length := utf8.RuneCountInString(text); length < 1 || length > 5000 {
		writeErr(w, 400, 1001, "消息长度需要 1~5000 字符")
		return
	}
	members, err := s.store.conversationMembers(r.Context(), cid)
	if err != nil {
		writeErr(w, 500, 5001, "无法读取会话成员")
		return
	}
	m, err := s.store.editMessage(r.Context(), cid, uidFrom(r), id, body.EditedAt, text, members)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		writeErr(w, 404, 4003, "消息不存在")
	case errors.Is(err, errEditForbidden):
		writeErr(w, 403, 4010, err.Error())
	case errors.Is(err, errEditConflict):
		writeErr(w, 409, 4003, err.Error())
	case err != nil:
		writeErr(w, 500, 5001, "编辑失败，请重试")
	default:
		if m.EditedAt != body.EditedAt {
			for _, uid := range members {
				s.hub.pushTo(uid, Frame{Cmd: PushEvents, Data: mustJSON(map[string]string{"reason": "message_edited"})})
			}
		}
		writeJSON(w, 200, map[string]any{"message": m})
	}
}

func (s *Server) handleGetMessage(w http.ResponseWriter, r *http.Request) {
	cid := r.PathValue("cid")
	if !s.authorizeConversation(w, r, cid) {
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, 400, 1001, "消息 ID 非法")
		return
	}
	m, err := scanMessage(s.store.db.QueryRowContext(r.Context(), messageSelect+" WHERE m.conversation_id = ? AND m.id = ?", cid, id))
	if errors.Is(err, sql.ErrNoRows) {
		writeErr(w, 404, 4003, "消息不存在")
		return
	}
	if err != nil {
		writeErr(w, 500, 5001, "读取消息失败")
		return
	}
	writeJSON(w, 200, map[string]any{"message": m})
}

// CASE keeps older plain-text messages valid even when they start with a brace.
const searchText = `CASE WHEN json_valid(m.content) THEN COALESCE(json_extract(m.content,'$.text'),m.content) ELSE m.content END`
const searchAttachment = `CASE WHEN json_valid(m.content) THEN COALESCE(json_extract(m.content,'$.name'),'') || char(10) || COALESCE(json_extract(m.content,'$.text'),'') ELSE '' END`

func (s *Server) handleSearchMessages(w http.ResponseWriter, r *http.Request) {
	cid := r.PathValue("cid")
	if !s.authorizeConversation(w, r, cid) {
		return
	}
	q := r.URL.Query()
	term := strings.TrimSpace(q.Get("q"))
	before := int64(0)
	if value := q.Get("before_seq"); value != "" {
		n, err := strconv.ParseInt(value, 10, 64)
		if err != nil || n <= 0 {
			writeErr(w, 400, 1001, "搜索游标非法")
			return
		}
		before = n
	}
	if utf8.RuneCountInString(term) > 100 {
		writeErr(w, 400, 1001, "关键词最多 100 个字符")
		return
	}
	filter := "m.kind = 1 AND instr(lower(" + searchText + "), lower(?)) > 0"
	if q.Get("scope") == "attachments" {
		filter = "m.kind IN (2,5) AND instr(lower(" + searchAttachment + "), lower(?)) > 0"
	} else if q.Get("scope") != "text" || term == "" {
		writeErr(w, 400, 1001, "请输入关键词并选择搜索类型")
		return
	}
	const limit = 30
	rows, err := s.store.db.QueryContext(r.Context(), messageSelect+
		" WHERE m.conversation_id = ? AND m.status = 0 AND (? = 0 OR m.seq < ?) AND "+filter+
		" ORDER BY m.seq DESC LIMIT ?", cid, before, before, term, limit+1)
	if err != nil {
		writeErr(w, 500, 5001, "搜索失败")
		return
	}
	defer rows.Close()
	messages := make([]Message, 0, limit)
	more := false
	for rows.Next() {
		if len(messages) == limit {
			more = true
			break
		}
		m, err := scanMessage(rows)
		if err != nil {
			writeErr(w, 500, 5001, "搜索失败")
			return
		}
		messages = append(messages, m)
	}
	if rows.Err() != nil {
		writeErr(w, 500, 5001, "搜索失败")
		return
	}
	writeJSON(w, 200, map[string]any{"messages": messages, "has_more": more})
}
