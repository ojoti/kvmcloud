package coreapi

// 财务/业务系统对接 API（v0.9.0）。
//
// 背景：此前 billing_ledger / traffic_orders / usage_reports 一条查询接口都没有，
// 钱包无充值入口，也没有跨租户视角 —— 外部财务系统无法对账。
//
// 两级可见性：
//   - 普通密钥（绑定单一租户）：只看本租户数据（既有 RLS tenant_isolation）；
//   - 平台密钥（platform:read）：可查全平台（010 迁移的 platform_read 策略，
//     由 beginPlatformRead 绑定会话变量 app.platform_read='true'）。
//
// 所有查询都走 keyset 游标（created_at,id 复合），避免"最近 N 条窗口"
// 无法导出全量历史的问题。

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/gin-gonic/gin"

	"github.com/kvm-cloud/platform/internal/coredb"
	"github.com/google/uuid"
)

// billingPageLimit 报表类分页上限（比业务列表小：行更宽、聚合更重）。
const billingPageLimit = 200

// beginPlatformRead 开启只读事务；持有 platform:read 时绑定平台读变量，
// 使 010 的 platform_read 策略生效（可跨租户）。否则退化为租户视图。
//
// bug 修复（v1.0.0）：此前这里 `ctx, cancel := context.WithTimeout(...)` 后
// `defer cancel()`，函数一返回就取消了事务的 context —— 调用方拿到的 tx 已经
// 失效，任何后续查询都报 "sql: transaction has already been committed or
// rolled back"，/billing/* 随机 503。超时改为在事务内用 statement_timeout 表达，
// 事务生命周期跟随请求 context。
func (a *API) beginPlatformRead(c *gin.Context, p Principal) (*sql.Tx, bool, error) {
	ctx := c.Request.Context()
	tx, err := a.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, false, err
	}
	platform := p.Scopes["platform:read"]
	// 同时绑定租户（普通密钥）与平台标志（平台密钥）；两者互不冲突：
	// 策略是 OR 语义，租户连接看到自己、平台连接看到全部。
	sqlText := "SELECT set_config('app.tenant_id', $1, true), " +
		"set_config('app.platform_read', $2, true), " +
		"set_config('statement_timeout', '5s', true)"
	if _, err = tx.ExecContext(ctx, sqlText, p.TenantID.String(), boolStr(platform)); err != nil {
		_ = tx.Rollback()
		return nil, false, err
	}
	return tx, platform, nil
}

func boolStr(v bool) string {
	if v {
		return "true"
	}
	return "false"
}

// parseTimeWindow 解析 from/to（RFC3339）；跨度上限 366 天（防全表扫描）。
func parseTimeWindow(c *gin.Context, defDays int) (time.Time, time.Time, bool) {
	now := time.Now().UTC()
	to := now
	from := now.AddDate(0, 0, -defDays)
	if raw := c.Query("to"); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			failWithDetails(c, http.StatusUnprocessableEntity, "invalid_time_window",
				gin.H{"field": "to", "reason": "must_be_rfc3339"})
			return time.Time{}, time.Time{}, false
		}
		to = t.UTC()
	}
	if raw := c.Query("from"); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			failWithDetails(c, http.StatusUnprocessableEntity, "invalid_time_window",
				gin.H{"field": "from", "reason": "must_be_rfc3339"})
			return time.Time{}, time.Time{}, false
		}
		from = t.UTC()
	}
	if to.Before(from) {
		failWithDetails(c, http.StatusUnprocessableEntity, "invalid_time_window",
			gin.H{"reason": "from_must_be_before_to"})
		return time.Time{}, time.Time{}, false
	}
	if to.Sub(from) > 366*24*time.Hour {
		failWithDetails(c, http.StatusUnprocessableEntity, "invalid_time_window",
			gin.H{"reason": "span_exceeds_366_days"})
		return time.Time{}, time.Time{}, false
	}
	return from, to, true
}

// parseCursor 解析 keyset 游标 `<rfc3339nano>|<uuid>`。
func parseCursor(raw string) (time.Time, string, bool) {
	if raw == "" {
		return time.Time{}, "", true
	}
	parts := strings.SplitN(raw, "|", 2)
	if len(parts) != 2 {
		return time.Time{}, "", false
	}
	t, err := time.Parse(time.RFC3339Nano, parts[0])
	if err != nil {
		return time.Time{}, "", false
	}
	if _, err := uuid.Parse(parts[1]); err != nil {
		return time.Time{}, "", false
	}
	return t.UTC(), parts[1], true
}

// cursorOf 生成游标（最后一行的 created_at + id）。
func cursorOf(t time.Time, id string) string {
	return t.UTC().Format(time.RFC3339Nano) + "|" + id
}

// listLimit 解析 limit（默认 50，上限 billingPageLimit）。
func listLimit(c *gin.Context, def int) (int, bool) {
	raw := c.Query("limit")
	if raw == "" {
		return def, true
	}
	n := 0
	for _, ch := range raw {
		if ch < '0' || ch > '9' {
			fail(c, http.StatusBadRequest, "invalid_limit")
			return 0, false
		}
		n = n*10 + int(ch-'0')
		if n > 10000 {
			fail(c, http.StatusBadRequest, "invalid_limit")
			return 0, false
		}
	}
	if n < 1 || n > billingPageLimit {
		fail(c, http.StatusBadRequest, "invalid_limit")
		return 0, false
	}
	return n, true
}

// ---------------- 分页查询辅助 ----------------

// queryPage 执行 keyset 分页查询，返回本页 items 与下一页游标。
// 调用方已 Limit(limit+1)：多取一行用于判断 has_more（不返回值）。
// cursorCols 为游标列（时间列 + id 列）；游标值取自本页最后一行。
func (a *API) queryPage(c *gin.Context, tx *sql.Tx, b sq.SelectBuilder,
	cols []string, limit int, cursorCols ...string) ([]map[string]any, string, error) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()
	sqlText, args, err := b.ToSql()
	if err != nil {
		return nil, "", err
	}
	rows, err := tx.QueryContext(ctx, sqlText, args...)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	all, err := scanRows(rows, cols)
	if err != nil {
		return nil, "", err
	}
	next := ""
	if len(all) > limit {
		all = all[:limit]
		last := all[len(all)-1]
		// 游标列：第一个是时间（time.Time），第二个是 id（字符串）。
		if t, ok := last[cursorCols[0]].(time.Time); ok {
			if id, ok2 := last[cursorCols[1]].(string); ok2 {
				next = cursorOf(t, id)
			}
		}
	}
	return all, next, nil
}

// queryAll 执行不分页查询（小结果集：钱包、商品目录）。
func (a *API) queryAll(c *gin.Context, tx *sql.Tx, b sq.SelectBuilder,
	cols []string) ([]map[string]any, error) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()
	sqlText, args, err := b.ToSql()
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, sqlText, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanRows(rows, cols)
}

// scanRows 把结果集扫描为 []map（列名 → 值）。
func scanRows(rows *sql.Rows, cols []string) ([]map[string]any, error) {
	items := []map[string]any{}
	for rows.Next() {
		values := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range values {
			ptrs[i] = &values[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		item := make(map[string]any, len(cols))
		for i, c := range cols {
			item[c] = normalizeValue(values[i])
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// normalizeValue 把驱动返回的 []byte 转成 string（JSON 可序列化）。
func normalizeValue(v any) any {
	if b, ok := v.([]byte); ok {
		return string(b)
	}
	return v
}

// ---------------- 账单流水 ----------------

// ListBillingLedger GET /api/v1/billing/ledger
// 参数：from,to（默认近 30 天）、kind、order_id、cursor、limit。
func (a *API) ListBillingLedger(c *gin.Context) {
	p, ok := principal(c, "billing:read", true)
	if !ok {
		return
	}
	from, to, ok := parseTimeWindow(c, 30)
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
	tx, _, err := a.beginPlatformRead(c, p)
	if err != nil {
		databaseError(c, err)
		return
	}
	defer tx.Rollback()

	b := query.Select("id", "tenant_id", "currency", "order_id", "report_id",
		"amount_minor", "kind", "created_at").
		From("kvmcloud_core.billing_ledger").
		Where("created_at >= ? AND created_at <= ?", from, to).
		OrderBy("created_at DESC", "id DESC").Limit(uint64(limit + 1))
	if !curTime.IsZero() {
		b = b.Where("(created_at, id) < (?, ?)", curTime, curID)
	}
	if v := c.Query("kind"); v != "" {
		b = b.Where(sq.Eq{"kind": v})
	}
	if v := c.Query("order_id"); v != "" {
		if _, err := uuid.Parse(v); err != nil {
			fail(c, http.StatusBadRequest, "invalid_order_id")
			return
		}
		b = b.Where(sq.Eq{"order_id": v})
	}
	cols := []string{"id", "tenant_id", "currency", "order_id", "report_id",
		"amount_minor", "kind", "created_at"}
	items, next, err := a.queryPage(c, tx, b, cols, limit, "created_at", "id")
	if err != nil {
		databaseError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "next_cursor": next, "has_more": next != "",
		"from": from, "to": to, "request_id": c.GetString(requestIDKey)})
}

// ListBillingOrders GET /api/v1/billing/orders
func (a *API) ListBillingOrders(c *gin.Context) {
	p, ok := principal(c, "billing:read", true)
	if !ok {
		return
	}
	from, to, ok := parseTimeWindow(c, 90)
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
	tx, _, err := a.beginPlatformRead(c, p)
	if err != nil {
		databaseError(c, err)
		return
	}
	defer tx.Rollback()
	b := query.Select("id", "tenant_id", "product_id", "quantity", "amount_minor",
		"currency", "state", "created_at").
		From("kvmcloud_core.traffic_orders").
		Where("created_at >= ? AND created_at <= ?", from, to).
		OrderBy("created_at DESC", "id DESC").Limit(uint64(limit + 1))
	if !curTime.IsZero() {
		b = b.Where("(created_at, id) < (?, ?)", curTime, curID)
	}
	if v := c.Query("state"); v != "" {
		b = b.Where(sq.Eq{"state": v})
	}
	cols := []string{"id", "tenant_id", "product_id", "quantity", "amount_minor",
		"currency", "state", "created_at"}
	items, next, err := a.queryPage(c, tx, b, cols, limit, "created_at", "id")
	if err != nil {
		databaseError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "next_cursor": next, "has_more": next != "",
		"from": from, "to": to, "request_id": c.GetString(requestIDKey)})
}

// ListBillingWallets GET /api/v1/billing/wallets — 钱包余额（含 version）。
func (a *API) ListBillingWallets(c *gin.Context) {
	p, ok := principal(c, "billing:read", true)
	if !ok {
		return
	}
	tx, _, err := a.beginPlatformRead(c, p)
	if err != nil {
		databaseError(c, err)
		return
	}
	defer tx.Rollback()
	b := query.Select("tenant_id", "currency", "balance_minor::text", "version").
		From("kvmcloud_core.tenant_wallets").
		OrderBy("tenant_id", "currency").Limit(readLimit)
	if v := c.Query("currency"); v != "" {
		if len(v) != 3 {
			failWithDetails(c, http.StatusUnprocessableEntity, "invalid_currency",
				gin.H{"field": "currency", "reason": "must_be_3_letters"})
			return
		}
		b = b.Where(sq.Eq{"currency": strings.ToUpper(v)})
	}
	items, err := a.queryAll(c, tx, b, []string{"tenant_id", "currency", "balance_minor", "version"})
	if err != nil {
		databaseError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "request_id": c.GetString(requestIDKey)})
}

// ListUsageReports GET /api/v1/billing/usage-reports — 出向流量用量明细。
func (a *API) ListUsageReports(c *gin.Context) {
	p, ok := principal(c, "billing:read", true)
	if !ok {
		return
	}
	from, to, ok := parseTimeWindow(c, 30)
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
	tx, _, err := a.beginPlatformRead(c, p)
	if err != nil {
		databaseError(c, err)
		return
	}
	defer tx.Rollback()
	b := query.Select("id", "tenant_id", "vm_id", "node_id", "egress_delta_bytes::text",
		"period_start", "period_end", "billed_at", "received_at").
		From("kvmcloud_core.usage_reports").
		Where("period_start >= ? AND period_start <= ?", from, to).
		OrderBy("period_start DESC", "id DESC").Limit(uint64(limit + 1))
	if !curTime.IsZero() {
		b = b.Where("(period_start, id) < (?, ?)", curTime, curID)
	}
	if v := c.Query("vm_id"); v != "" {
		if _, err := uuid.Parse(v); err != nil {
			fail(c, http.StatusBadRequest, "invalid_vm_id")
			return
		}
		b = b.Where(sq.Eq{"vm_id": v})
	}
	cols := []string{"id", "tenant_id", "vm_id", "node_id", "egress_delta_bytes",
		"period_start", "period_end", "billed_at", "received_at"}
	items, next, err := a.queryPage(c, tx, b, cols, limit, "period_start", "id")
	if err != nil {
		databaseError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "next_cursor": next, "has_more": next != "",
		"from": from, "to": to, "request_id": c.GetString(requestIDKey)})
}

// ListTrafficDebits GET /api/v1/billing/traffic-debits — 用量抵扣明细。
func (a *API) ListTrafficDebits(c *gin.Context) {
	p, ok := principal(c, "billing:read", true)
	if !ok {
		return
	}
	from, to, ok := parseTimeWindow(c, 30)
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
	tx, _, err := a.beginPlatformRead(c, p)
	if err != nil {
		databaseError(c, err)
		return
	}
	defer tx.Rollback()
	b := query.Select("id", "tenant_id", "report_id", "package_id", "bytes::text",
		"kind", "created_at").
		From("kvmcloud_core.traffic_debits").
		Where("created_at >= ? AND created_at <= ?", from, to).
		OrderBy("created_at DESC", "id DESC").Limit(uint64(limit + 1))
	if !curTime.IsZero() {
		b = b.Where("(created_at, id) < (?, ?)", curTime, curID)
	}
	if v := c.Query("kind"); v != "" {
		b = b.Where(sq.Eq{"kind": v})
	}
	if v := c.Query("package_id"); v != "" {
		if _, err := uuid.Parse(v); err != nil {
			fail(c, http.StatusBadRequest, "invalid_package_id")
			return
		}
		b = b.Where(sq.Eq{"package_id": v})
	}
	cols := []string{"id", "tenant_id", "report_id", "package_id", "bytes", "kind", "created_at"}
	items, next, err := a.queryPage(c, tx, b, cols, limit, "created_at", "id")
	if err != nil {
		databaseError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "next_cursor": next, "has_more": next != "",
		"from": from, "to": to, "request_id": c.GetString(requestIDKey)})
}

// ---------------- 钱包充值 ----------------

type topupRequest struct {
	AmountMinor int64  `json:"amount_minor"`
	ExternalRef string `json:"external_ref"` // 外部支付流水号（对账关联）
	Note        string `json:"note"`
}

// TopupWallet POST /api/v1/billing/wallets/{currency}/topups
// 钱包入账 + billing_ledger(kind='topup') + 审计，单事务；幂等键必填。
func (a *API) TopupWallet(c *gin.Context) {
	p, ok := principal(c, "billing:topup", true)
	if !ok {
		return
	}
	// 专用 scope 阻止持通用 billing:write 的主体（含平台 billing 角色与对接密钥）
	// 凭空给钱包加余额；租户 ID 检查再限定为平台代充值操作。
	// 平台管理员代充 = 线下收款后的入账动作；在线支付网关接入前不存在
	// "租户自助充值"这个合法入口。
	if p.TenantID.String() != coredb.PlatformTenantID {
		fail(c, http.StatusForbidden, "topup_platform_only")
		return
	}
	currency := strings.ToUpper(strings.TrimSpace(c.Param("currency")))
	if len(currency) != 3 {
		failWithDetails(c, http.StatusUnprocessableEntity, "invalid_currency",
			gin.H{"field": "currency", "reason": "must_be_3_letters"})
		return
	}
	key := c.GetHeader("Idempotency-Key")
	if !idempotencyKey.MatchString(key) {
		fail(c, http.StatusBadRequest, "idempotency_key_required")
		return
	}
	var req topupRequest
	if !strictJSON(c, &req) {
		return
	}
	if req.AmountMinor <= 0 || req.AmountMinor > 100_000_000_00 {
		failWithDetails(c, http.StatusUnprocessableEntity, "invalid_topup",
			gin.H{"field": "amount_minor", "reason": "must_be_positive_and_reasonable"})
		return
	}
	// external_ref 必填（对账凭证）：与迁移 012 的唯一索引配合，
	// 同一笔支付流水只能入账一次 —— 重复提交同一 ref 直接 409。
	if strings.TrimSpace(req.ExternalRef) == "" {
		failWithDetails(c, http.StatusUnprocessableEntity, "invalid_topup",
			gin.H{"field": "external_ref", "reason": "required（支付流水/凭证号）"})
		return
	}
	if len(req.ExternalRef) > 128 || len(req.Note) > 512 {
		failWithDetails(c, http.StatusUnprocessableEntity, "invalid_topup",
			gin.H{"field": "external_ref", "reason": "too_long"})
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
	operation := "POST /api/v1/billing/wallets/" + currency + "/topups"
	replayed, err := a.claimIdempotency(ctx, tx, c, p, operation, key, hash)
	if err != nil {
		databaseError(c, err)
		return
	}
	if replayed {
		return
	}

	// 钱包必须已存在（币种由部署期初始化；不隐式创建避免错配币种）。
	var balanceBefore int64
	err = row(ctx, tx, query.Select("balance_minor").
		From("kvmcloud_core.tenant_wallets").
		Where(sq.Eq{"tenant_id": p.TenantID.String(), "currency": currency}).Suffix("FOR UPDATE"),
		&balanceBefore)
	if errors.Is(err, sql.ErrNoRows) {
		fail(c, http.StatusNotFound, "wallet_not_found")
		return
	}
	if err != nil {
		databaseError(c, err)
		return
	}

	ledgerID := uuid.New()
	if _, err = exec(ctx, tx, query.Update("kvmcloud_core.tenant_wallets").
		Set("balance_minor", sq.Expr("balance_minor + ?", req.AmountMinor)).
		Set("version", sq.Expr("version + 1")).
		Where(sq.Eq{"tenant_id": p.TenantID.String(), "currency": currency})); err != nil {
		databaseError(c, err)
		return
	}
	if _, err = exec(ctx, tx, query.Insert("kvmcloud_core.billing_ledger").
		Columns("id", "tenant_id", "currency", "amount_minor", "kind", "external_ref").
		Values(ledgerID.String(), p.TenantID.String(), currency, req.AmountMinor, "topup",
			strings.TrimSpace(req.ExternalRef))); err != nil {
		databaseError(c, err)
		return
	}
	if err = audit(ctx, tx, c, p, p.TenantID.String(), "billing.topup", "wallet", ledgerID); err != nil {
		databaseError(c, err)
		return
	}
	response, err := a.cacheIdempotentResponse(ctx, tx, p, operation, key,
		"/api/v1/billing/ledger?order_id=", http.StatusCreated,
		gin.H{"ledger_id": ledgerID, "currency": currency,
			"amount_minor": req.AmountMinor, "balance_after": balanceBefore + req.AmountMinor})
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
