package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type testPushProvider struct {
	delivered []mobilePushPayload
}

func (*testPushProvider) Name() string { return "xiaomi" }

func (p *testPushProvider) Send(_ context.Context, _ string, message mobilePushPayload) error {
	p.delivered = append(p.delivered, message)
	return nil
}

func TestMobilePushOutbox(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "test.db"), 3)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := t.Context()

	_, _, sender, err := store.CreateAccessKey(ctx, "sender")
	if err != nil {
		t.Fatal(err)
	}
	key, alias, receiver, err := store.CreateAccessKey(ctx, "receiver")
	if err != nil {
		t.Fatal(err)
	}
	_, device, epoch, err := store.LoginByKey(ctx, key, "", "phone-fingerprint", "phone", "phone", "android", "", "")
	if err != nil {
		t.Fatal(err)
	}
	account := strings.Repeat("a", 64)
	expires := time.Now().Add(time.Hour).Unix()
	if err := store.registerMobilePush(ctx, device, sender, "xiaomi", "test-registration", account, "", epoch, expires); !errors.Is(err, ErrNoAccess) {
		t.Fatalf("registered another user's device: %v", err)
	}
	if err := store.registerMobilePush(ctx, device, receiver, "xiaomi", "test-registration", account, "", epoch, expires); err != nil {
		t.Fatal(err)
	}
	provider := &testPushProvider{}
	server := &Server{store: store, mobilePush: provider}
	cid := C2CID(sender, receiver)
	send := func(id string) {
		t.Helper()
		if _, _, err := store.SendMessage(ctx, cid, sender, "", id, 1, "private content"); err != nil {
			t.Fatal(err)
		}
	}
	dispatch := func(want int) {
		t.Helper()
		if err := server.dispatchMobilePush(ctx); err != nil {
			t.Fatal(err)
		}
		if got := len(provider.delivered); got != want {
			t.Fatalf("delivered %d, want %d", got, want)
		}
	}
	send("message-1")
	send("message-1")
	dispatch(1)
	if got := provider.delivered[0]; got.ConversationID != cid || got.Sequence != 1 || got.Account != account {
		t.Fatalf("invalid push target: %+v", got)
	}
	dispatch(1)

	send("already-read")
	if err := store.MarkRead(ctx, receiver, cid, 2); err != nil {
		t.Fatal(err)
	}
	dispatch(1)

	send("revoked")
	if err := store.RevokeKey(ctx, alias); err != nil {
		t.Fatal(err)
	}
	dispatch(1)
}

type pushRoundTripper func(*http.Request) (*http.Response, error)

func (f pushRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestXiaomiPushRequest(t *testing.T) {
	p := &xiaomiPush{secret: "test", channel: "channel", transport: &http.Client{
		Transport: pushRoundTripper(func(r *http.Request) (*http.Response, error) {
			if r.URL.String() != xiaomiPushEndpoint || r.Header.Get("Authorization") != "key=test" ||
				r.Method != http.MethodPost {
				t.Fatal("unexpected provider request")
			}
			if err := r.ParseForm(); err != nil {
				t.Fatal(err)
			}
			if r.Form.Get("registration_id") != "r1" || r.Form.Get("extra.channel_id") != "channel" ||
				r.Form.Get("description") != "你有新消息" || r.Form.Get("extra.notify_foreground") != "0" ||
				!strings.Contains(r.Form.Get("extra.intent_uri"), "/grp_2/9#Intent;") {
				t.Fatal("incorrect provider payload")
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"result":"ok","code":0}`))}, nil
		}),
	}}
	if err := p.Send(t.Context(), "r1", mobilePushPayload{
		ConversationID: "grp_2", Sequence: 9, MessageID: 42, Account: strings.Repeat("a", 64),
	}); err != nil {
		t.Fatal(err)
	}
}
