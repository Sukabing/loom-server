package main

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const googleTokenEndpoint = "https://oauth2.googleapis.com/token"
const firebaseScope = "https://www.googleapis.com/auth/firebase.messaging"

type fcmPush struct {
	project, email string
	signingKey     *rsa.PrivateKey
	transport      *http.Client
	mu             sync.Mutex
	token          string
	expires        time.Time
}

var firebaseProjectID = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{3,62}$`)

func loadFCMPush() (mobilePushProvider, error) {
	path := strings.TrimSpace(os.Getenv("LOOM_FCM_SERVICE_ACCOUNT"))
	if path == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read FCM service account: %w", err)
	}
	var config struct {
		Type       string `json:"type"`
		Project    string `json:"project_id"`
		Email      string `json:"client_email"`
		PrivateKey string `json:"private_key"`
	}
	if json.Unmarshal(raw, &config) != nil || config.Type != "service_account" ||
		config.Email == "" || !firebaseProjectID.MatchString(config.Project) {
		return nil, errors.New("invalid FCM service account")
	}
	block, _ := pem.Decode([]byte(config.PrivateKey))
	if block == nil {
		return nil, errors.New("invalid FCM private key")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	key, valid := parsed.(*rsa.PrivateKey)
	if err != nil || !valid || key.N.BitLen() < 2048 {
		return nil, errors.New("FCM requires a service account RSA key")
	}
	return &fcmPush{project: config.Project, email: config.Email, signingKey: key,
		transport: &http.Client{
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}}, nil
}

func (*fcmPush) Name() string { return "fcm" }

func (p *fcmPush) bearer(ctx context.Context) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	if p.token != "" && p.expires.After(now.Add(time.Minute)) {
		return p.token, nil
	}
	claims, err := json.Marshal(map[string]any{
		"iss": p.email, "scope": firebaseScope, "aud": googleTokenEndpoint,
		"iat": now.Unix(), "exp": now.Add(time.Hour).Unix(),
	})
	if err != nil {
		return "", err
	}
	encode := base64.RawURLEncoding.EncodeToString
	assertion := encode([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + encode(claims)
	hash := sha256.Sum256([]byte(assertion))
	signature, err := rsa.SignPKCS1v15(rand.Reader, p.signingKey, crypto.SHA256, hash[:])
	if err != nil {
		return "", err
	}
	form := url.Values{
		"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"},
		"assertion":  {assertion + "." + encode(signature)},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, googleTokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := p.transport.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return "", fmt.Errorf("FCM OAuth HTTP %d", resp.StatusCode)
	}
	var token struct {
		Access  string `json:"access_token"`
		Seconds int64  `json:"expires_in"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&token); err != nil ||
		token.Access == "" || token.Seconds <= 0 || token.Seconds > 86_400 {
		return "", errors.New("invalid FCM OAuth response")
	}
	p.token = token.Access
	p.expires = now.Add(time.Duration(token.Seconds) * time.Second)
	return p.token, nil
}

func (p *fcmPush) Send(ctx context.Context, token string, message mobilePushPayload) error {
	bearer, err := p.bearer(ctx)
	if err != nil {
		return err
	}
	// The SDK can show this notification without keeping Loom alive. Only
	// opaque routing fields travel with it; no sender or chat text is sent.
	channel := message.Channel
	if channel == "" {
		channel = "loom_message_banners"
	}
	body, err := json.Marshal(map[string]any{"message": map[string]any{
		"token":        token,
		"notification": map[string]string{"title": "Loom", "body": "你有新消息"},
		"data": map[string]string{
			"loomPush": "1", "cid": message.ConversationID, "seq": strconv.FormatInt(message.Sequence, 10),
			"account": message.Account,
		},
		"android": map[string]any{
			"priority": "HIGH", "ttl": "900s",
			"notification": map[string]string{
				"channel_id": channel,
				"tag":        "loom-" + message.Account + "-" + strconv.FormatInt(message.MessageID, 10), "visibility": "PRIVATE",
			},
		},
	}})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		"https://fcm.googleapis.com/v1/projects/"+p.project+"/messages:send", strings.NewReader(string(body)))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.transport.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		p.mu.Lock()
		if bearer == p.token {
			p.expires = time.Time{}
		}
		p.mu.Unlock()
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("FCM send HTTP %d", resp.StatusCode)
	}
	return nil
}
