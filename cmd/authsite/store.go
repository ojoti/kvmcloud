package main

// 授权站（auth.kvm.mianyun.cloud）数据层。
//
// 存储选型：单 JSON 文件 + 原子替换 + 0600。
// 为什么不用数据库：站点是单机、低写入（注册/登录/改密/绑邮箱各几百 QPS 以内），
// 值为「几十 KB 的账号表」；引入 SQLite/PG 会带来二进制体积与运维成本，收益为零。
// 一致性靠进程内互斥 + 读-改-写 + tmp+rename，崩溃时最坏丢掉正在写的那一次操作。

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"
)

// ---------------------------------------------------------------- 领域模型

// License 一条授权记录。一个授权码对应一台主控（安装时申请）。
type License struct {
	Code       string    `json:"code"`        // 授权码 KVM-XXXX-XXXX-XXXX-XXXX
	Username   string    `json:"username"`    // 授权站随机分配的登录用户名
	SecretHash string    `json:"secret_hash"` // 初始密码的 bcrypt（改密后清空）
	CreatedAt  time.Time `json:"created_at"`
	CreatedIP  string    `json:"created_ip"`

	// 绑定阶段：pending（未绑定）→ active（已绑定账户名）
	State        string    `json:"state"`
	AccountName  string    `json:"account_name"` // 用户自己设的账户名
	PasswordHash string    `json:"password_hash"`
	Email        string    `json:"email"`
	EmailCode    string    `json:"email_code,omitempty"` // 邮箱验证码（短期）
	EmailCodeExp time.Time `json:"email_code_exp,omitempty"`
	EmailVerified bool     `json:"email_verified"`
	BoundAt      time.Time `json:"bound_at,omitempty"`

	// 主控上报的机器信息（安装时带上，便于运营识别是哪台机）
	Hostname  string `json:"hostname,omitempty"`
	Version   string `json:"version,omitempty"`
	InstallID string `json:"install_id,omitempty"`

	LastSeenAt time.Time `json:"last_seen_at,omitempty"`
	LastIP     string    `json:"last_ip,omitempty"`
	Disabled   bool      `json:"disabled,omitempty"`
	Notes      string    `json:"notes,omitempty"`

	// 失败计数（防爆破）
	FailedLogins int       `json:"failed_logins,omitempty"`
	LockedUntil  time.Time `json:"locked_until,omitempty"`
}

// DBState 落盘结构（带版本号，便于将来迁移）。
type DBState struct {
	Version   int        `json:"version"`
	Licenses  []*License `json:"licenses"`
	UpdatedAt time.Time  `json:"updated_at"`
}

// Store 进程内索引 + 持久化。
type Store struct {
	mu     sync.RWMutex
	path   string
	data   DBState
	byCode map[string]*License
}

const storeVersion = 1

// OpenStore 打开（必要时创建）数据文件。
func OpenStore(path string) (*Store, error) {
	s := &Store{path: path, byCode: map[string]*License{}}
	raw, err := os.ReadFile(path)
	switch {
	case err == nil:
		if err := json.Unmarshal(raw, &s.data); err != nil {
			return nil, fmt.Errorf("授权数据文件损坏（%s）: %w", path, err)
		}
	case errors.Is(err, os.ErrNotExist):
		s.data = DBState{Version: storeVersion, Licenses: []*License{}}
		if err := s.persistLocked(); err != nil {
			return nil, err
		}
	default:
		return nil, err
	}
	s.reindex()
	return s, nil
}

func (s *Store) reindex() {
	s.byCode = make(map[string]*License, len(s.data.Licenses))
	for _, l := range s.data.Licenses {
		s.byCode[l.Code] = l
	}
}

// persistLocked 调用方必须持有写锁。tmp + rename 保证不会读到半个文件。
func (s *Store) persistLocked() error {
	s.data.Version = storeVersion
	s.data.UpdatedAt = time.Now().UTC()
	buf, err := json.MarshalIndent(&s.data, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(buf); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, s.path)
}

// ---------------------------------------------------------------- 随机标识

const codeAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789" // 去掉 I/O/0/1

// randomFrom 从 alphabet 取 n 个字符（crypto/rand，拒绝采样避免偏差）。
func randomFrom(alphabet string, n int) (string, error) {
	out := make([]byte, 0, n)
	buf := make([]byte, 1)
	limit := byte(255 - (255 % len(alphabet)))
	for len(out) < n {
		if _, err := rand.Read(buf); err != nil {
			return "", err
		}
		if buf[0] >= limit {
			continue
		}
		out = append(out, alphabet[int(buf[0])%len(alphabet)])
	}
	return string(out), nil
}

// NewLicenseCode 生成 KVM-XXXX-XXXX-XXXX-XXXX（16 个有效字符，约 79 bit）。
func NewLicenseCode() (string, error) {
	body, err := randomFrom(codeAlphabet, 16)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString("KVM")
	for i := 0; i < 16; i += 4 {
		b.WriteByte('-')
		b.WriteString(body[i : i+4])
	}
	return b.String(), nil
}

// NewSiteUsername 授权站分配的随机用户名（12 位）。
func NewSiteUsername() (string, error) {
	return randomFrom("abcdefghijkmnpqrstuvwxyz23456789", 12)
}

// NewSitePassword 授权站分配的随机初始密码（24 位，含大小写与符号）。
func NewSitePassword() (string, error) {
	return randomFrom("ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnpqrstuvwxyz23456789!@#%^&*-_=+", 24)
}

// NewSessionToken 会话令牌（32 字节 base64url）。
func NewSessionToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// NewNumericCode 6 位数字验证码。
func NewNumericCode() (string, error) {
	return randomFrom("0123456789", 6)
}

func hashCode(code string) string {
	sum := sha256.Sum256([]byte(strings.ToUpper(strings.TrimSpace(code))))
	return hex.EncodeToString(sum[:])
}

// normalizeCode 统一大小写与分隔符，容忍用户粘贴带空格/小写的码。
func normalizeCode(code string) string {
	c := strings.ToUpper(strings.TrimSpace(code))
	c = strings.ReplaceAll(c, " ", "")
	c = strings.ReplaceAll(c, "_", "-")
	if !strings.HasPrefix(c, "KVM-") && strings.HasPrefix(c, "KVM") {
		c = "KVM-" + strings.TrimPrefix(c, "KVM")
	}
	return c
}

// ---------------------------------------------------------------- 授权码

// IssueLicense 签发一条新授权（安装时调用）。返回明文初始密码。
func (s *Store) IssueLicense(hostname, version, installID, ip string) (*License, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	code, err := NewLicenseCode()
	if err != nil {
		return nil, "", err
	}
	user, err := NewSiteUsername()
	if err != nil {
		return nil, "", err
	}
	secret, err := NewSitePassword()
	if err != nil {
		return nil, "", err
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(secret), bcrypt.DefaultCost)
	if err != nil {
		return nil, "", err
	}
	l := &License{
		Code:       code,
		Username:   user,
		SecretHash: string(hash),
		CreatedAt:  time.Now().UTC(),
		CreatedIP:  ip,
		State:      "pending",
		Hostname:   truncate(hostname, 128),
		Version:    truncate(version, 32),
		InstallID:  truncate(installID, 64),
		LastSeenAt: time.Now().UTC(),
		LastIP:     ip,
	}
	s.data.Licenses = append(s.data.Licenses, l)
	s.byCode[l.Code] = l
	if err := s.persistLocked(); err != nil {
		s.data.Licenses = s.data.Licenses[:len(s.data.Licenses)-1]
		delete(s.byCode, l.Code)
		return nil, "", err
	}
	return l, secret, nil
}

// ByCode 按授权码查（已规范化）。
func (s *Store) ByCode(code string) (*License, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	l, ok := s.byCode[normalizeCode(code)]
	if !ok {
		return nil, false
	}
	cp := *l
	return &cp, true
}

// Authenticate 用「用户名或授权码 + 密码」登录。
// 失败统一返回 ErrBadCredentials，不区分"用户不存在"。
func (s *Store) Authenticate(login, password string) (*License, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	login = strings.TrimSpace(login)
	var l *License
	if strings.HasPrefix(strings.ToUpper(login), "KVM") {
		l = s.byCode[normalizeCode(login)]
	} else {
		for _, cand := range s.data.Licenses {
			if strings.EqualFold(cand.Username, login) || strings.EqualFold(cand.AccountName, login) {
				l = cand
				break
			}
		}
	}
	if l == nil {
		return nil, ErrBadCredentials
	}
	now := time.Now()
	if l.Disabled {
		return nil, ErrDisabled
	}
	if !l.LockedUntil.IsZero() && now.Before(l.LockedUntil) {
		return nil, ErrLocked
	}

	hash := l.PasswordHash
	if hash == "" {
		hash = l.SecretHash
	}
	if hash == "" || bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) != nil {
		l.FailedLogins++
		if l.FailedLogins >= 8 {
			l.LockedUntil = now.Add(15 * time.Minute)
			l.FailedLogins = 0
		}
		_ = s.persistLocked()
		return nil, ErrBadCredentials
	}
	l.FailedLogins = 0
	l.LockedUntil = time.Time{}
	l.LastSeenAt = now.UTC()
	_ = s.persistLocked()
	cp := *l
	return &cp, nil
}

var (
	ErrBadCredentials = errors.New("credentials_invalid")
	ErrDisabled       = errors.New("license_disabled")
	ErrLocked         = errors.New("too_many_attempts")
	ErrNotFound       = errors.New("license_not_found")
	ErrConflict       = errors.New("conflict")
)

// Update 在写锁内做读-改-写（回调返回 error 则回滚）。
func (s *Store) Update(code string, fn func(*License) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, ok := s.byCode[normalizeCode(code)]
	if !ok {
		return ErrNotFound
	}
	backup := *l
	if err := fn(l); err != nil {
		*l = backup
		return err
	}
	if err := s.persistLocked(); err != nil {
		*l = backup
		return err
	}
	return nil
}

// ---------------------------------------------------------------- 绑定流程

// Bind 首次绑定：设置账户名 + 新密码。
// 绑定后初始密码立即失效，账号只能用自己的密码登录。
func (s *Store) Bind(code, account, password string) error {
	if !validAccount(account) {
		return fmt.Errorf("account_invalid")
	}
	if err := checkPasswordStrength(password); err != nil {
		return err
	}
	return s.Update(code, func(l *License) error {
		if l.State == "active" {
			return ErrConflict
		}
		if l.Disabled {
			return ErrDisabled
		}
		hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
		if err != nil {
			return err
		}
		for _, other := range s.data.Licenses {
			if other.Code == l.Code {
				continue
			}
			if strings.EqualFold(other.AccountName, account) {
				return fmt.Errorf("account_taken")
			}
		}
		l.AccountName = account
		l.PasswordHash = string(hash)
		l.SecretHash = ""
		l.State = "active"
		l.BoundAt = time.Now().UTC()
		return nil
	})
}

// SetPassword 已绑定账号改密。
func (s *Store) SetPassword(code, oldPassword, newPassword string) error {
	if err := checkPasswordStrength(newPassword); err != nil {
		return err
	}
	return s.Update(code, func(l *License) error {
		if l.PasswordHash == "" {
			return fmt.Errorf("account_not_bound")
		}
		if bcrypt.CompareHashAndPassword([]byte(l.PasswordHash), []byte(oldPassword)) != nil {
			return ErrBadCredentials
		}
		hash, err := bcrypt.GenerateFromPassword([]byte(newPassword), bcrypt.DefaultCost)
		if err != nil {
			return err
		}
		l.PasswordHash = string(hash)
		return nil
	})
}

// StartEmailVerification 生成验证码并暂存（真正的发送由 handler 负责）。
func (s *Store) StartEmailVerification(code, email string) (string, error) {
	if !validEmail(email) {
		return "", fmt.Errorf("email_invalid")
	}
	otp, err := NewNumericCode()
	if err != nil {
		return "", err
	}
	err = s.Update(code, func(l *License) error {
		if l.Disabled {
			return ErrDisabled
		}
		l.Email = email
		l.EmailCode = otp
		l.EmailCodeExp = time.Now().UTC().Add(15 * time.Minute)
		l.EmailVerified = false
		return nil
	})
	if err != nil {
		return "", err
	}
	return otp, nil
}

// ConfirmEmail 校验验证码并置为已验证。
func (s *Store) ConfirmEmail(code, otp string) error {
	return s.Update(code, func(l *License) error {
		if l.EmailCode == "" || l.EmailCodeExp.IsZero() {
			return fmt.Errorf("email_code_missing")
		}
		if time.Now().UTC().After(l.EmailCodeExp) {
			return fmt.Errorf("email_code_expired")
		}
		if subtle.ConstantTimeCompare([]byte(l.EmailCode), []byte(strings.TrimSpace(otp))) != 1 {
			return fmt.Errorf("email_code_invalid")
		}
		l.EmailCode = ""
		l.EmailCodeExp = time.Time{}
		l.EmailVerified = true
		return nil
	})
}

// Touch 安装器/主控心跳：更新机器信息与最后活跃时间。
func (s *Store) Touch(code, hostname, version, ip string) error {
	return s.Update(code, func(l *License) error {
		l.LastSeenAt = time.Now().UTC()
		l.LastIP = ip
		if hostname != "" {
			l.Hostname = truncate(hostname, 128)
		}
		if version != "" {
			l.Version = truncate(version, 32)
		}
		return nil
	})
}

// AdminSetDisabled 管理后台启停授权。
func (s *Store) AdminSetDisabled(code string, disabled bool) error {
	return s.Update(code, func(l *License) error {
		l.Disabled = disabled
		return nil
	})
}

// AdminNote 管理后台备注。
func (s *Store) AdminNote(code, note string) error {
	return s.Update(code, func(l *License) error {
		l.Notes = truncate(note, 500)
		return nil
	})
}

// List 管理后台列表（按签发时间倒序），脱敏：不回传任何密码哈希。
func (s *Store) List() []map[string]any {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]map[string]any, 0, len(s.data.Licenses))
	for _, l := range s.data.Licenses {
		out = append(out, map[string]any{
			"code":           l.Code,
			"username":       l.Username,
			"account_name":   l.AccountName,
			"email":          l.Email,
			"email_verified": l.EmailVerified,
			"state":          l.State,
			"hostname":       l.Hostname,
			"version":        l.Version,
			"created_at":     l.CreatedAt,
			"last_seen_at":   l.LastSeenAt,
			"last_ip":        l.LastIP,
			"disabled":       l.Disabled,
			"notes":          l.Notes,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i]["created_at"].(time.Time).After(out[j]["created_at"].(time.Time))
	})
	return out
}

// Stats 概览。
func (s *Store) Stats() map[string]any {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var pending, active, disabled int
	for _, l := range s.data.Licenses {
		switch {
		case l.Disabled:
			disabled++
		case l.State == "active":
			active++
		default:
			pending++
		}
	}
	return map[string]any{
		"total":    len(s.data.Licenses),
		"pending":  pending,
		"active":   active,
		"disabled": disabled,
		"updated":  s.data.UpdatedAt,
	}
}

// ---------------------------------------------------------------- 校验助手

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// validAccount 账户名：3–32 位，字母开头，允许字母数字与 _ . -
func validAccount(s string) bool {
	if len(s) < 3 || len(s) > 32 {
		return false
	}
	for i, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z':
		case i > 0 && (r >= '0' && r <= '9' || r == '_' || r == '.' || r == '-'):
		default:
			return false
		}
	}
	return true
}

// checkPasswordStrength 密码：8–128 位，至少包含字母和数字。
func checkPasswordStrength(pw string) error {
	if len(pw) < 8 {
		return fmt.Errorf("password_too_short")
	}
	if len(pw) > 128 {
		return fmt.Errorf("password_too_long")
	}
	var hasLetter, hasDigit bool
	for _, r := range pw {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z':
			hasLetter = true
		case r >= '0' && r <= '9':
			hasDigit = true
		}
	}
	if !hasLetter || !hasDigit {
		return fmt.Errorf("password_too_weak")
	}
	return nil
}

// validEmail 宽松但足以挡住明显错误的邮箱校验。
func validEmail(s string) bool {
	if len(s) < 6 || len(s) > 254 {
		return false
	}
	at := strings.LastIndexByte(s, '@')
	if at <= 0 || at == len(s)-1 {
		return false
	}
	local, domain := s[:at], s[at+1:]
	if strings.ContainsAny(local, " \t\r\n@") || strings.ContainsAny(domain, " \t\r\n@") {
		return false
	}
	dot := strings.LastIndexByte(domain, '.')
	return dot > 0 && dot < len(domain)-1 && !strings.HasPrefix(domain, "-")
}
