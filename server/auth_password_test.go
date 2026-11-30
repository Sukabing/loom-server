package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

func newAuthTestStore(t *testing.T) *Store {
	t.Helper()
	store, err := OpenStore(filepath.Join(t.TempDir(), "test.db"), 3)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

func TestPasswordHashRoundTrip(t *testing.T) {
	h, err := hashPassword("correct horse battery staple")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(h, "argon2id$") {
		t.Fatalf("hash 应以 argon2id$ 开头，实际 %q", h)
	}
	if !verifyPassword("correct horse battery staple", h) {
		t.Fatal("正确密码应通过校验")
	}
	if verifyPassword("wrong password", h) {
		t.Fatal("错误密码不应通过")
	}
	if verifyPassword("", h) {
		t.Fatal("空密码不应通过")
	}
}

func TestCreateUserWithIDAndPasswordLogin(t *testing.T) {
	store := newAuthTestStore(t)
	ctx := context.Background()

	uid, activation, err := store.CreateUserWithID(ctx, "Example_user", "Example_user")
	if err != nil {
		t.Fatalf("建号失败: %v", err)
	}
	if uid <= 0 || activation == "" {
		t.Fatalf("应返回 uid 和激活码，got uid=%d activation=%q", uid, activation)
	}

	// 还没设密码 → 登录应返回 ErrPasswordNotSet（账号存在，但没有凭证）
	_, _, _, err = store.LoginByPassword(ctx, "example_user", "anything", "", "fp-1", "dev", "linux", "linux", "1.2.3.4", "ua")
	if err != ErrPasswordNotSet {
		t.Fatalf("未设密码应返回 ErrPasswordNotSet，实际 %v", err)
	}

	// 用激活码设置密码
	gotUID, err := store.ConsumeAuthAction(ctx, activation, "activate")
	if err != nil || gotUID != uid {
		t.Fatalf("激活码应命中 uid=%d，got uid=%d err=%v", uid, gotUID, err)
	}
	if err := store.SetPassword(ctx, uid, "secret-pass-123", ""); err != nil {
		t.Fatalf("设置密码失败: %v", err)
	}

	// 正确密码登录
	u, _, _, err := store.LoginByPassword(ctx, "example_user", "secret-pass-123", "", "fp-1", "dev", "linux", "linux", "1.2.3.4", "ua")
	if err != nil || u.UID != uid {
		t.Fatalf("密码登录应成功，got uid=%d err=%v", u.UID, err)
	}
	if u.CustomID != "example_user" {
		t.Fatalf("custom_id 应是规范化小写，got %q", u.CustomID)
	}

	// 错误密码 → 通用 ErrLoginFailed
	_, _, _, err = store.LoginByPassword(ctx, "example_user", "wrong", "", "fp-1", "dev", "linux", "linux", "1.2.3.4", "ua")
	if err != ErrLoginFailed {
		t.Fatalf("错误密码应返回 ErrLoginFailed，实际 %v", err)
	}

	// 未知 ID → 同样 ErrLoginFailed（不区分）
	_, _, _, err = store.LoginByPassword(ctx, "no-such-id", "x", "", "fp-1", "dev", "linux", "linux", "1.2.3.4", "ua")
	if err != ErrLoginFailed {
		t.Fatalf("未知 ID 应返回 ErrLoginFailed，实际 %v", err)
	}
}

func TestCreateUserWithIDRejectsDuplicate(t *testing.T) {
	store := newAuthTestStore(t)
	ctx := context.Background()

	if _, _, err := store.CreateUserWithID(ctx, "alice", "Alice"); err != nil {
		t.Fatal(err)
	}
	// 大小写不同应视为同一个 ID，拒绝
	if _, _, err := store.CreateUserWithID(ctx, "ALICE", "Alice 2"); err != ErrIDTaken {
		t.Fatalf("重复 ID（大小写不同）应返回 ErrIDTaken，实际 %v", err)
	}
	// 非法格式
	if _, _, err := store.CreateUserWithID(ctx, "ab", "x"); err != ErrIDInvalid {
		t.Fatalf("过短 ID 应返回 ErrIDInvalid，实际 %v", err)
	}
	// 保留词
	if _, _, err := store.CreateUserWithID(ctx, "admin", "x"); err != ErrIDReserved {
		t.Fatalf("保留词应返回 ErrIDReserved，实际 %v", err)
	}
}

func TestSetPasswordChangeAndOldPassword(t *testing.T) {
	store := newAuthTestStore(t)
	ctx := context.Background()
	uid, _, _ := store.CreateUserWithID(ctx, "bob", "Bob")

	// 首次设置：oldPassword 传空
	if err := store.SetPassword(ctx, uid, "first-pass-123", ""); err != nil {
		t.Fatalf("首次设置失败: %v", err)
	}
	// 修改密码：旧密码错 → ErrOldPasswordWrong
	if err := store.SetPassword(ctx, uid, "second-pass-456", "wrong-old"); err != ErrOldPasswordWrong {
		t.Fatalf("旧密码错应返回 ErrOldPasswordWrong，实际 %v", err)
	}
	// 修改密码：旧密码对 → 成功，之后旧密码失效
	if err := store.SetPassword(ctx, uid, "second-pass-456", "first-pass-123"); err != nil {
		t.Fatalf("修改密码失败: %v", err)
	}
	if _, _, _, err := store.LoginByPassword(ctx, "bob", "second-pass-456", "", "fp", "d", "linux", "linux", "ip", "ua"); err != nil {
		t.Fatalf("新密码应能登录: %v", err)
	}
}

func TestAuthModeGate(t *testing.T) {
	store := newAuthTestStore(t)
	ctx := context.Background()

	if store.AuthMode() != authModeLegacy {
		t.Fatalf("默认应为 legacy，got %q", store.AuthMode())
	}
	if !store.authModeAllowsKeyLogin() {
		t.Fatal("legacy 模式应允许 key 登录")
	}

	if err := store.SetAuthMode(ctx, authModeCustomID); err != nil {
		t.Fatal(err)
	}
	if store.authModeAllowsKeyLogin() {
		t.Fatal("custom_id 模式应拒绝 key 登录")
	}

	// 重启（重新 OpenStore）后模式应持久化
	store.Close()
	store2, err := OpenStore(store.path, 3)
	if err != nil {
		t.Fatal(err)
	}
	defer store2.Close()
	if store2.AuthMode() != authModeCustomID {
		t.Fatalf("重启后应仍是 custom_id，got %q", store2.AuthMode())
	}
}

func TestPreflightAuthCutover(t *testing.T) {
	store := newAuthTestStore(t)
	ctx := context.Background()
	// 一个老账号（无 custom_id，无凭证）
	_, _, _, _ = store.CreateAccessKey(ctx, "legacy-user")
	// 一个新账号（有 ID + 凭证）
	uid, _, _ := store.CreateUserWithID(ctx, "newuser", "New")
	_ = store.SetPassword(ctx, uid, "pass-123456", "")

	report, err := store.PreflightAuthCutover(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if report.Total != 2 {
		t.Fatalf("账号总数应为 2，got %d", report.Total)
	}
	if report.MissingID != 1 {
		t.Fatalf("缺 ID 应为 1，got %d", report.MissingID)
	}
	if report.MissingCred != 1 || report.HasCred != 1 {
		t.Fatalf("缺凭证/已设凭证应各 1，got %d/%d", report.MissingCred, report.HasCred)
	}
}

func TestAuthActionOneTime(t *testing.T) {
	store := newAuthTestStore(t)
	ctx := context.Background()
	uid, _, _ := store.CreateUserWithID(ctx, "carol", "Carol")
	token, err := store.IssueAuthAction(ctx, uid, "reset")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.ConsumeAuthAction(ctx, token, "reset"); err != nil {
		t.Fatalf("首次消费应成功: %v", err)
	}
	// 同一 token 二次消费应失败
	if _, err := store.ConsumeAuthAction(ctx, token, "reset"); err != ErrAuthActionInvalid {
		t.Fatalf("二次消费应返回 ErrAuthActionInvalid，实际 %v", err)
	}
	// 错误 token
	if _, err := store.ConsumeAuthAction(ctx, "bogus", "reset"); err != ErrAuthActionInvalid {
		t.Fatalf("错误 token 应返回 ErrAuthActionInvalid，实际 %v", err)
	}
}

func TestCompleteAuthActionPasswordIsAtomicAndOneTime(t *testing.T) {
	store := newAuthTestStore(t)
	ctx := context.Background()
	uid, token, err := store.CreateUserWithID(ctx, "resetuser", "Reset User")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteAuthActionPassword(ctx, token, "initial-pass-123"); err != nil {
		t.Fatalf("activation failed: %v", err)
	}
	if err := store.CompleteAuthActionPassword(ctx, token, "replay-pass-123"); err != ErrAuthActionInvalid {
		t.Fatalf("replay should fail, got %v", err)
	}
	if !store.HasCredential(ctx, uid) {
		t.Fatal("successful activation should save credential")
	}
}

func TestCutoverFailsClosedForUnmigratedUsers(t *testing.T) {
	store := newAuthTestStore(t)
	ctx := context.Background()
	if _, _, _, err := store.CreateAccessKey(ctx, "legacy"); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := RunAuthCutover(ctx, store, authModeCustomID, false, &out); err == nil {
		t.Fatal("cutover must reject an unmigrated legacy account")
	}
	if store.AuthMode() != authModeLegacy {
		t.Fatalf("failed cutover must preserve legacy mode, got %q", store.AuthMode())
	}
}
