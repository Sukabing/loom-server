package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestFileReferencesRequireAccess(t *testing.T) {
	server, _, outsider, _ := newUploadTestHandler(t, 1<<20)
	ctx := t.Context()
	for range 8 {
		if _, _, _, err := server.store.CreateAccessKey(ctx, "padding"); err != nil {
			t.Fatal(err)
		}
	}
	_, _, owner, err := server.store.CreateAccessKey(ctx, "owner")
	if err != nil {
		t.Fatal(err)
	}
	_, _, recipient, err := server.store.CreateAccessKey(ctx, "recipient")
	if err != nil {
		t.Fatal(err)
	}
	meta := FileMeta{ID: "f_0123456789ABCDEF", MD5: "test-hash", Size: 4, Mime: "image/png", UploaderUID: owner}
	if err := server.store.SaveFileMeta(ctx, &meta); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"file_id":%q}`, meta.ID)
	if _, _, err := server.store.SendMessage(ctx, C2CID(outsider, owner), outsider, "d", "refused", 2, body); !errors.Is(err, ErrNoAccess) {
		t.Fatalf("attachment reference without access: %v", err)
	}
	cid := C2CID(owner, recipient)
	msg, _, err := server.store.SendMessage(ctx, cid, owner, "d", "file", 2, body)
	if err != nil {
		t.Fatal(err)
	}
	check := func(uid int64, want bool) {
		t.Helper()
		ok, err := server.store.CanReadFile(ctx, meta.ID, uid)
		if err != nil || ok != want {
			t.Fatalf("access uid %d = %v, want %v, error %v", uid, ok, want, err)
		}
	}
	check(outsider, false)
	check(recipient, true)
	if _, _, err := server.store.SendMessage(ctx, C2CID(outsider, owner), outsider, "d", "plain", 1, body); err != nil {
		t.Fatal(err)
	}
	check(outsider, false)
	if _, err := server.store.RecallMessage(ctx, cid, owner, msg.ID); err != nil {
		t.Fatal(err)
	}
	check(recipient, false)
	check(owner, true)

	meta.UploaderUID = outsider
	if err := server.store.SaveFileMeta(ctx, &meta); err != nil {
		t.Fatal(err)
	}
	check(outsider, true)
	check(owner, true)
	if _, _, err := server.store.SendMessage(ctx, C2CID(outsider, owner), outsider, "d", "re-uploaded", 2, body); err != nil {
		t.Fatal(err)
	}
}

func TestResourceBudgets(t *testing.T) {
	server, _, uid, _ := newUploadTestHandler(t, 1<<20)
	server.adminWebUI = true
	handler := server.routes()
	req := httptest.NewRequest(http.MethodPost, "/admin/api/login", strings.NewReader(`{"token":"`+strings.Repeat("x", 66<<10)+`"}`))
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, req)
	if res.Code != http.StatusBadRequest {
		t.Fatalf("oversized admin request = %d", res.Code)
	}
	_, _, peer, err := server.store.CreateAccessKey(t.Context(), "peer")
	if err != nil {
		t.Fatal(err)
	}
	cid := C2CID(uid, peer)
	for i := range 35 {
		if _, _, err := server.store.SendMessage(t.Context(), cid, uid, "d", fmt.Sprint(i), 1, strings.Repeat("中", 5000)); err != nil {
			t.Fatal(err)
		}
	}
	var after int64
	for after < 35 {
		page, err := server.store.MessagesAfter(t.Context(), cid, after, 200)
		if err != nil || len(page) == 0 || len(page) >= 35 || page[0].Seq != after+1 {
			t.Fatalf("invalid page after %d, size=%d: %v", after, len(page), err)
		}
		after = page[len(page)-1].Seq
	}
	c := &Client{send: make(chan []byte, 16)}
	frame := make([]byte, 650<<10)
	c.enqueue(frame)
	c.enqueue(frame)
	if len(c.send) != 1 || c.queuedBytes.Load() != int64(len(frame)) {
		t.Fatalf("WebSocket byte budget exceeded: %d bytes", c.queuedBytes.Load())
	}
	res = httptest.NewRecorder()
	limitRequests(1, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})).ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/health", nil))
	if res.Code != http.StatusNoContent {
		t.Fatalf("request admission = %d", res.Code)
	}
}

func TestUntrustedProxyHeaders(t *testing.T) {
	t.Setenv("LOOM_TRUSTED_PROXY_IPS", "127.0.0.1")
	req := httptest.NewRequest(http.MethodPost, "/api/auth/login", nil)
	req.RemoteAddr = "192.0.2.12:5000"
	req.Header.Add("X-Forwarded-For", "192.0.2.30, 192.0.2.21")
	if got := clientIP(req); got != "192.0.2.12" {
		t.Fatalf("trusted header from unconfigured peer: %s", got)
	}
	req.RemoteAddr = "127.0.0.1:5000"
	if got := clientIP(req); got != "192.0.2.21" {
		t.Fatalf("did not use last validated proxy hop: %s", got)
	}
}

func TestCommentCursor(t *testing.T) {
	server, handler, uid, login := newUploadTestHandler(t, 1<<20)
	post, err := server.store.CreatePost(t.Context(), uid, "test", nil, PostPublic)
	if err != nil {
		t.Fatal(err)
	}
	for range 101 {
		if _, err = server.store.AddComment(t.Context(), uid, post.ID, "comment"); err != nil {
			t.Fatal(err)
		}
	}
	var cursor int64
	for _, count := range []int{100, 1} {
		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/posts/%d/comments?after_id=%d", post.ID, cursor), nil)
		req.Header.Set("Authorization", "Bearer "+login.Token)
		req.Header.Set("X-Device-Id", login.DeviceID)
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		var page struct {
			Comments []PostComment
			More     bool  `json:"has_more"`
			Next     int64 `json:"next_after_id"`
		}
		if res.Code != http.StatusOK || json.Unmarshal(res.Body.Bytes(), &page) != nil ||
			len(page.Comments) != count || page.More != (count == 100) || page.Next <= cursor {
			t.Fatalf("unexpected page status %d, size %d, cursor %d", res.Code, len(page.Comments), page.Next)
		}
		cursor = page.Next
	}
}

func TestWebSocketSessionRechecked(t *testing.T) {
	server, _, uid, login := newUploadTestHandler(t, 1<<20)
	token, err := ParseToken(login.Token)
	if err != nil {
		t.Fatal(err)
	}
	client := &Client{srv: server, uid: uid, device: login.DeviceID, session: token}
	if !client.sessionCurrent() {
		t.Fatal("valid session rejected")
	}
	if err := server.store.RemoveDevice(t.Context(), uid, login.DeviceID); err != nil {
		t.Fatal(err)
	}
	if client.sessionCurrent() {
		t.Fatal("removed device retained WebSocket access")
	}
}
