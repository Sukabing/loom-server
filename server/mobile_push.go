package main

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"
)

const mobilePushSchema = `
CREATE TABLE IF NOT EXISTS mobile_push_devices (
  device_id TEXT PRIMARY KEY,
  uid INTEGER NOT NULL,
  provider TEXT NOT NULL,
  token TEXT NOT NULL,
  account_scope TEXT NOT NULL,
  channel TEXT NOT NULL DEFAULT '',
  session_epoch INTEGER NOT NULL,
  expires_at INTEGER NOT NULL,
  UNIQUE(provider, token)
);
CREATE TABLE IF NOT EXISTS mobile_push_outbox (
  message_id INTEGER NOT NULL,
  device_id TEXT NOT NULL,
  attempts INTEGER NOT NULL DEFAULT 0,
  next_attempt INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY(message_id, device_id)
);
CREATE INDEX IF NOT EXISTS idx_mobile_push_due ON mobile_push_outbox(next_attempt);
`

type mobilePushProvider interface {
	Name() string
	Send(context.Context, string, mobilePushPayload) error
}

type mobilePushPayload struct {
	ConversationID string
	Sequence       int64
	MessageID      int64
	Account        string
	Channel        string
}

var pushChannelName = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,96}$`)
var pushAccountScope = regexp.MustCompile(`^[a-f0-9]{64}$`)

func (s *Server) handleMobilePushDevice(w http.ResponseWriter, r *http.Request) {
	device, _ := r.Context().Value(ctxDevice).(string)
	if r.Method == http.MethodDelete {
		if _, err := s.store.db.ExecContext(r.Context(),
			"DELETE FROM mobile_push_devices WHERE device_id = ? AND uid = ?", device, uidFrom(r)); err != nil {
			writeErr(w, 500, 5001, "无法清除推送注册")
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if s.mobilePush == nil {
		writeErr(w, 503, 5001, "服务器尚未启用 Android 系统推送")
		return
	}
	var body struct {
		Provider string `json:"provider"`
		Token    string `json:"token"`
		Account  string `json:"account"`
		Channel  string `json:"channel"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := decode(r, &body); err != nil || body.Provider != s.mobilePush.Name() ||
		!pushAccountScope.MatchString(body.Account) ||
		(body.Channel != "" && !pushChannelName.MatchString(body.Channel)) || len(body.Token) < 16 || len(body.Token) > 2048 || strings.ContainsAny(body.Token, ", \t\r\n\x00") {
		writeErr(w, 400, 1001, "推送注册参数无效")
		return
	}
	claims, ok := r.Context().Value(ctxClaims).(claims)
	if !ok {
		writeErr(w, 401, 2002, "无有效登录")
		return
	}
	// A token can belong to a single authenticated device. A client cannot
	// change the UID or device ID through the registration payload.
	err := s.store.registerMobilePush(r.Context(), device, uidFrom(r), body.Provider, body.Token, body.Account, body.Channel, claims.Epoch, claims.Exp)
	if errors.Is(err, ErrNoAccess) {
		writeErr(w, 403, 4012, "仅 Android 设备可注册系统推送")
		return
	}
	if err != nil {
		writeErr(w, 500, 5001, "无法保存推送注册")
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Store) registerMobilePush(ctx context.Context, device string, uid int64, provider, token, account, channel string, epoch, expires int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var platform string
	err = tx.QueryRowContext(ctx, `
SELECT COALESCE(d.platform, '') FROM devices d JOIN users u ON u.uid = d.uid
 WHERE d.device_id = ? AND d.uid = ? AND u.session_epoch = ? AND u.status = 1
`, device, uid, epoch).Scan(&platform)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !strings.EqualFold(platform, "android")) {
		return ErrNoAccess
	}
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM mobile_push_devices WHERE provider=? AND token=? AND device_id<>?", provider, token, device); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO mobile_push_devices(device_id,uid,provider,token,account_scope,channel,session_epoch,expires_at)
VALUES(?,?,?,?,?,?,?,?)
ON CONFLICT(device_id) DO UPDATE SET uid=excluded.uid,provider=excluded.provider,
 token=excluded.token,account_scope=excluded.account_scope,channel=excluded.channel,session_epoch=excluded.session_epoch,expires_at=excluded.expires_at`,
		device, uid, provider, token, account, channel, epoch, expires); err != nil {
		return err
	}
	return tx.Commit()
}

func enqueueMobilePush(ctx context.Context, tx *sql.Tx, id, sender int64, cid string) error {
	group, _ := parseGroupCID(cid)
	a, b, _ := parseC2CPair(cid)
	_, err := tx.ExecContext(ctx, `
INSERT INTO mobile_push_outbox(message_id, device_id)
SELECT ?, p.device_id
 FROM mobile_push_devices p
 JOIN devices d ON d.device_id = p.device_id AND d.uid = p.uid
 JOIN users u ON u.uid = p.uid AND u.session_epoch = p.session_epoch AND u.status = 1
 LEFT JOIN user_conversations uc ON uc.conversation_id = ? AND uc.uid = p.uid
 WHERE p.uid <> ? AND p.expires_at > ?
 AND COALESCE(uc.is_muted, 0) = 0
 AND (p.uid IN (?, ?) OR EXISTS (
   SELECT 1 FROM group_members gm JOIN groups g ON g.id = gm.group_id
    WHERE gm.group_id = ? AND g.status = 0 AND gm.uid = p.uid AND gm.status = 0
 ))
ON CONFLICT DO NOTHING`, id, cid, sender, time.Now().Unix(), a, b, group)
	return err
}

type mobilePushJob struct {
	mobilePushPayload
	device, token string
	uid           int64
	attempts      int
}

func (s *Server) dispatchMobilePush(ctx context.Context) error {
	now := time.Now()
	// Revoke and TTL changes invalidate queued work before it leaves the service.
	_, err := s.store.db.ExecContext(ctx, `DELETE FROM mobile_push_outbox
      WHERE attempts >= 8 OR NOT EXISTS (
        SELECT 1 FROM mobile_push_devices p
        JOIN devices d ON d.device_id = p.device_id AND d.uid = p.uid
        JOIN users u ON u.uid = p.uid AND u.session_epoch = p.session_epoch AND u.status = 1
        JOIN messages m ON m.id = mobile_push_outbox.message_id
        WHERE p.device_id = mobile_push_outbox.device_id AND p.expires_at > ?
          AND m.created_at >= ? AND COALESCE(m.status,0) = 0
      )`, now.Unix(), now.Add(-15*time.Minute).UnixMilli())
	if err != nil {
		return err
	}
	rows, err := s.store.db.QueryContext(ctx, `
SELECT o.message_id, o.device_id, o.attempts, p.uid, p.token, p.account_scope, p.channel, m.conversation_id, m.seq
FROM mobile_push_outbox o JOIN mobile_push_devices p ON p.device_id = o.device_id
JOIN messages m ON m.id = o.message_id
WHERE o.next_attempt <= ? AND p.provider = ?
ORDER BY o.message_id LIMIT 32`, now.UnixMilli(), s.mobilePush.Name())
	if err != nil {
		return err
	}
	var jobs []mobilePushJob
	for rows.Next() {
		var job mobilePushJob
		if err := rows.Scan(&job.MessageID, &job.device, &job.attempts, &job.uid, &job.token,
			&job.Account, &job.Channel, &job.ConversationID, &job.Sequence); err != nil {
			rows.Close()
			return err
		}
		jobs = append(jobs, job)
	}
	scanErr := rows.Err()
	rows.Close()
	if scanErr != nil {
		return scanErr
	}
	for _, job := range jobs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Settings and membership may change after the message was queued.
		err := s.store.AuthorizeConversation(ctx, job.ConversationID, job.uid)
		if err == nil {
			var muted, read bool
			err = s.store.db.QueryRowContext(ctx, `SELECT
              COALESCE((SELECT is_muted FROM user_conversations WHERE uid=? AND conversation_id=?),0),
              COALESCE((SELECT last_read_seq FROM user_conversations WHERE uid=? AND conversation_id=?),0) >= ?`,
				job.uid, job.ConversationID, job.uid, job.ConversationID, job.Sequence).Scan(&muted, &read)
			if err == nil && !muted && !read {
				callCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
				err = s.mobilePush.Send(callCtx, job.token, job.mobilePushPayload)
				cancel()
			}
		}
		if err == nil || errors.Is(err, ErrNoAccess) {
			_, err = s.store.db.ExecContext(ctx, "DELETE FROM mobile_push_outbox WHERE message_id=? AND device_id=?", job.MessageID, job.device)
		} else {
			slog.Warn("mobile push deferred", "attempt", job.attempts+1)
			delay := time.Second * time.Duration(1<<job.attempts)
			_, err = s.store.db.ExecContext(ctx, `UPDATE mobile_push_outbox SET attempts=attempts+1,next_attempt=?
              WHERE message_id=? AND device_id=?`, time.Now().Add(delay).UnixMilli(), job.MessageID, job.device)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) runMobilePush(ctx context.Context) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		if err := s.dispatchMobilePush(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("mobile push outbox scan failed")
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-s.mobilePushWake:
		}
	}
}
