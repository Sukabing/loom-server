package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	_ "modernc.org/sqlite"
)

// ─── 旧 alias 停用（一次性切换）────────────────────────────
//
// 切换状态存在 server_settings 里，由 CLI 原子更新，服务端重启后生效。
// 旧 alias / 旧 ID history 的数据一律保留，只关闭“公开解析”这一层，
// 回滚就是再把开关改回允许。

const legacyAliasKey = "legacy_alias_disabled"

var (
	ErrCutoverUnclaimed   = errors.New("还有账号没领取账号 ID")
	ErrCutoverConflict    = errors.New("账号 ID 存在冲突")
	ErrCutoverBackup      = errors.New("缺少可验证的数据库备份")
	ErrCutoverEnvConflict = errors.New("LOOM_DISABLE_LEGACY_ALIAS 与请求的切换状态冲突")
)

type CutoverReport struct {
	Total     int              `json:"total"`
	Unclaimed int              `json:"unclaimed"`
	Conflicts []string         `json:"conflicts"`
	Accounts  []CutoverAccount `json:"accounts"`
}

type CutoverAccount struct {
	UID      int64  `json:"uid"`
	CustomID string `json:"custom_id"`
}

// legacyAliasDisabled 返回当前是否已经停用旧 alias 的公开解析。
func (s *Store) legacyAliasDisabledNow() bool {
	return s.legacyAliasDisabled
}

func (s *Store) loadLegacyAliasState(ctx context.Context) error {
	var v string
	err := s.db.QueryRowContext(ctx,
		`SELECT value FROM server_settings WHERE key = ?`, legacyAliasKey).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		s.legacyAliasDisabled = false
	} else if err != nil {
		return err
	} else {
		s.legacyAliasDisabled = v == "1"
	}
	return nil
}

// checkLegacyAliasEnv 拒绝与即将写入的数据库状态冲突的显式环境配置。
// 服务运行时始终以数据库状态为准，避免重启时环境变量悄悄反转切换结果。
func checkLegacyAliasEnv(disabled bool) error {
	v, ok := os.LookupEnv("LOOM_DISABLE_LEGACY_ALIAS")
	if !ok || strings.TrimSpace(v) == "" {
		return nil
	}
	var envDisabled bool
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		envDisabled = true
	case "0", "false", "no", "off":
		envDisabled = false
	default:
		return fmt.Errorf("LOOM_DISABLE_LEGACY_ALIAS 值无效：%q（允许 1/0、true/false、yes/no、on/off）", v)
	}
	if envDisabled != disabled {
		return fmt.Errorf("%w：当前值 %q，应先清除该变量或改为 %t", ErrCutoverEnvConflict, v, disabled)
	}
	return nil
}

// PreflightAliasCutover 检查是否具备切换条件，并给出脱敏映射（uid → custom_id）。
func (s *Store) PreflightAliasCutover(ctx context.Context) (CutoverReport, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT uid, COALESCE(custom_id,''), alias FROM users ORDER BY uid`)
	if err != nil {
		return CutoverReport{}, err
	}
	defer rows.Close()

	report := CutoverReport{}
	seenID := map[string]int64{}
	aliases := map[string]int64{}
	type account struct {
		uid   int64
		id    string
		alias string
	}
	var list []account
	for rows.Next() {
		var a account
		if err := rows.Scan(&a.uid, &a.id, &a.alias); err != nil {
			return CutoverReport{}, err
		}
		list = append(list, a)
		report.Total++
		aliases[strings.ToLower(a.alias)] = a.uid
		if a.id == "" {
			report.Unclaimed++
			continue
		}
		if _, err := NormalizeCustomID(a.id); err != nil || strings.ToLower(a.id) != a.id {
			report.Conflicts = append(report.Conflicts, fmt.Sprintf("uid %d: 账号 ID 不合法", a.uid))
		}
		if prev, ok := seenID[a.id]; ok && prev != a.uid {
			report.Conflicts = append(report.Conflicts, fmt.Sprintf("账号 ID %q 被 %d 和 %d 同时占用", a.id, prev, a.uid))
		}
		seenID[a.id] = a.uid
		report.Accounts = append(report.Accounts, CutoverAccount{UID: a.uid, CustomID: a.id})
	}
	if err := rows.Err(); err != nil {
		return CutoverReport{}, err
	}
	// 新 ID 和别人的旧 alias 撞名：切换后无法区分，必须人工处理。
	for _, a := range list {
		if a.id == "" {
			continue
		}
		if owner, ok := aliases[strings.ToLower(a.id)]; ok && owner != a.uid {
			report.Conflicts = append(report.Conflicts,
				fmt.Sprintf("账号 ID %q（uid %d）与 uid %d 的旧 alias 同名", a.id, a.uid, owner))
		}
	}
	sort.Slice(report.Accounts, func(i, j int) bool { return report.Accounts[i].UID < report.Accounts[j].UID })
	sort.Strings(report.Conflicts)
	return report, nil
}

// SetLegacyAliasDisabled 在一个事务里更新切换状态，并同步内存。
func (s *Store) SetLegacyAliasDisabled(ctx context.Context, disabled bool) error {
	value := "0"
	if disabled {
		value = "1"
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `
INSERT INTO server_settings(key, value) VALUES(?, ?)
ON CONFLICT(key) DO UPDATE SET value = excluded.value`, legacyAliasKey, value); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.legacyAliasDisabled = disabled
	return nil
}

// verifyBackup 打开备份并做一次完整性检查，确认它真的是一份可用的 Loom 库。
func verifyBackup(path, livePath string) error {
	if strings.TrimSpace(path) == "" {
		return ErrCutoverBackup
	}
	if abs, err := filepath.Abs(path); err == nil {
		if live, err := filepath.Abs(livePath); err == nil && abs == live {
			return fmt.Errorf("%w：备份不能就是正在使用的数据库", ErrCutoverBackup)
		}
	}
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		return fmt.Errorf("%w：%v", ErrCutoverBackup, err)
	}
	defer db.Close()
	var check string
	if err := db.QueryRow(`PRAGMA integrity_check`).Scan(&check); err != nil || check != "ok" {
		return fmt.Errorf("%w：完整性检查未通过（%s）", ErrCutoverBackup, check)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&n); err != nil {
		return fmt.Errorf("%w：不是 Loom 数据库（%v）", ErrCutoverBackup, err)
	}
	return nil
}

// RunAliasCutover 是 CLI 的入口：预检、备份校验、原子切换。
// dry-run 只打印，不写任何状态。
func RunAliasCutover(ctx context.Context, store *Store, dbPath, backupPath string, dryRun bool, out io.Writer) error {
	if !dryRun {
		if err := checkLegacyAliasEnv(true); err != nil {
			return err
		}
	}
	report, err := store.PreflightAliasCutover(ctx)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "账号总数：%d\n未领取账号 ID：%d\n冲突：%d\n", report.Total, report.Unclaimed, len(report.Conflicts))
	for _, c := range report.Conflicts {
		fmt.Fprintf(out, "  - %s\n", c)
	}
	for _, a := range report.Accounts {
		fmt.Fprintf(out, "  uid %d → @%s\n", a.UID, a.CustomID)
	}
	if report.Unclaimed > 0 {
		return fmt.Errorf("%w：%d 个", ErrCutoverUnclaimed, report.Unclaimed)
	}
	if len(report.Conflicts) > 0 {
		return fmt.Errorf("%w：%d 处", ErrCutoverConflict, len(report.Conflicts))
	}
	if dryRun {
		fmt.Fprintln(out, "dry-run：条件满足，未写入切换状态。")
		return nil
	}
	if err := verifyBackup(backupPath, dbPath); err != nil {
		return err
	}
	if err := store.SetLegacyAliasDisabled(ctx, true); err != nil {
		return err
	}
	fmt.Fprintln(out, "已停用旧 alias 的公开解析。重启服务端后生效。")
	return nil
}

func RunAliasRollback(ctx context.Context, store *Store) error {
	if err := checkLegacyAliasEnv(false); err != nil {
		return err
	}
	return store.SetLegacyAliasDisabled(ctx, false)
}
