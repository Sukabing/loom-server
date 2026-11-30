package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
)

const xiaomiPushEndpoint = "https://api.xmpush.xiaomi.com/v3/message/regid"
const loomAndroidPackage = "dev.loom.chat"

type xiaomiPush struct {
	secret    string
	channel   string
	transport *http.Client
}

func loadXiaomiPush() (mobilePushProvider, error) {
	secret := strings.TrimSpace(os.Getenv("LOOM_XIAOMI_APP_SECRET"))
	channel := strings.TrimSpace(os.Getenv("LOOM_XIAOMI_CHANNEL_ID"))
	if secret == "" && channel == "" {
		return nil, nil
	}
	if secret == "" || channel == "" {
		return nil, errors.New("Xiaomi push requires both LOOM_XIAOMI_APP_SECRET and LOOM_XIAOMI_CHANNEL_ID")
	}
	return &xiaomiPush{secret: secret, channel: channel, transport: &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

func (*xiaomiPush) Name() string { return "xiaomi" }

func (p *xiaomiPush) Send(ctx context.Context, token string, message mobilePushPayload) error {
	// A channel notification contains generic text only. Android opens the
	// authenticated conversation and fetches its contents after the tap.
	seq := strconv.FormatInt(message.Sequence, 10)
	intent := "intent://notification/" + message.Account + "/" + message.ConversationID + "/" + seq +
		"#Intent;scheme=loom-message;action=dev.loom.chat.OPEN_MESSAGE;component=dev.loom.chat/.MainActivity;end"
	form := url.Values{
		"registration_id":         {token},
		"restricted_package_name": {loomAndroidPackage},
		"payload":                 {"new_message"},
		"pass_through":            {"0"},
		"title":                   {"Loom"},
		"description":             {"你有新消息"},
		"notify_id":               {strconv.FormatInt(message.MessageID%2147483647, 10)},
		"time_to_live":            {"900000"},
		"extra.jobkey":            {"loom_" + strconv.FormatInt(message.MessageID, 36)},
		"extra.channel_id":        {p.channel},
		"extra.notify_foreground": {"0"},
		"extra.notify_effect":     {"2"},
		"extra.intent_uri":        {intent},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, xiaomiPushEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "key="+p.secret)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := p.transport.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var result struct {
		Result string `json:"result"`
		Code   int    `json:"code"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&result); err != nil {
		return fmt.Errorf("Xiaomi push response HTTP %d", resp.StatusCode)
	}
	if resp.StatusCode/100 != 2 || result.Result != "ok" || result.Code != 0 {
		return fmt.Errorf("Xiaomi push rejected the request (HTTP %d, code %d)", resp.StatusCode, result.Code)
	}
	return nil
}
