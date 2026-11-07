package coreapi

// 系统设置（模块 14）：控制台 TLS 证书 / 域名。
//
// 证书来源两种（互斥，见 internal/tlsmgr）：
//   - env（CONTROL_TLS_CERT/CONTROL_TLS_KEY）：部署配置优先，UI 上传被拒（409）；
//   - upload（本模块 PUT）：cert/key PEM 直接在请求体传输（不落盘到 DB），
//     校验配对 + 域名 SAN 匹配后交 tlsmgr 热加载并持久化到主控数据目录。
//
// 域名等元数据存 console_settings（平台级键值，无租户隔离）；private key
// 只经内存传递，绝不写库、绝不回显（GET 只返回元数据与状态）。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/kvm-cloud/platform/internal/coredb"
	"github.com/kvm-cloud/platform/internal/tlsmgr"
)

// settingsKeyTLS console_settings 中的 TLS 元数据键。
const settingsKeyTLS = "tls"

// 域名规范：标签 1-63 字符，总长 ≤253；支持单级通配（证书侧校验兜底）。
var settingsDomain = regexp.MustCompile(`^(\*\.)?([a-z0-9]([a-z0-9-]*[a-z0-9])?\.)+[a-z]{2,63}$`)

// PEM 大小上限（链式证书 + 中间链一般 <16KB；封顶防滥用）。
const (
	uploadCertMax = 64 << 10
	uploadKeyMax  = 16 << 10
)

type putTLSRequest struct {
	Domain  string `json:"domain"`
	CertPEM string `json:"cert_pem"`
	KeyPEM  string `json:"key_pem"`
}

// GetTLSSettings GET /api/v1/settings/tls — 当前 TLS 状态（只含元数据）。
func (a *API) GetTLSSettings(c *gin.Context) {
	if _, ok := principal(c, "settings:read", true); !ok {
		return
	}
	domain := a.settingGet(c.Request.Context(), settingsKeyTLS)
	if a.tls == nil {
		// 未启用内置 HTTPS：告知前端状态与入口提示。
		c.JSON(http.StatusOK, gin.H{"mode": "none", "https_enabled": false,
			"domain": domain, "hint": "内置 HTTPS 未启用：在 control.env 配置 CONTROL_TLS_CERT/CONTROL_TLS_KEY 后重启，或通过下方表单上传证书"})
		return
	}
	st := a.tls.Status()
	c.JSON(http.StatusOK, gin.H{"mode": st.Mode, "https_enabled": true,
		"https_addr": st.HTTPSAddr, "domain": domain, "cert_domain": st.Domain,
		"issuer": st.Issuer, "not_before": st.NotBefore, "not_after": st.NotAfter,
		"days_left": st.DaysLeft})
}

// PutTLSSettings PUT /api/v1/settings/tls — 上传证书并热生效。
func (a *API) PutTLSSettings(c *gin.Context) {
	if _, ok := principal(c, "settings:write", true); !ok {
		return
	}
	if a.tls == nil {
		fail(c, http.StatusConflict, "tls_not_enabled")
		return
	}
	var req putTLSRequest
	if !strictJSON(c, &req) {
		return
	}
	req.Domain = strings.ToLower(strings.TrimSpace(req.Domain))
	req.Domain = strings.TrimSuffix(req.Domain, ".")
	if req.Domain != "" && (len(req.Domain) > 253 || !settingsDomain.MatchString(req.Domain)) {
		failWithDetails(c, http.StatusUnprocessableEntity, "validation_failed",
			gin.H{"domain": "域名格式无效（支持单级通配 *.example.com）"})
		return
	}
	if req.CertPEM == "" || req.KeyPEM == "" {
		failWithDetails(c, http.StatusUnprocessableEntity, "validation_failed",
			gin.H{"cert_pem": "证书与私钥 PEM 均必填"})
		return
	}
	if len(req.CertPEM) > uploadCertMax || len(req.KeyPEM) > uploadKeyMax {
		fail(c, http.StatusRequestEntityTooLarge, "pem_too_large")
		return
	}
	// env 模式（ErrEnvMode）→ 409；校验失败（配对/域名）→ 422（错误文本只含
	// 证书域名，不含密钥材料）。
	p, _ := c.Get(principalKey)
	principalValue, _ := p.(Principal)
	st, err := a.tls.Upload(req.Domain, req.CertPEM, req.KeyPEM)
	if err != nil {
		if errors.Is(err, tlsmgr.ErrEnvMode) {
			fail(c, http.StatusConflict, "tls_env_mode")
			return
		}
		failWithDetails(c, http.StatusUnprocessableEntity, "validation_failed",
			gin.H{"cert_pem": err.Error()})
		return
	}
	// 设置落库 + 审计（改证书属敏感操作；单事务）。
	if err := a.settingPutAudited(c.Request.Context(), principalValue, settingsKeyTLS,
		map[string]any{"domain": req.Domain}, "settings.tls", req.Domain); err != nil {
		databaseError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"mode": st.Mode, "https_addr": st.HTTPSAddr,
		"domain": req.Domain, "cert_domain": st.Domain, "issuer": st.Issuer,
		"not_after": st.NotAfter, "days_left": st.DaysLeft})
}

// settingGet 读平台级设置（console_settings；RLS 外，键固定白名单）。
func (a *API) settingGet(c context.Context, key string) string {
	var value []byte
	if err := a.DB.QueryRowContext(c,
		"SELECT value FROM kvmcloud_core.console_settings WHERE key = $1", key).Scan(&value); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ""
		}
		return ""
	}
	var m map[string]any
	if json.Unmarshal(value, &m) != nil {
		return ""
	}
	if d, ok := m["domain"].(string); ok {
		return d
	}
	return ""
}

// settingPut 写平台级设置（UPSERT）。
func (a *API) settingPut(c context.Context, key string, value map[string]any) error {
	body, err := json.Marshal(value)
	if err != nil {
		return err
	}
	_, err = a.DB.ExecContext(c,
		"INSERT INTO kvmcloud_core.console_settings (key, value) VALUES ($1, $2::jsonb) "+
			"ON CONFLICT (key) DO UPDATE SET value = $2::jsonb, updated_at = now()", key, string(body))
	return err
}

// settingPutAudited 设置落库 + 审计（单事务；敏感操作可追溯）。
// console_settings 无 RLS（平台级），审计 tenant 绑定平台租户。
// 但 audit_logs 是 FORCE RLS 表：事务必须先绑定 app.tenant_id，否则审计
// INSERT 被策略拒绝（M-04：历史上 TLS 上传等敏感操作审计静默丢失）。
func (a *API) settingPutAudited(c context.Context, p Principal, key string,
	value map[string]any, action, resourceName string) error {
	body, err := json.Marshal(value)
	if err != nil {
		return err
	}
	platformTenant, err := uuid.Parse(coredb.PlatformTenantID)
	if err != nil {
		return err
	}
	tx, err := beginTenant(c, a.DB, platformTenant)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rid := uuid.New()
	if _, err = tx.ExecContext(c,
		"INSERT INTO kvmcloud_core.console_settings (key, value) VALUES ($1, $2::jsonb) "+
			"ON CONFLICT (key) DO UPDATE SET value = $2::jsonb, updated_at = now()", key, string(body)); err != nil {
		return err
	}
	// 与 audit() 同形状（此处无 gin.Context，request_id 由调用链带 c.Set 注入后
	// 不可达——直接生成；action/resource 白名单在调用方固定）。
	if _, err = tx.ExecContext(c,
		"INSERT INTO kvmcloud_core.audit_logs (id, tenant_id, actor_id, request_id, action, resource_type, resource_id, outcome, safe_metadata) "+
			"VALUES ($1, $2, $3, $4, $5, 'setting', $6, 'accepted', '{}'::jsonb)",
		uuid.NewString(), coredb.PlatformTenantID, p.ID.String(), rid.String(),
		action, rid.String()); err != nil {
		return err
	}
	return tx.Commit()
}
