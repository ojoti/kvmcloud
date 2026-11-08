// Package tlsmgr 控制面内置 HTTPS 的证书管理器。
//
// 两种来源（互斥，env 优先）：
//   - env：CONTROL_TLS_CERT / CONTROL_TLS_KEY 指向 pem 文件（部署时由
//     /etc/cloud/control.env 配置，兼容 acme.sh 等外部签发管线；路径是
//     root 写入的部署配置，仅接受绝对路径，经标准库 tls.LoadX509KeyPair 加载）；
//   - upload：控制台 UI 上传 PEM（持久化到数据目录 tls/，0600），保存即热生效。
//
// 证书经 atomic.Pointer 持有，GetCertificate 供 tls.Config 回调，
// 轮换（Upload / env 文件被外部续期后 Reload）无需重启服务。
// Upload 校验 cert/key 配对（tls.X509KeyPair）与域名 SAN 匹配（fail-closed）；
// env 模式下 UI 上传被拒绝（409），避免静默覆盖部署侧配置。
package tlsmgr

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
)

// ErrEnvMode env 配置模式下拒绝 UI 上传（应改 /etc/cloud/control.env）。
var ErrEnvMode = errors.New("tls configured via control.env; edit CONTROL_TLS_CERT/CONTROL_TLS_KEY instead")

// ErrNoTLS 未配置任何证书。
var ErrNoTLS = errors.New("tls not configured")

// Mode 证书来源。
type Mode string

const (
	ModeNone   Mode = "none"
	ModeEnv    Mode = "env"    // CONTROL_TLS_CERT/KEY 路径
	ModeUpload Mode = "upload" // UI 上传（数据目录持久化）
)

// certInfo 证书元数据（Status 用）。
type certInfo struct {
	Domain    string    `json:"domain"`
	Issuer    string    `json:"issuer"`
	NotBefore time.Time `json:"not_before"`
	NotAfter  time.Time `json:"not_after"`
}

// Status TLS 配置状态（GET /settings/tls 响应体）。
type Status struct {
	Mode      Mode      `json:"mode"`
	HTTPSAddr string    `json:"https_addr"`
	Domain    string    `json:"domain"`
	Issuer    string    `json:"issuer"`
	NotBefore time.Time `json:"not_before,omitempty"`
	NotAfter  time.Time `json:"not_after,omitempty"`
	DaysLeft  int       `json:"days_left"`
}

// Manager 内置 HTTPS 证书管理器（nil-able：未启用时 api.Server 跳过 HTTPS 监听）。
type Manager struct {
	log       *slog.Logger
	storeDir  string // 证书落地目录（KVCLOUD_DATA_DIR/tls），文件名固定常量
	httpsAddr string

	envCertPath string // env 模式的证书/私钥路径（Reload 用）
	envKeyPath  string

	mode     atomic.Pointer[Mode]
	cert     atomic.Pointer[tls.Certificate]
	certMeta atomic.Pointer[certInfo]
	fromEnv  bool
}

// New 构造空管理器（mode=none）。
func New(log *slog.Logger, dataDir, httpsAddr string) *Manager {
	m := &Manager{
		log:       log,
		storeDir:  filepath.Join(filepath.Clean(dataDir), "tls"),
		httpsAddr: httpsAddr,
	}
	none := ModeNone
	m.mode.Store(&none)
	return m
}

// FromEnv 读取 env 配置（CONTROL_TLS_CERT/CONTROL_TLS_KEY）；二者齐备则加载为
// env 模式证书，否则返回 mode=none 的管理器（HTTPS 监听跳过）。
// 路径来自 /etc/cloud/control.env（root 部署配置），仅接受绝对路径；
// 经标准库 tls.LoadX509KeyPair 加载（解析 + 配对校验一体完成）。
func FromEnv(log *slog.Logger, dataDir, httpsAddr string) (*Manager, error) {
	m := New(log, dataDir, httpsAddr)
	certPath := os.Getenv("CONTROL_TLS_CERT")
	keyPath := os.Getenv("CONTROL_TLS_KEY")
	if certPath == "" && keyPath == "" {
		return m, nil
	}
	if certPath == "" || keyPath == "" {
		return nil, errors.New("CONTROL_TLS_CERT and CONTROL_TLS_KEY must be configured together")
	}
	if !filepath.IsAbs(certPath) || !filepath.IsAbs(keyPath) {
		return nil, errors.New("CONTROL_TLS_CERT/CONTROL_TLS_KEY 必须是绝对路径")
	}
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return nil, fmt.Errorf("load tls keypair: %w", err)
	}
	info, err := describe(cert)
	if err != nil {
		return nil, err
	}
	m.envCertPath, m.envKeyPath = certPath, keyPath
	m.cert.Store(&cert)
	m.certMeta.Store(info)
	env := ModeEnv
	m.mode.Store(&env)
	m.fromEnv = true
	m.log.Info("tls enabled from env", "domain", info.Domain, "https_addr", m.httpsAddr)
	return m, nil
}

// Enabled 是否有可用证书（决定 HTTPS 监听是否启动）。
func (m *Manager) Enabled() bool { return m.cert.Load() != nil }

// HTTPSAddr 内置 HTTPS 监听地址。
func (m *Manager) HTTPSAddr() string { return m.httpsAddr }

// GetCertificate tls.Config 回调（热加载：atomic 读，无需锁）。
func (m *Manager) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	c := m.cert.Load()
	if c == nil {
		return nil, ErrNoTLS
	}
	return c, nil
}

// Status 当前配置状态。
func (m *Manager) Status() Status {
	mode := *m.mode.Load()
	st := Status{Mode: mode, HTTPSAddr: m.httpsAddr}
	if info := m.certMeta.Load(); info != nil {
		st.Domain = info.Domain
		st.Issuer = info.Issuer
		st.NotBefore = info.NotBefore
		st.NotAfter = info.NotAfter
		st.DaysLeft = int(time.Until(info.NotAfter).Hours() / 24)
	}
	return st
}

// Upload UI 上传证书（env 模式拒绝；成功即热生效并持久化到数据目录）。
func (m *Manager) Upload(domain, certPEM, keyPEM string) (Status, error) {
	if m.fromEnv {
		return Status{}, ErrEnvMode
	}
	cert, err := tls.X509KeyPair([]byte(certPEM), []byte(keyPEM))
	if err != nil {
		return Status{}, fmt.Errorf("cert/key 不配对或格式错误: %w", err)
	}
	info, err := describe(cert)
	if err != nil {
		return Status{}, err
	}
	if domain != "" && !matchesDomain(info.Domain, domain) {
		return Status{}, fmt.Errorf("证书域名 %q 与设置的域名 %q 不匹配", info.Domain, domain)
	}
	// 先落盘（0600，同目录 rename 原子替换），再换内存证书——失败不污染运行态。
	if err := m.persist(domain, certPEM, keyPEM); err != nil {
		return Status{}, err
	}
	m.cert.Store(&cert)
	m.certMeta.Store(info)
	up := ModeUpload
	m.mode.Store(&up)
	m.log.Info("tls certificate updated via console", "domain", info.Domain,
		"not_after", info.NotAfter.Format(time.RFC3339))
	return m.Status(), nil
}

// Reload env 模式下重新加载证书文件（外部 acme.sh 续期后可调用）。
func (m *Manager) Reload() error {
	if !m.fromEnv {
		return ErrEnvMode
	}
	cert, err := tls.LoadX509KeyPair(m.envCertPath, m.envKeyPath)
	if err != nil {
		return err
	}
	info, err := describe(cert)
	if err != nil {
		return err
	}
	m.cert.Store(&cert)
	m.certMeta.Store(info)
	m.log.Info("tls certificate reloaded from env", "domain", info.Domain)
	return nil
}

// persist 证书落数据目录（0600；同目录临时文件 rename 原子替换）。
// 目录为启动时固定的数据目录，文件名全部来自固定常量，无动态成分。
func (m *Manager) persist(domain, certPEM, keyPEM string) error {
	if err := os.MkdirAll(m.storeDir, 0o700); err != nil {
		return fmt.Errorf("create tls dir: %w", err)
	}
	if err := writeStoreFile(m.storeDir, "cert.pem", []byte(certPEM)); err != nil {
		return err
	}
	if err := writeStoreFile(m.storeDir, "key.pem", []byte(keyPEM)); err != nil {
		return err
	}
	return writeStoreFile(m.storeDir, "domain.txt", []byte(domain))
}

// writeStoreFile 在 storeDir 下以固定文件名原子写入（临时文件 + rename，0600）。
func writeStoreFile(storeDir, name string, data []byte) error {
	final := filepath.Join(storeDir, name)
	tmp := final + ".new"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("write %s: %w", name, err)
	}
	if err := os.Rename(tmp, final); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("replace %s: %w", name, err)
	}
	return nil
}

// LoadPersisted 启动时恢复上次 UI 上传的证书（env 未配置时回退）。
// 文件缺失则静默跳过；损坏仅告警（可在 UI 重新上传）。
func (m *Manager) LoadPersisted() {
	if m.fromEnv || m.Enabled() {
		return
	}
	certPEM, err1 := readStoreFile(m.storeDir, "cert.pem")
	keyPEM, err2 := readStoreFile(m.storeDir, "key.pem")
	if err1 != nil || err2 != nil {
		return
	}
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		m.log.Warn("tls persisted state corrupt (re-upload via console)", "err", err)
		return
	}
	info, err := describe(cert)
	if err != nil {
		m.log.Warn("tls persisted state corrupt (re-upload via console)", "err", err)
		return
	}
	m.cert.Store(&cert)
	m.certMeta.Store(info)
	up := ModeUpload
	m.mode.Store(&up)
	m.log.Info("tls restored from data dir", "domain", info.Domain)
}

// readStoreFile 读取数据目录内的固定文件（缺失/非常规文件返回错误）。
func readStoreFile(storeDir, name string) ([]byte, error) {
	f, err := os.Open(filepath.Join(storeDir, name))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !stat.Mode().IsRegular() {
		return nil, fs.ErrInvalid
	}
	return io.ReadAll(io.LimitReader(f, 1<<20))
}

// describe 提取叶子证书元数据；Domain 取 CN（有 DNS SAN 时取第一个）。
// tls.LoadX509KeyPair 不填充 Leaf，此处按需解析。
func describe(cert tls.Certificate) (*certInfo, error) {
	leaf := cert.Leaf
	if leaf == nil && len(cert.Certificate) > 0 {
		var err error
		leaf, err = x509.ParseCertificate(cert.Certificate[0])
		if err != nil {
			return nil, fmt.Errorf("parse leaf certificate: %w", err)
		}
	}
	if leaf == nil {
		return nil, errors.New("empty certificate chain")
	}
	domain := leaf.Subject.CommonName
	if len(leaf.DNSNames) > 0 {
		domain = leaf.DNSNames[0]
	}
	return &certInfo{
		Domain:    domain,
		Issuer:    leaf.Issuer.CommonName,
		NotBefore: leaf.NotBefore,
		NotAfter:  leaf.NotAfter,
	}, nil
}

// matchesDomain 证书域名与设置域名匹配（精确或单级通配，RFC 6125 语义）。
func matchesDomain(certDomain, want string) bool {
	if certDomain == want {
		return true
	}
	if strings.HasPrefix(certDomain, "*.") {
		suffix := certDomain[1:] // ".example.com"
		if strings.HasSuffix(want, suffix) {
			rest := strings.TrimSuffix(want, suffix)
			return rest != "" && !strings.Contains(rest, ".")
		}
	}
	return false
}
