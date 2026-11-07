package coreapi

// 平台基础数据查询（v0.9.0）：租户清单与网络清单。
//
// 为什么需要：
//   - 财务系统必须能拉"我服务的客户清单"（此前 /tenants/{id}/quotas 只能查自己）；
//   - 外部系统创建 VM 时必须知道 network_id（此前前端只能硬编码默认网络）。

import (
	"context"
	"net/http"
	"strings"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/gin-gonic/gin"

	"github.com/kvm-cloud/platform/internal/coredb"
)

// ListTenants GET /api/v1/tenants?state=&cursor=&limit=
// 平台级租户清单：平台密钥看全部，普通密钥只看自己。
func (a *API) ListTenants(c *gin.Context) {
	p, ok := principal(c, "tenants:read", true)
	if !ok {
		return
	}
	limit, ok := listLimit(c, 50)
	if !ok {
		return
	}
	curTime, curID, ok := parseCursor(c.Query("cursor"))
	if !ok {
		fail(c, http.StatusBadRequest, "invalid_cursor")
		return
	}
	tx, platform, err := a.beginPlatformRead(c, p)
	if err != nil {
		databaseError(c, err)
		return
	}
	defer tx.Rollback()
	// tenants 的 RLS 策略按 id 匹配；普通密钥自然只见自己那一行。
	b := query.Select("id", "name", "state", "created_at").
		From("kvmcloud_core.tenants").
		OrderBy("created_at DESC", "id DESC").Limit(uint64(limit + 1))
	if !platform {
		b = b.Where(sq.Eq{"id": p.TenantID.String()})
	}
	if !curTime.IsZero() {
		b = b.Where("(created_at, id) < (?, ?)", curTime, curID)
	}
	if v := c.Query("state"); v != "" {
		b = b.Where(sq.Eq{"state": v})
	}
	items, next, err := a.queryPage(c, tx, b,
		[]string{"id", "name", "state", "created_at"}, limit, "created_at", "id")
	if err != nil {
		databaseError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "next_cursor": next, "has_more": next != "",
		"platform_scope": platform, "request_id": c.GetString(requestIDKey)})
}

// ListNetworks GET /api/v1/networks — 可用网络（外部系统建 VM 需要 network_id）。
func (a *API) ListNetworks(c *gin.Context) {
	p, ok := principal(c, "vms:read", true)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 3*time.Second)
	defer cancel()
	tx, err := beginTenant(ctx, a.DB, p.TenantID)
	if err != nil {
		databaseError(c, err)
		return
	}
	defer tx.Rollback()
	sqlText, args, err := query.Select("id", "name", "ipv4_cidr::text", "ipv6_cidr::text",
		"state", "cluster_id").
		From("kvmcloud_core.networks").
		Where(sq.Eq{"tenant_id": p.TenantID.String()}).
		OrderBy("name").Limit(readLimit).ToSql()
	if err != nil {
		databaseError(c, err)
		return
	}
	rows, err := tx.QueryContext(ctx, sqlText, args...)
	if err != nil {
		databaseError(c, err)
		return
	}
	defer rows.Close()
	items, err := scanRows(rows, []string{"id", "name", "ipv4_cidr", "ipv6_cidr", "state", "cluster_id"})
	if err != nil {
		databaseError(c, err)
		return
	}
	if err = tx.Commit(); err != nil {
		databaseError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "request_id": c.GetString(requestIDKey)})
}

// PlatformTenantID 暴露平台租户 ID（前端与对接方常需判断"平台级"资源）。
func PlatformTenantID() string { return coredb.PlatformTenantID }

var _ = strings.TrimSpace
