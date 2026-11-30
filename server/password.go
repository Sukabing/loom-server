package main

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/crypto/argon2"
)

// ─── 密码哈希（Argon2id）──────────────────────────────────
//
// 只用经过审查的 Argon2id；参数写进 PHC 字符串，改参数时旧 hash 仍可校验。
// 用 subtle.ConstantTimeCompare 做恒定时间比较，避免时序侧信道。

const (
	argonTime    = 3
	argonMemory  = 32 * 1024 // 32 MiB
	argonThreads = 2
	argonKeyLen  = 32
	argonSaltLen = 16
)

// hashPassword 生成形如 argon2id$v=19$m=32768,t=3,p=2$<salt>$<hash> 的 PHC 字符串。
func hashPassword(password string) (string, error) {
	if password == "" {
		return "", errors.New("密码不能为空")
	}
	salt := make([]byte, argonSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	hash := argon2.IDKey([]byte(password), salt, argonTime, argonMemory, argonThreads, argonKeyLen)
	b64 := base64.RawStdEncoding
	return fmt.Sprintf("argon2id$v=19$m=%d,t=%d,p=%d$%s$%s",
		argonMemory, argonTime, argonThreads, b64.EncodeToString(salt), b64.EncodeToString(hash)), nil
}

// verifyPassword 校验密码是否匹配 PHC 字符串。格式不对 / 校验失败都返回 false。
func verifyPassword(password, encoded string) bool {
	parts := strings.Split(encoded, "$")
	// 形如 argon2id$v=19$m=32768,t=3,p=2$<salt>$<hash>，共 5 段。
	if len(parts) != 5 || parts[0] != "argon2id" {
		return false
	}
	var mem, time, threads uint32
	if _, err := fmt.Sscanf(parts[2], "m=%d,t=%d,p=%d", &mem, &time, &threads); err != nil {
		return false
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[3])
	if err != nil {
		return false
	}
	want, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil {
		return false
	}
	got := argon2.IDKey([]byte(password), salt, time, mem, uint8(threads), uint32(len(want)))
	return subtle.ConstantTimeCompare(got, want) == 1
}
