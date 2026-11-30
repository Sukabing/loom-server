package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"strings"
	"time"
)

// ─── Token ───────────────────────────────────────────────
//
// 用 HMAC-SHA256 自签，不引第三方 JWT 库。
//
// token 里编了 device_uuid，这是"设备双向绑定"的客户端那一腿：
// 客户端每次启动都校验 token.dev == 本机 device_uuid，不一致就丢弃重登。
// 这样把 token 拷到另一台设备上也没用。

var ErrBadToken = errors.New("token 无效或已过期")

type claims struct {
	UID int64  `json:"u"`
	Dev string `json:"d"`
	Exp int64  `json:"e"`
	Ver int    `json:"v"`
	// Epoch 是签发时的 users.session_epoch。登录接管 / 强制下线 / 解绑设备
	// 都会把它 +1，于是旧 token 全部作废 —— "一把密钥同时只保持一个登录"。
	Epoch int64 `json:"s"`
}

// ─── 签名密钥 ───────────────────────────────────────────

// devTokenSecret 只能用于本地开发。写在源码里的密钥等于没有密钥：
// 谁都能拿它伪造一张 "我是 uid 1" 的 token。
const devTokenSecret = "loom-dev-secret-change-in-production"

// runEnvName 读运行环境名：LOOM_ENV 优先，其次 APP_ENV，都没设就是空串。
func runEnvName() string {
	if v := strings.ToLower(strings.TrimSpace(os.Getenv("LOOM_ENV"))); v != "" {
		return v
	}
	return strings.ToLower(strings.TrimSpace(os.Getenv("APP_ENV")))
}

// IsProductionEnv 判断是不是"非开发"运行。
//
// 约定：只有显式声明 dev / development（或什么都不声明）才算开发环境。
// prod / production / staging / release 都按生产算 —— 测试服也是公网可达的，
// 用开发默认密钥一样能被伪造 token。
func IsProductionEnv() bool {
	switch runEnvName() {
	case "", "dev", "development", "local", "test":
		return false
	}
	return true
}

// CheckSecretConfig 是启动时的把关：非开发环境没配 LOOM_SECRET 就不许起。
// 光在签发处拦是不够的 —— 服务能起来、登录全挂，运维只会以为"坏了"，
// 而不会想到是少配了一个环境变量。
func CheckSecretConfig() error {
	if strings.TrimSpace(os.Getenv("LOOM_SECRET")) != "" {
		return nil
	}
	if IsProductionEnv() {
		return errors.New("非开发环境必须设置 LOOM_SECRET：否则 token 会用源码里的公开默认密钥签发")
	}
	slog.Warn("LOOM_SECRET 未设置，本次运行使用开发默认密钥（只允许本地开发/测试）")
	return nil
}

// tokenSecret 返回签名密钥；非开发环境缺 LOOM_SECRET 时返回 nil。
//
// 返回 nil 是"拒绝签发"：IssueToken 会给出空 token，ParseToken 一律失败。
// 宁可没人登得进来，也不能让所有人共用一个写在源码里的密钥。
func tokenSecret() []byte {
	if s := strings.TrimSpace(os.Getenv("LOOM_SECRET")); s != "" {
		return []byte(s)
	}
	if IsProductionEnv() {
		return nil
	}
	return []byte(devTokenSecret)
}

func sign(payload []byte) []byte {
	key := tokenSecret()
	if len(key) == 0 {
		return nil
	}
	m := hmac.New(sha256.New, key)
	m.Write(payload)
	return m.Sum(nil)
}

func IssueToken(uid int64, deviceUUID string, epoch int64, ttl time.Duration) string {
	c := claims{UID: uid, Dev: deviceUUID, Exp: time.Now().Add(ttl).Unix(), Ver: 1, Epoch: epoch}
	p, _ := json.Marshal(c)
	enc := base64.RawURLEncoding
	sig := sign(p)
	if len(sig) == 0 {
		// 没有可用密钥：空串让调用方在登录响应里就看出来（token 为空 = 登录失败）
		slog.Error("拒绝签发 token：非开发环境缺少 LOOM_SECRET")
		return ""
	}
	return "v1." + enc.EncodeToString(p) + "." + enc.EncodeToString(sig)
}

func ParseToken(tok string) (*claims, error) {
	if len(tok) > 4096 {
		return nil, ErrBadToken
	}
	parts := strings.Split(tok, ".")
	if len(parts) != 3 || parts[0] != "v1" {
		return nil, ErrBadToken
	}
	enc := base64.RawURLEncoding
	p, err := enc.DecodeString(parts[1])
	if err != nil {
		return nil, ErrBadToken
	}
	sig, err := enc.DecodeString(parts[2])
	if err != nil {
		return nil, ErrBadToken
	}
	want := sign(p)
	if len(want) == 0 || !hmac.Equal(sig, want) {
		return nil, ErrBadToken
	}
	var c claims
	if err := json.Unmarshal(p, &c); err != nil {
		return nil, ErrBadToken
	}
	if c.Exp < time.Now().Unix() {
		return nil, ErrBadToken
	}
	return &c, nil
}

// ErrSessionReplaced 表示这把密钥已经在别处登录过了（token 被接管）。
var ErrSessionReplaced = errors.New("该账号已在其他设备登录")

// VerifyEpoch 校验 token 是否还是当前这次登录签发的。
// 这把开关握在服务端手上：接管、强制下线、解绑设备都会把纪元推走。
func VerifyEpoch(c *claims, current int64) error {
	if c.Epoch != current {
		return ErrSessionReplaced
	}
	return nil
}

// VerifyDevice 是设备双向绑定的服务端校验：
// token 里的 device_uuid 必须和请求里带上的一致。
func VerifyDevice(c *claims, deviceUUID string) error {
	if c.Dev == "" || c.Dev != deviceUUID {
		return ErrDeviceMismatch
	}
	return nil
}
