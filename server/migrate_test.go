package main

import (
	"path/filepath"
	"testing"
)

// 老库里的 groups 表没有 avatar 列。升级时必须补上，
// 否则所有 SELECT g.* 的查询都会 400（"no such column: avatar"）。
// 这类 bug 只在升级路径上出现，全新库测不出来，所以这里手搓一个老表。
func TestMigrateAddsAvatarToLegacyGroups(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "legacy.db")

	// 先用当前 schema 建库，然后模拟"老库"：重建 groups 去掉 avatar
	s, err := OpenStore(path, 3)
	if err != nil {
		t.Fatalf("建库失败: %v", err)
	}
	stmts := []string{
		`ALTER TABLE groups RENAME TO groups_old`,
		`CREATE TABLE groups (
			id           INTEGER PRIMARY KEY AUTOINCREMENT,
			group_no     TEXT    NOT NULL UNIQUE,
			name         TEXT    NOT NULL,
			notice       TEXT    NOT NULL DEFAULT '',
			owner_uid    INTEGER NOT NULL,
			member_count INTEGER NOT NULL DEFAULT 0,
			max_members  INTEGER NOT NULL DEFAULT 200,
			mute_all     INTEGER NOT NULL DEFAULT 0,
			status       INTEGER NOT NULL DEFAULT 0,
			created_at   INTEGER NOT NULL
		)`,
		`DROP TABLE groups_old`,
	}
	for _, q := range stmts {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatalf("构造老表失败: %v (%s)", err, q)
		}
	}
	if s.hasColumn("groups", "avatar") {
		t.Fatal("前置条件错误：老表不该有 avatar")
	}
	s.Close()

	// 走一次真实启动路径：OpenStore 会跑 migrate
	s2, err := OpenStore(path, 3)
	if err != nil {
		t.Fatalf("升级失败: %v", err)
	}
	defer s2.Close()

	if !s2.hasColumn("groups", "avatar") {
		t.Fatal("升级后仍然缺 avatar 列")
	}
	// 真查一次，确认 SQL 不再报错
	if _, err := s2.db.Exec(`SELECT g.* FROM groups g LIMIT 1`); err != nil {
		t.Fatalf("查询仍失败: %v", err)
	}
}

// 老库没有 custom_id：升级后必须补列、保留 uid/alias 与好友关系，
// 然后旧账号能正常领取 ID。
func TestMigrateAddsCustomIDToLegacyUsers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy-id.db")
	s, err := OpenStore(path, 3)
	if err != nil {
		t.Fatalf("建库失败: %v", err)
	}
	key, alias, uid, err := s.CreateAccessKey(t.Context(), "老账号")
	if err != nil {
		t.Fatal(err)
	}
	// 退回老结构：去掉新列、索引和历史表。
	for _, q := range []string{
		`DROP INDEX IF EXISTS idx_users_custom_id`,
		`ALTER TABLE users DROP COLUMN custom_id`,
		`ALTER TABLE users DROP COLUMN custom_id_changed_at`,
		`DROP TABLE IF EXISTS user_id_history`,
	} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatalf("构造老库失败: %v (%s)", err, q)
		}
	}
	if s.hasColumn("users", "custom_id") {
		t.Fatal("前置条件错误：老库不该有 custom_id")
	}
	s.Close()

	s2, err := OpenStore(path, 3)
	if err != nil {
		t.Fatalf("升级失败: %v", err)
	}
	defer s2.Close()
	if !s2.hasColumn("users", "custom_id") || !s2.hasColumn("users", "custom_id_changed_at") {
		t.Fatal("升级后仍然缺 custom_id 列")
	}

	u, err := s2.GetUser(t.Context(), uid)
	if err != nil || u.Alias != alias || u.CustomID != "" {
		t.Fatalf("升级后旧账号应保留 alias 且 ID 为空: %+v %v", u, err)
	}
	if _, _, _, err := s2.LoginByKey(t.Context(), key, "", "fp-legacy", "老设备", "linux", "linux", "", ""); err != nil {
		t.Fatalf("旧密钥升级后应仍能登录: %v", err)
	}
	if _, err := s2.SetCustomID(t.Context(), uid, "old-account"); err != nil {
		t.Fatalf("旧账号领取 ID 失败: %v", err)
	}
	if got, err := s2.ResolveIdentifier(t.Context(), "old-account"); err != nil || got.UID != uid {
		t.Fatalf("领取后应能按新 ID 解析: %+v %v", got, err)
	}
	if got, err := s2.ResolveIdentifier(t.Context(), alias); err != nil || got.UID != uid {
		t.Fatalf("旧 alias 仍应能解析: %+v %v", got, err)
	}
}
