package main

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	backupInterval = 7 * 24 * time.Hour
	backupLayout   = "20060102T150405Z"
	backupKeep     = 2
)

func (s *Server) backupIfDue(ctx context.Context) error {
	if s.backupDir == "" || time.Since(s.lastBackup) < backupInterval || time.Since(s.backupAttempt) < time.Hour {
		return nil
	}
	s.backupAttempt = time.Now()
	if err := os.MkdirAll(s.backupDir, 0o700); err != nil {
		return err
	}
	entries, err := os.ReadDir(s.backupDir)
	if err != nil {
		return err
	}
	var complete []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		path := filepath.Join(s.backupDir, entry.Name())
		if strings.HasPrefix(entry.Name(), ".incomplete-") {
			if err := os.RemoveAll(path); err != nil {
				return err
			}
			continue
		}
		stamp, err := time.Parse(backupLayout, entry.Name())
		db, dbErr := os.Stat(filepath.Join(path, "loom.db"))
		files, filesErr := os.Stat(filepath.Join(path, "files"))
		if err == nil && dbErr == nil && db.Mode().IsRegular() && filesErr == nil && files.IsDir() {
			complete = append(complete, entry.Name())
			if stamp.After(s.lastBackup) {
				s.lastBackup = stamp
			}
		}
	}
	if time.Since(s.lastBackup) < backupInterval {
		return nil
	}
	stamp := s.backupAttempt.UTC().Format(backupLayout)
	if err := s.createBackup(ctx, stamp); err != nil {
		return err
	}
	s.lastBackup = s.backupAttempt
	if _, err := s.store.db.ExecContext(ctx, `INSERT INTO storage_notices(uid,kind,created_at) VALUES(0,'backup_completed',?)`, nowMs()); err != nil {
		return err
	}
	complete = append(complete, stamp)
	sort.Strings(complete)
	for len(complete) > backupKeep {
		if err := os.RemoveAll(filepath.Join(s.backupDir, complete[0])); err != nil {
			return err
		}
		complete = complete[1:]
	}
	return syncDir(s.backupDir)
}

func (s *Server) createBackup(ctx context.Context, stamp string) error {
	s.files.mu.Lock()
	defer s.files.mu.Unlock()

	pending, err := os.MkdirTemp(s.backupDir, ".incomplete-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(pending)
	database := filepath.Join(pending, "loom.db")
	if _, err := s.store.db.ExecContext(ctx, `VACUUM INTO ?`, database); err != nil {
		return err
	}
	if err := os.Chmod(database, 0o600); err != nil {
		return err
	}
	if err := syncDir(database); err != nil {
		return err
	}
	snapshot, err := sql.Open("sqlite", database)
	if err != nil {
		return err
	}
	defer snapshot.Close()
	var integrity string
	if err := snapshot.QueryRowContext(ctx, `PRAGMA quick_check`).Scan(&integrity); err != nil {
		return err
	}
	if integrity != "ok" {
		return fmt.Errorf("backup SQLite quick_check: %s", integrity)
	}

	dst, err := NewFileStore(filepath.Join(pending, "files"), s.files.maxBytes)
	if err != nil {
		return err
	}
	if err := s.backupAttachments(ctx, snapshot, dst); err != nil {
		return err
	}
	if err := snapshot.Close(); err != nil {
		return err
	}
	if err := syncDir(dst.root); err != nil {
		return err
	}
	if err := syncDir(pending); err != nil {
		return err
	}
	if err := os.Rename(pending, filepath.Join(s.backupDir, stamp)); err != nil {
		return err
	}
	return syncDir(s.backupDir)
}

func (s *Server) backupAttachments(ctx context.Context, snapshot *sql.DB, dst *FileStore) error {
	rows, err := snapshot.QueryContext(ctx, `SELECT id,size FROM files ORDER BY id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var size int64
		if err := rows.Scan(&id, &size); err != nil {
			return err
		}
		if !validFileID(id) {
			return fmt.Errorf("invalid attachment ID in backup catalog")
		}
		if err := copyBackupAttachment(s.files.pathOf(id), dst.pathOf(id), size); err != nil {
			return fmt.Errorf("backup attachment %s: %w", id, err)
		}
	}
	return rows.Err()
}

func copyBackupAttachment(src, dst string, size int64) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	parent := filepath.Dir(dst)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer out.Close()
	copied, err := io.Copy(out, in)
	if err != nil {
		return err
	}
	if copied != size {
		return fmt.Errorf("size mismatch: copied %d, expected %d", copied, size)
	}
	if err := out.Sync(); err != nil {
		return err
	}
	if err := syncDir(parent); err != nil {
		return err
	}
	return syncDir(filepath.Dir(parent))
}
