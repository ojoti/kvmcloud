// Package auth 节点注册令牌（JOIN_TOKEN）校验。
// 凭据只从环境变量或密钥服务读取；令牌支持有效期与一次性使用（内存态撤销表）。
package auth

import (
	"crypto/subtle"
	"errors"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

var (
	ErrNoToken   = errors.New("join token not configured")
	ErrBadToken  = errors.New("invalid join token")
	ErrExpired   = errors.New("join token expired")
	ErrSingleUse = errors.New("join token already used")
)

// JoinTokenConfig 主控侧注册令牌配置。
type JoinTokenConfig struct {
	Token     string     // 主令牌（来自 CONTROL_JOIN_TOKEN 环境变量）
	ExpiresAt *time.Time // 可选有效期
	SingleUse bool       // 是否一次性（首个节点注册后失效）
}

// LoadFromEnv 从环境变量加载：CONTROL_JOIN_TOKEN（必填）、CONTROL_JOIN_TOKEN_TTL_HOURS（可选）、CONTROL_JOIN_TOKEN_SINGLE_USE（可选）。
func LoadFromEnv() (*JoinTokenConfig, error) {
	tok := os.Getenv("CONTROL_JOIN_TOKEN")
	if tok == "" {
		return nil, ErrNoToken
	}
	cfg := &JoinTokenConfig{Token: tok}
	if v := os.Getenv("CONTROL_JOIN_TOKEN_TTL_HOURS"); v != "" {
		h, err := strconv.ParseInt(v, 10, 64)
		const maxDurationHours = (1<<63 - 1) / int64(time.Hour)
		if err != nil || h <= 0 || h > maxDurationHours {
			return nil, errors.New("CONTROL_JOIN_TOKEN_TTL_HOURS must be a positive duration in hours")
		}
		t := time.Now().Add(time.Duration(h) * time.Hour)
		cfg.ExpiresAt = &t
	}
	cfg.SingleUse = strings.EqualFold(os.Getenv("CONTROL_JOIN_TOKEN_SINGLE_USE"), "true")
	return cfg, nil
}

// Validator 并发安全的令牌校验器。
type Validator struct {
	mu   sync.Mutex
	cfg  *JoinTokenConfig
	used bool
	node string
}

// NewValidator 构造。
func NewValidator(cfg *JoinTokenConfig) *Validator { return &Validator{cfg: cfg} }

func (v *Validator) Configured() bool {
	return v != nil && v.cfg != nil && v.cfg.Token != ""
}

// ValidateRegistration 验证节点注册令牌。一次性令牌在首个节点使用后，
// 允许该节点重启时重复注册，但不允许令牌被用于另一节点。
func (v *Validator) ValidateRegistration(token, node string) error {
	if v.cfg == nil || v.cfg.Token == "" {
		return ErrNoToken
	}
	if subtle.ConstantTimeCompare([]byte(token), []byte(v.cfg.Token)) != 1 {
		return ErrBadToken
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	node = strings.ToLower(strings.TrimSpace(node))
	if v.cfg.ExpiresAt != nil && time.Now().After(*v.cfg.ExpiresAt) {
		return ErrExpired
	}
	if v.cfg.SingleUse && v.used && v.node != node {
		return ErrSingleUse
	}
	if v.cfg.SingleUse && !v.used {
		v.used = true
		v.node = node
	}
	return nil
}

// ValidateEnrollment 验证 HTTP 凭据签发请求。它沿用注册时的过期时间；
// 一次性令牌只允许为首个注册节点签发凭据，不会再次消费令牌。
func (v *Validator) ValidateEnrollment(token, node string) error {
	if v.cfg == nil || v.cfg.Token == "" {
		return ErrNoToken
	}
	if subtle.ConstantTimeCompare([]byte(token), []byte(v.cfg.Token)) != 1 {
		return ErrBadToken
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	node = strings.ToLower(strings.TrimSpace(node))
	if v.cfg.ExpiresAt != nil && time.Now().After(*v.cfg.ExpiresAt) {
		return ErrExpired
	}
	if v.cfg.SingleUse && (!v.used || v.node != node) {
		return ErrSingleUse
	}
	return nil
}

// Validate 保留给不包含节点身份的旧调用方；生产注册路径应使用
// ValidateRegistration，以便将一次性令牌绑定到节点。
func (v *Validator) Validate(token string) error {
	if v.cfg == nil || v.cfg.Token == "" {
		return ErrNoToken
	}
	if subtle.ConstantTimeCompare([]byte(token), []byte(v.cfg.Token)) != 1 {
		return ErrBadToken
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.cfg.ExpiresAt != nil && time.Now().After(*v.cfg.ExpiresAt) {
		return ErrExpired
	}
	if v.cfg.SingleUse && v.used {
		return ErrSingleUse
	}
	if v.cfg.SingleUse {
		v.used = true
	}
	return nil
}
