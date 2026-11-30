package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type httpResp struct {
	status int
	body   map[string]any
}

func httpJSON(t *testing.T, method, url, body string, headers map[string]string) (*httpResp, error) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	out := map[string]any{}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return &httpResp{status: resp.StatusCode, body: out}, nil
}

func makeBackup(t *testing.T, store *Store, dir, name string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if _, err := store.db.Exec(`VACUUM INTO ?`, path); err != nil {
		t.Fatalf("备份失败: %v", err)
	}
	return path
}

func TestAliasCutoverRefusesUnclaimed(t *testing.T) {
	_, store, _ := newTestServer(t)
	ctx := t.Context()
	mkUsers(t, store, "a", "b")

	report, err := store.PreflightAliasCutover(ctx)
	if err != nil || report.Total != 2 || report.Unclaimed != 2 {
		t.Fatalf("预检应看到两个未领取账号: %+v %v", report, err)
	}
	var out bytes.Buffer
	err = RunAliasCutover(ctx, store, store.path, "", false, &out)
	if !errors.Is(err, ErrCutoverUnclaimed) {
		t.Fatalf("未领取时应拒绝切换，实际 %v", err)
	}
	if store.legacyAliasDisabledNow() {
		t.Fatal("拒绝时不能写入切换状态")
	}
}

func TestAliasCutoverDryRunAndBackup(t *testing.T) {
	_, store, _ := newTestServer(t)
	ctx := t.Context()
	u := mkUsers(t, store, "a", "b")
	for i, id := range []string{"alice-id", "bob-id"} {
		if _, err := store.SetCustomID(ctx, u[i], id); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	if err := RunAliasCutover(ctx, store, store.path, "", true, &out); err != nil {
		t.Fatalf("dry-run 应通过: %v", err)
	}
	if store.legacyAliasDisabledNow() {
		t.Fatal("dry-run 不能改状态")
	}
	// 没有备份：拒绝。
	if err := RunAliasCutover(ctx, store, store.path, "", false, &out); !errors.Is(err, ErrCutoverBackup) {
		t.Fatalf("缺备份应拒绝，实际 %v", err)
	}
	if store.legacyAliasDisabledNow() {
		t.Fatal("缺备份时不能写入状态")
	}
	// 无效备份：拒绝。
	bad := filepath.Join(t.TempDir(), "bad.db")
	if err := os.WriteFile(bad, []byte("not a database"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RunAliasCutover(ctx, store, store.path, bad, false, &out); !errors.Is(err, ErrCutoverBackup) {
		t.Fatalf("坏备份应拒绝，实际 %v", err)
	}
	if store.legacyAliasDisabledNow() {
		t.Fatal("坏备份时不能写入状态")
	}
}

func TestAliasCutoverStopsLegacyResolutionAndRollback(t *testing.T) {
	_, store, _ := newTestServer(t)
	ctx := t.Context()
	u := mkUsers(t, store, "a", "b")
	if _, err := store.SetCustomID(ctx, u[0], "alice-id"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetCustomID(ctx, u[1], "bob-id"); err != nil {
		t.Fatal(err)
	}
	a, _ := store.GetUser(ctx, u[0])
	oldAlias := a.Alias

	// 先制造一条旧 ID 历史：改名前的 ID 在切换后也不能解析。
	old := nowMs() - customIDCooldown.Milliseconds() - 1000
	if _, err := store.db.Exec(`UPDATE users SET custom_id_changed_at = ? WHERE uid = ?`, old, u[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetCustomID(ctx, u[0], "alice-new"); err != nil {
		t.Fatal(err)
	}

	backup := makeBackup(t, store, t.TempDir(), "cutover.db")
	var out bytes.Buffer
	if err := RunAliasCutover(ctx, store, store.path, backup, false, &out); err != nil {
		t.Fatalf("切换失败: %v", err)
	}
	if !store.legacyAliasDisabledNow() {
		t.Fatal("切换后应处于停用状态")
	}
	if got, err := store.ResolveIdentifier(ctx, "alice-new"); err != nil || got.UID != u[0] {
		t.Fatalf("新 ID 应正常解析: %+v %v", got, err)
	}
	for _, legacy := range []string{oldAlias, "alice-id"} {
		if _, err := store.ResolveIdentifier(ctx, legacy); !errors.Is(err, ErrLegacyAliasDisabled) {
			t.Fatalf("旧名字 %q 应被拒绝，实际 %v", legacy, err)
		}
	}

	// 重启（重新打开）后状态还在。
	store.Close()
	s2, err := OpenStore(store.path, 3)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if !s2.legacyAliasDisabledNow() {
		t.Fatal("重启后应保持停用")
	}
	if err := s2.SetLegacyAliasDisabled(ctx, false); err != nil {
		t.Fatal(err)
	}
	if got, err := s2.ResolveIdentifier(ctx, oldAlias); err != nil || got.UID != u[0] {
		t.Fatalf("回滚后旧 alias 应恢复解析: %+v %v", got, err)
	}
	if got, err := s2.ResolveIdentifier(ctx, "alice-new"); err != nil || got.UID != u[0] {
		t.Fatalf("回滚不能丢掉新 ID: %+v %v", got, err)
	}
}

func TestAliasCutoverHTTPErrors(t *testing.T) {
	ts, store, _ := newTestServer(t)
	ctx := t.Context()
	u := mkUsers(t, store, "a", "b")
	if _, err := store.SetCustomID(ctx, u[0], "alice-id"); err != nil {
		t.Fatal(err)
	}
	a, _ := store.GetUser(ctx, u[0])
	tokB, devB := mustLogin(t, ts.URL, testKeyOf(t, store, u[1]), "", "fp-b")
	auth := map[string]string{"Authorization": "Bearer " + tokB, "X-Device-Id": devB}

	// 切换前：by-alias 与 peers/resolve 都能用。
	if got := doJSON(t, "GET", ts.URL+"/api/users/by-alias/"+a.Alias, "", auth); got["uid"] != float64(u[0]) {
		t.Fatalf("切换前 by-alias 应可用: %v", got)
	}
	if err := store.SetLegacyAliasDisabled(ctx, true); err != nil {
		t.Fatal(err)
	}

	// by-alias 明确给升级错误。
	req, _ := httpJSON(t, "GET", ts.URL+"/api/users/by-alias/"+a.Alias, "", auth)
	if req.status != 410 || req.body["code"] != float64(4009) {
		t.Fatalf("停用后 by-alias 应 410/4009: %d %v", req.status, req.body)
	}
	// 新 ID 正常。
	if got := doJSON(t, "GET", ts.URL+"/api/users/by-id/alice-id", "", auth); got["uid"] != float64(u[0]) {
		t.Fatalf("by-id 应正常: %v", got)
	}
	// peers/resolve：新 ID 成功，旧 alias 失败。
	if got := doJSON(t, "POST", ts.URL+"/api/peers/resolve", `{"alias":"alice-id"}`, auth); got["uid"] != float64(u[0]) {
		t.Fatalf("peers/resolve 新 ID 应成功: %v", got)
	}
	req, _ = httpJSON(t, "POST", ts.URL+"/api/peers/resolve", `{"alias":"`+a.Alias+`"}`, auth)
	if req.status != 410 {
		t.Fatalf("peers/resolve 旧 alias 应被拒: %d %v", req.status, req.body)
	}
	// 好友申请：旧 alias 拒绝。
	req, _ = httpJSON(t, "POST", ts.URL+"/api/friends/requests", `{"alias":"`+a.Alias+`"}`, auth)
	if req.status != 410 {
		t.Fatalf("好友申请旧 alias 应被拒: %d %v", req.status, req.body)
	}
	// capabilities 告诉客户端/Agent 旧 alias 已停用。
	if got := doJSON(t, "GET", ts.URL+"/api/capabilities", "", auth); got["legacy_alias"] != false {
		t.Fatalf("capabilities 应标记 legacy_alias=false: %v", got)
	}
}
