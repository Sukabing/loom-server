package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// ─── 进程 / cgroup 指标 ──────────────────────────────────
//
// 状态页要回答"进程现在用了多少、还能用多少"。这些在 Linux 上都能从
// procfs / sysfs 直接读，不需要引入第三方依赖（也不想为了一个数字把
// 构建链变重）。
//
// 读不到（非 Linux、容器没挂 /proc、权限不足、格式不认识）一律返回 nil，
// 由调用方写成 JSON null。绝不把"不知道"写成 0 —— 0 会被当成真实用量，
// 是运维页面最坏的一种撒谎方式。

type procMetrics struct {
	CPUPercent     *float64 // 进程启动至今的平均 CPU（单核百分比）
	CPUSeconds     *float64 // 进程启动至今累计 CPU 秒数
	RSSBytes       *int64
	CgroupMemory   *int64
	CgroupLimit    *int64
	CgroupCPUQuota *float64 // cgroup 允许的核数，例如 1.5
	CgroupOK       bool
}

// collectProcMetrics 采一次进程指标。
// startedAt 为零值时不给 CPU 平均值：没有可靠的分母就别编百分比。
func collectProcMetrics(startedAt time.Time) procMetrics {
	var m procMetrics
	if seconds, ok := readProcessCPUSeconds(); ok {
		m.CPUSeconds = &seconds
		if !startedAt.IsZero() {
			if uptime := time.Since(startedAt).Seconds(); uptime > 0 {
				percent := seconds / uptime * 100
				m.CPUPercent = &percent
			}
		}
	}
	if rss, ok := readProcessRSSBytes(); ok {
		m.RSSBytes = &rss
	}
	m.CgroupMemory, m.CgroupLimit, m.CgroupCPUQuota = readCgroupMemory()
	m.CgroupOK = m.CgroupMemory != nil || m.CgroupLimit != nil || m.CgroupCPUQuota != nil
	return m
}

// readProcessCPUSeconds 读本进程累计占用的 CPU 时间。
//
// /proc/self/stat 的第 14/15 个字段是 utime/stime，单位是 USER_HZ。
// Linux 上 USER_HZ 对所有主流架构都固定为 100（不是内核 HZ），所以这里
// 可以安全地按 100 换算，而不用去调 sysconf。
func readProcessCPUSeconds() (float64, bool) {
	data, err := os.ReadFile("/proc/self/stat")
	if err != nil {
		// 退路：schedstat 直接给纳秒。部分环境没编译 CONFIG_SCHEDSTATS，
		// 所以它只能当退路，不能当主路径。
		if raw, err := os.ReadFile("/proc/self/schedstat"); err == nil {
			fields := strings.Fields(string(raw))
			if len(fields) > 0 {
				if ns, err := strconv.ParseInt(fields[0], 10, 64); err == nil && ns > 0 {
					return float64(ns) / 1e9, true
				}
			}
		}
		return 0, false
	}
	// comm（进程名）里可以有空格和右括号，所以状态字段必须从最后一个
	// ')' 之后开始数，不能简单按空格切。
	end := strings.LastIndexByte(string(data), ')')
	if end < 0 || end+2 >= len(data) {
		return 0, false
	}
	fields := strings.Fields(string(data[end+1:]))
	// fields[0] 是 state（原始第 3 个字段），utime/stime 是原始第 14/15 个。
	if len(fields) < 13 {
		return 0, false
	}
	utime, err1 := strconv.ParseInt(fields[11], 10, 64)
	stime, err2 := strconv.ParseInt(fields[12], 10, 64)
	if err1 != nil || err2 != nil || utime < 0 || stime < 0 {
		return 0, false
	}
	const userHZ = 100
	return float64(utime+stime) / userHZ, true
}

// readProcessRSSBytes 从 /proc/self/statm 的第二个字段（常驻页数）换算。
func readProcessRSSBytes() (int64, bool) {
	data, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return 0, false
	}
	fields := strings.Fields(string(data))
	if len(fields) < 2 {
		return 0, false
	}
	pages, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil || pages < 0 {
		return 0, false
	}
	return pages * int64(os.Getpagesize()), true
}

// cgroupUnlimited 是 cgroup v1 "没有限额"的哨兵值（接近 int64 上限）。
const cgroupUnlimited int64 = 1 << 60

// readCgroupMemory 同时兼容 cgroup v2 与 v1。
func readCgroupMemory() (usage, limit *int64, cpuQuota *float64) {
	return readCgroupMemoryAt("/sys/fs/cgroup")
}

// readCgroupMemoryAt 的 root 参数只为了测试能搭一棵假的 cgroup 树。
// 每一路都独立判断：只读到用量、读不到限额时，限额就是 null 而不是编一个。
func readCgroupMemoryAt(root string) (usage, limit *int64, cpuQuota *float64) {
	if v, ok := readIntFile(filepath.Join(root, "memory.current")); ok {
		usage = &v
	} else if v, ok := readIntFile(filepath.Join(root, "memory/memory.usage_in_bytes")); ok {
		usage = &v
	}

	if raw, ok := readTrimmedFile(filepath.Join(root, "memory.max")); ok {
		if v, err := strconv.ParseInt(raw, 10, 64); err == nil {
			limit = &v
		}
	} else if v, ok := readIntFile(filepath.Join(root, "memory/memory.limit_in_bytes")); ok && v < cgroupUnlimited {
		limit = &v
	}

	if raw, ok := readTrimmedFile(filepath.Join(root, "cpu.max")); ok {
		// 格式："<quota> <period>"，无限制时 quota 为 "max"。
		fields := strings.Fields(raw)
		if len(fields) == 2 && fields[0] != "max" {
			quota, err1 := strconv.ParseFloat(fields[0], 64)
			period, err2 := strconv.ParseFloat(fields[1], 64)
			if err1 == nil && err2 == nil && quota > 0 && period > 0 {
				cores := quota / period
				cpuQuota = &cores
			}
		}
	} else if quota, ok := readIntFile(filepath.Join(root, "cpu/cpu.cfs_quota_us")); ok && quota > 0 {
		if period, ok := readIntFile(filepath.Join(root, "cpu/cpu.cfs_period_us")); ok && period > 0 {
			cores := float64(quota) / float64(period)
			cpuQuota = &cores
		}
	}
	return usage, limit, cpuQuota
}

func readTrimmedFile(path string) (string, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(string(data)), true
}

func readIntFile(path string) (int64, bool) {
	raw, ok := readTrimmedFile(path)
	if !ok {
		return 0, false
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}
