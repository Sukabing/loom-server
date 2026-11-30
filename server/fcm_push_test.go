package main

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestFCMPushOAuthAndPayload(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tokenRequests := 0
	messageRequests := 0
	scope := strings.Repeat("a", 64)
	provider := &fcmPush{project: "loom-test", email: "push@example.invalid", signingKey: key,
		transport: &http.Client{Transport: pushRoundTripper(func(r *http.Request) (*http.Response, error) {
			if r.URL.String() == googleTokenEndpoint {
				tokenRequests++
				if err := r.ParseForm(); err != nil {
					t.Fatal(err)
				}
				parts := strings.Split(r.Form.Get("assertion"), ".")
				if len(parts) != 3 {
					t.Fatal("invalid JWT assertion")
				}
				signature, err := base64.RawURLEncoding.DecodeString(parts[2])
				sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
				if err != nil || rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, sum[:], signature) != nil {
					t.Fatal("assertion signature failed")
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(
					`{"access_token":"test-bearer","expires_in":3600}`))}, nil
			}
			messageRequests++
			if r.URL.String() != "https://fcm.googleapis.com/v1/projects/loom-test/messages:send" ||
				r.Header.Get("Authorization") != "Bearer test-bearer" {
				t.Fatal("incorrect provider request")
			}
			var request struct {
				Message struct {
					Token        string
					Data         map[string]string
					Notification map[string]string
					Android      struct {
						Priority     string
						Notification map[string]string
					}
				}
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Fatal(err)
			}
			n := request.Message
			if n.Token != "test-registration" || n.Android.Priority != "HIGH" ||
				n.Android.Notification["channel_id"] != "loom_messages" ||
				n.Notification["body"] != "你有新消息" ||
				len(n.Data) != 4 || n.Data["account"] != scope || n.Data["cid"] != "grp_2" ||
				n.Data["seq"] != "9" || n.Data["loomPush"] != "1" {
				t.Fatalf("unexpected notification fields: %+v", n)
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("{}"))}, nil
		})},
	}
	for i := 0; i < 2; i++ {
		if err := provider.Send(t.Context(), "test-registration", mobilePushPayload{
			ConversationID: "grp_2", Sequence: 9, MessageID: 42, Account: scope, Channel: "loom_messages",
		}); err != nil {
			t.Fatal(err)
		}
	}
	if tokenRequests != 1 || messageRequests != 2 {
		t.Fatalf("requests: token=%d message=%d", tokenRequests, messageRequests)
	}
}
