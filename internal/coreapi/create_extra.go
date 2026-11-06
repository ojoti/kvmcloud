package coreapi

// 补齐前端已接入但后端未实现的两个写端点（v0.6.1）：
//   - POST /api/v1/security-groups                              创建安全组
//   - POST /api/v1/tenants/{id}/traffic-packages                购买流量包
// 与既有 handler 同模式：scope → 归属/状态校验 → 单事务写入 → 审计。

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// sgName 安全组名规范（与镜像源命名同风格：字母数字开头，1-64）。
var sgName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)

type createSecurityGroupRequest struct {
	Name string `json:"name"`
	// Description 前端可选字段；security_groups 表无此列（v1 不持久化，仅校验长度）。
	Description string `json:"description"`
}

// CreateSecurityGroup POST /api/v1/security-groups
func (a *API) CreateSecurityGroup(c *gin.Context) {
	p, ok := principal(c, "vms:write", true)
	if !ok {
		return
	}
	key := c.GetHeader("Idempotency-Key")
	if !idempotencyKey.MatchString(key) {
		fail(c, http.StatusBadRequest, "idempotency_key_required")
		return
	}
	var req createSecurityGroupRequest
	if !strictJSON(c, &req) {
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if !sgName.MatchString(req.Name) || len(req.Description) > 512 {
		failWithDetails(c, http.StatusUnprocessableEntity, "invalid_security_group",
			gin.H{"field": "name", "reason": "must_match_[A-Za-z0-9][A-Za-z0-9_.-]{0,63}"})
		return
	}
	_, hash, err := digestJSON(req)
	if err != nil {
		fail(c, http.StatusBadRequest, "invalid_request")
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()
	tx, err := beginTenant(ctx, a.DB, p.TenantID)
	if err != nil {
		databaseError(c, err)
		return
	}
	defer tx.Rollback()
	operation := "POST /api/v1/security-groups"
	replayed, err := a.claimIdempotency(ctx, tx, c, p, operation, key, hash)
	if err != nil {
		databaseError(c, err)
		return
	}
	if replayed {
		return
	}

	groupID := uuid.New()
	// (tenant_id, name) 唯一：重名 → 23505 → databaseError 映射 resource_conflict。
	if _, err = exec(ctx, tx, query.Insert("kvmcloud_core.security_groups").
		Columns("id", "tenant_id", "name").
		Values(groupID.String(), p.TenantID.String(), req.Name)); err != nil {
		databaseError(c, err)
		return
	}
	if err = audit(ctx, tx, c, p, p.TenantID.String(), "security_groups.create", "security_group", groupID); err != nil {
		databaseError(c, err)
		return
	}
	response, err := a.cacheIdempotentResponse(ctx, tx, p, operation, key,
		"/api/v1/security-groups", http.StatusCreated,
		gin.H{"id": groupID, "name": req.Name, "version": 1})
	if err != nil {
		databaseError(c, err)
		return
	}
	if err = tx.Commit(); err != nil {
		databaseError(c, err)
		return
	}
	c.Data(http.StatusCreated, "application/json", response)
}

type purchaseTrafficRequest struct {
	ProductID uuid.UUID `json:"product_id"`
	Quantity  int       `json:"quantity"`
}

// PurchaseTrafficPackage POST /api/v1/tenants/{id}/traffic-packages
// 钱包余额扣减 + 订单 + 流量包 + 账本，单事务；余额不足 fail-closed。
func (a *API) PurchaseTrafficPackage(c *gin.Context) {
	p, ok := principal(c, "billing:write", true)
	if !ok {
		return
	}
	tenantID, ok := parseUUIDParam(c, "id")
	if !ok {
		return
	}
	if tenantID != p.TenantID {
		fail(c, http.StatusNotFound, "tenant_not_found")
		return
	}
	key := c.GetHeader("Idempotency-Key")
	if !idempotencyKey.MatchString(key) {
		fail(c, http.StatusBadRequest, "idempotency_key_required")
		return
	}
	var req purchaseTrafficRequest
	if !strictJSON(c, &req) {
		return
	}
	if req.ProductID == uuid.Nil || req.Quantity < 1 || req.Quantity > 1000 {
		failWithDetails(c, http.StatusUnprocessableEntity, "invalid_purchase",
			gin.H{"field": "quantity", "reason": "must_be_between_1_and_1000"})
		return
	}
	_, hash, err := digestJSON(req)
	if err != nil {
		fail(c, http.StatusBadRequest, "invalid_request")
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()
	tx, err := beginTenant(ctx, a.DB, p.TenantID)
	if err != nil {
		databaseError(c, err)
		return
	}
	defer tx.Rollback()
	operation := "POST /api/v1/tenants/" + tenantID.String() + "/traffic-packages"
	replayed, err := a.claimIdempotency(ctx, tx, c, p, operation, key, hash)
	if err != nil {
		databaseError(c, err)
		return
	}
	if replayed {
		return
	}

	// 商品（平台级表，无 RLS；仅 active）。
	var bytesPerPack, priceMinor, validitySeconds int64
	var currency string
	err = row(ctx, tx, query.Select("bytes::bigint", "price_minor", "currency", "validity_seconds").
		From("kvmcloud_core.traffic_products").
		Where(sq.Eq{"id": req.ProductID.String(), "active": true}),
		&bytesPerPack, &priceMinor, &currency, &validitySeconds)
	if errors.Is(err, sql.ErrNoRows) {
		fail(c, http.StatusNotFound, "product_not_found")
		return
	}
	if err != nil {
		databaseError(c, err)
		return
	}
	amountMinor := priceMinor * int64(req.Quantity)

	// 钱包行锁 + 余额校验（同币种；无钱包视为余额 0）。
	var balance int64
	err = row(ctx, tx, query.Select("balance_minor").
		From("kvmcloud_core.tenant_wallets").
		Where(sq.Eq{"tenant_id": p.TenantID.String(), "currency": currency}).Suffix("FOR UPDATE"),
		&balance)
	if errors.Is(err, sql.ErrNoRows) {
		fail(c, http.StatusConflict, "insufficient_balance")
		return
	}
	if err != nil {
		databaseError(c, err)
		return
	}
	if balance < amountMinor {
		failWithDetails(c, http.StatusConflict, "insufficient_balance",
			gin.H{"balance_minor": balance, "required_minor": amountMinor})
		return
	}

	orderID, packageID, ledgerID := uuid.New(), uuid.New(), uuid.New()
	now := a.Now().UTC()
	expires := now.Add(time.Duration(validitySeconds) * time.Second)
	writes := []sq.Sqlizer{
		query.Update("kvmcloud_core.tenant_wallets").
			Set("balance_minor", sq.Expr("balance_minor - ?", amountMinor)).
			Set("version", sq.Expr("version + 1")).
			Where(sq.Eq{"tenant_id": p.TenantID.String(), "currency": currency}),
		query.Insert("kvmcloud_core.traffic_orders").Columns(
			"id", "tenant_id", "product_id", "quantity", "amount_minor", "currency", "state").
			Values(orderID.String(), p.TenantID.String(), req.ProductID.String(),
				req.Quantity, amountMinor, currency, "paid"),
		query.Insert("kvmcloud_core.traffic_packages").Columns(
			"id", "tenant_id", "order_id", "total_bytes", "remaining_bytes", "purchased_at", "expires_at").
			Values(packageID.String(), p.TenantID.String(), orderID.String(),
				bytesPerPack*int64(req.Quantity), bytesPerPack*int64(req.Quantity), now, expires),
		query.Insert("kvmcloud_core.billing_ledger").Columns(
			"id", "tenant_id", "currency", "order_id", "amount_minor", "kind").
			Values(ledgerID.String(), p.TenantID.String(), currency, orderID.String(),
				-amountMinor, "purchase"),
	}
	for _, write := range writes {
		if _, err = exec(ctx, tx, write); err != nil {
			databaseError(c, err)
			return
		}
	}
	if err = audit(ctx, tx, c, p, p.TenantID.String(), "billing.traffic.purchase", "traffic_package", packageID); err != nil {
		databaseError(c, err)
		return
	}
	response, err := a.cacheIdempotentResponse(ctx, tx, p, operation, key,
		"/api/v1/tenants/"+tenantID.String()+"/traffic-packages", http.StatusCreated,
		gin.H{"order_id": orderID, "package_id": packageID,
			"total_bytes": bytesPerPack * int64(req.Quantity), "expires_at": expires})
	if err != nil {
		databaseError(c, err)
		return
	}
	if err = tx.Commit(); err != nil {
		databaseError(c, err)
		return
	}
	c.Data(http.StatusCreated, "application/json", response)
}
