package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestEditAndSearchConversationMessages(t *testing.T) {
	e := newPresenceEnv(t)
	alice, aliceToken, aliceDevice := e.user("Alice", "edit-alice")
	bob, bobToken, bobDevice := e.user("Bob", "edit-bob")
	_, outsiderToken, outsiderDevice := e.user("Outsider", "edit-outsider")
	e.befriend(alice, bob)
	cid := C2CID(alice, bob)
	if err := e.store.EnsureConversation(t.Context(), cid); err != nil {
		t.Fatal(err)
	}
	m, _, err := e.store.SendMessage(t.Context(), cid, alice, aliceDevice, "edit-target", 1, `{"text":"old","reply_to":1,"quote":"hidden preview"}`)
	if err != nil {
		t.Fatal(err)
	}
	path := fmt.Sprintf("/api/conversations/%s/messages/%d", cid, m.ID)
	call := func(method, path, body, tok, dev string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+tok)
		r.Header.Set("X-Device-Id", dev)
		w := httptest.NewRecorder()
		e.handler.ServeHTTP(w, r)
		return w
	}
	if w := call("PATCH", path, `{"text":"denied","edited_at":0}`, bobToken, bobDevice); w.Code != 403 {
		t.Fatalf("edit by other participant: %d", w.Code)
	}
	w := call("PATCH", path, `{"text":"updated 100%","edited_at":0}`, aliceToken, aliceDevice)
	if w.Code != 200 {
		t.Fatalf("edit: %d %s", w.Code, w.Body.String())
	}
	var edited struct {
		Message Message `json:"message"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &edited); err != nil {
		t.Fatal(err)
	}
	if edited.Message.EditedAt == 0 || edited.Message.Seq != m.Seq || !strings.Contains(edited.Message.Content, `"reply_to":1`) {
		t.Fatalf("edited message: %+v", edited.Message)
	}
	if w := call("PATCH", path, `{"text":"stale","edited_at":0}`, aliceToken, aliceDevice); w.Code != 409 {
		t.Fatalf("stale edit: %d", w.Code)
	}
	events, _, err := e.store.PullEvents(t.Context(), bob, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	matched := false
	for _, ev := range events {
		if ev.Kind == evMessageEdit && ev.Payload["cid"] == cid {
			matched = true
		}
	}
	if !matched {
		t.Fatal("missing edit event")
	}
	prefix := "/api/conversations/" + cid + "/messages/search"
	if w := call("GET", prefix+"?scope=text&q=updated", "", outsiderToken, outsiderDevice); w.Code != 403 {
		t.Fatalf("unauthorized search: %d", w.Code)
	}
	if _, err := e.store.db.ExecContext(t.Context(), `INSERT INTO messages(conversation_id,seq,from_uid,client_msg_id,kind,content,created_at) VALUES(?,?,?,?,5,?,?)`, cid, m.Seq+1, alice, "test-file", `{"file_id":"f_sample","name":"Report.pdf","text":"caption"}`, nowMs()); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		q string
		n int
	}{
		{"?scope=text&q=100%25", 1}, {"?scope=text&q=old", 0}, {"?scope=text&q=hidden", 0}, {"?scope=attachments&q=report", 1}, {"?scope=attachments&q=caption", 1}, {"?scope=attachments", 1}, {"?scope=attachments&before_seq=1", 0},
	} {
		w := call("GET", prefix+c.q, "", bobToken, bobDevice)
		var page pageBody
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.Messages) != c.n {
			t.Fatalf("%s: %d %s", c.q, w.Code, w.Body.String())
		}
	}
	if _, err := e.store.RecallMessage(t.Context(), cid, alice, m.ID); err != nil {
		t.Fatal(err)
	}
	if w := call("PATCH", path, fmt.Sprintf(`{"text":"recalled","edited_at":%d}`, edited.Message.EditedAt), aliceToken, aliceDevice); w.Code != 403 {
		t.Fatalf("edit recalled: %d", w.Code)
	}
	w = call("GET", prefix+"?scope=text&q=updated", "", bobToken, bobDevice)
	var page pageBody
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.Messages) != 0 {
		t.Fatalf("recalled search: %d %s", w.Code, w.Body.String())
	}
}
