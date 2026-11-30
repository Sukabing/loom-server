package main

import (
	"os"
	"path/filepath"
	"testing"
)

func writeTestFile(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestReadCgroupCgroupV2(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "memory.current"), "12345\n")
	writeTestFile(t, filepath.Join(root, "memory.max"), "67890\n")
	writeTestFile(t, filepath.Join(root, "cpu.max"), "150000 100000\n")

	usage, limit, quota := readCgroupMemoryAt(root)
	if usage == nil || *usage != 12345 {
		t.Fatalf("usage = %v", usage)
	}
	if limit == nil || *limit != 67890 {
		t.Fatalf("limit = %v", limit)
	}
	if quota == nil || *quota != 1.5 {
		t.Fatalf("quota = %v", quota)
	}
}

func TestReadCgroupUnlimitedIsNull(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "memory.current"), "1\n")
	writeTestFile(t, filepath.Join(root, "memory.max"), "max\n")
	writeTestFile(t, filepath.Join(root, "cpu.max"), "max 100000\n")

	usage, limit, quota := readCgroupMemoryAt(root)
	if usage == nil || *usage != 1 {
		t.Fatalf("usage = %v", usage)
	}
	if limit != nil || quota != nil {
		t.Fatalf("无限制时限额应为 null: limit=%v quota=%v", limit, quota)
	}
}

func TestReadCgroupFallbackV1(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "memory/memory.usage_in_bytes"), "100\n")
	// cgroup v1 用接近 int64 上限的值表示"没有限额"
	writeTestFile(t, filepath.Join(root, "memory/memory.limit_in_bytes"), "9223372036854771712\n")
	writeTestFile(t, filepath.Join(root, "cpu/cpu.cfs_quota_us"), "200000\n")
	writeTestFile(t, filepath.Join(root, "cpu/cpu.cfs_period_us"), "100000\n")

	usage, limit, quota := readCgroupMemoryAt(root)
	if usage == nil || *usage != 100 {
		t.Fatalf("usage = %v", usage)
	}
	if limit != nil {
		t.Fatalf("v1 无限制应收敛成 null: %v", *limit)
	}
	if quota == nil || *quota != 2 {
		t.Fatalf("quota = %v", quota)
	}
}

func TestReadCgroupMissingIsUnavailable(t *testing.T) {
	usage, limit, quota := readCgroupMemoryAt(filepath.Join(t.TempDir(), "什么都没有"))
	if usage != nil || limit != nil || quota != nil {
		t.Fatalf("读不到时三项都该是 nil: %v %v %v", usage, limit, quota)
	}
}
