package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAttachmentUploadDownloadBackupAndEviction(t *testing.T) {
	s, handler, owner, login := newUploadTestHandler(t, 1024)
	ctx := t.Context()
	uploadAs := func(identity loginResp, contents string) FileMeta {
		t.Helper()
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, uploadRequest(identity, "attachment.txt", int64(len(contents)), strings.NewReader(contents)))
		var response struct{ File FileMeta }
		if res.Code != http.StatusOK || json.Unmarshal(res.Body.Bytes(), &response) != nil ||
			len(response.File.ID) != 34 {
			t.Fatalf("upload failed: %d: %s", res.Code, res.Body.String())
		}
		return response.File
	}
	upload := func(contents string) FileMeta { return uploadAs(login, contents) }
	request := func(path string, identity loginResp) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if identity.Token != "" {
			req.Header.Set("Authorization", "Bearer "+identity.Token)
			req.Header.Set("X-Device-Id", identity.DeviceID)
		}
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		return res
	}
	old := upload("oldest")
	recent := upload("recent")
	if _, err := s.store.db.ExecContext(ctx, `UPDATE files SET created_at=0 WHERE id=?`, old.ID); err != nil {
		t.Fatal(err)
	}
	key, _, recipient, err := s.store.CreateAccessKey(ctx, "recipient")
	if err != nil {
		t.Fatal(err)
	}
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(
		fmt.Sprintf(`{"key":%q,"device_uuid":"recipient","device_fp":"recipient","platform":"linux"}`, key))))
	var peer loginResp
	if res.Code != http.StatusOK || json.Unmarshal(res.Body.Bytes(), &peer) != nil || peer.Token == "" {
		t.Fatal("recipient login failed")
	}
	if got := request("/api/files/"+old.ID, peer); got.Code != http.StatusNotFound {
		t.Fatalf("unshared attachment: HTTP %d", got.Code)
	}
	cid := C2CID(owner, recipient)
	if _, _, err := s.store.SendMessage(ctx, cid, owner, login.DeviceID, "attachment-1", 2, fmt.Sprintf(`{"file_id":%q}`, old.ID)); err != nil {
		t.Fatal(err)
	}
	if got := request("/api/files/"+old.ID, peer); got.Code != http.StatusOK || got.Body.String() != "oldest" {
		t.Fatalf("download failed: %d %q", got.Code, got.Body.String())
	}
	if got := request("/api/server/status", loginResp{}); got.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status: HTTP %d", got.Code)
	}
	// 只有上传记录、从没在消息里引用的账号：清理后权限也要从清理记录还原，
	// file_uploaders 会跟着 files 行级联删除，不能拿它当依据。
	onlyKey, _, _, err := s.store.CreateAccessKey(ctx, "uploader-only")
	if err != nil {
		t.Fatal(err)
	}
	res = httptest.NewRecorder()
	handler.ServeHTTP(res, httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(
		fmt.Sprintf(`{"key":%q,"device_uuid":"uploader-only","device_fp":"uploader-only","platform":"linux"}`, onlyKey))))
	var onlyLogin loginResp
	if res.Code != http.StatusOK || json.Unmarshal(res.Body.Bytes(), &onlyLogin) != nil || onlyLogin.Token == "" {
		t.Fatal("uploader-only login failed")
	}
	only := uploadAs(onlyLogin, "only-uploaded")
	if _, err := s.store.db.ExecContext(ctx, `UPDATE files SET created_at=0 WHERE id=?`, only.ID); err != nil {
		t.Fatal(err)
	}

	s.backupDir = t.TempDir()
	if err := s.createBackup(ctx, "20261119T000000Z"); err != nil {
		t.Fatal(err)
	}
	backup := filepath.Join(s.backupDir, "20261119T000000Z")
	restored, err := OpenStore(filepath.Join(backup, "loom.db"), 3)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	if rows, err := restored.MessagesAfter(ctx, cid, 0, 10); err != nil || len(rows) != 1 {
		t.Fatalf("restored history: %d rows, %v", len(rows), err)
	}
	rel, err := filepath.Rel(s.files.root, s.files.pathOf(old.ID))
	if err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(backup, "files", rel)); err != nil || string(data) != "oldest" {
		t.Fatalf("backup attachment: %q %v", data, err)
	}

	s.attachmentLimit = recent.Size
	if count, err := s.queueEvictions(ctx); err != nil || count != 2 {
		t.Fatalf("plan: %d %v", count, err)
	}
	// Simulate restart after committing the deletion plan but before unlink.
	if err := s.reconcileFiles(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(s.files.pathOf(old.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old blob remains: %v", err)
	}
	if got := request("/api/files/"+recent.ID, login); got.Code != http.StatusOK {
		t.Fatalf("new attachment removed: HTTP %d", got.Code)
	}
	// 清理过的附件给 410 + 4010，客户端才能和普通 404 区分。
	if got := request("/api/files/"+old.ID, peer); got.Code != http.StatusGone ||
		!strings.Contains(got.Body.String(), `"code":4010`) {
		t.Fatalf("evicted attachment: HTTP %d %s", got.Code, got.Body.String())
	}
	if got := request("/api/files/"+only.ID, onlyLogin); got.Code != http.StatusGone ||
		!strings.Contains(got.Body.String(), `"code":4010`) {
		t.Fatalf("uploader-only evicted attachment: HTTP %d %s", got.Code, got.Body.String())
	}
	if got := request("/api/files/"+only.ID, peer); got.Code != http.StatusNotFound {
		t.Fatalf("unrelated account on evicted attachment: HTTP %d %s", got.Code, got.Body.String())
	}
	// 无权限账号不能因为「清理过」拿到 410，仍然统一 404。
	outsiderKey, _, _, err := s.store.CreateAccessKey(ctx, "outsider")
	if err != nil {
		t.Fatal(err)
	}
	loginRes := httptest.NewRecorder()
	handler.ServeHTTP(loginRes, httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(
		fmt.Sprintf(`{"key":%q,"device_uuid":"outsider","device_fp":"outsider","platform":"linux"}`, outsiderKey))))
	var outsider loginResp
	if loginRes.Code != http.StatusOK || json.Unmarshal(loginRes.Body.Bytes(), &outsider) != nil || outsider.Token == "" {
		t.Fatal("outsider login failed")
	}
	if got := request("/api/files/"+old.ID, outsider); got.Code != http.StatusNotFound {
		t.Fatalf("no-permission evicted attachment: HTTP %d %s", got.Code, got.Body.String())
	}
	if got := request("/api/files/AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", login); got.Code != http.StatusNotFound {
		t.Fatalf("unknown attachment: HTTP %d", got.Code)
	}
	if rows, err := s.store.MessagesAfter(ctx, cid, 0, 10); err != nil || len(rows) != 1 {
		t.Fatalf("live history after eviction: %d rows, %v", len(rows), err)
	}
	for _, test := range []struct {
		identity loginResp
		seeID    bool
	}{{login, true}, {peer, false}} {
		got := request("/api/server/notices", test.identity)
		if got.Code != http.StatusOK || !strings.Contains(got.Body.String(), "cleanup_completed") ||
			strings.Contains(got.Body.String(), old.ID) != test.seeID {
			t.Fatalf("bad notice visibility: %d %s", got.Code, got.Body.String())
		}
	}

	// Orphan publication is the other recoverable crash boundary.
	orphan, _, _, err := s.files.Put(strings.NewReader("no database row"), "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.reconcileFiles(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(s.files.pathOf(orphan)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("orphan remains: %v", err)
	}
}
