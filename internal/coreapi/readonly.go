package coreapi

// 控制台只读查询端点：列表/详情数据面。
// 全部沿用统一模式：principal scope 校验 → beginTenant（RLS + 超时）→ squirrel
// 参数化查询 → 提交 → JSON {items}；不触发任何底层操作，绝不写 Redis 之外的缓存。

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

const readLimit = 200

// ListVMs GET /api/v1/vms?state=&limit=：新架构（kvmcloud_core）VM 列表（含主 NIC 私网 IP）。
func (a *API) ListVMs(c *gin.Context) {
	p, ok := principal(c, "vms:read", true)
	if !ok {
		return
	}
	b := query.Select("v.id", "v.name", "v.state", "v.vcpus", "v.memory_mib", "v.root_disk_gib",
		"v.node_id", "v.image_source_name", "v.created_at", "n.private_ipv4::text AS private_ipv4").
		From("kvmcloud_core.vms v").
		LeftJoin("kvmcloud_core.vm_nics n ON n.vm_id = v.id AND n.primary_nic").
		Where(sq.Eq{"v.tenant_id": p.TenantID.String()}).
		Where(sq.NotEq{"v.state": "deleted"}).
		OrderBy("v.created_at DESC, v.id DESC").Limit(readLimit)
	if s := c.Query("state"); s != "" {
		b = b.Where(sq.Eq{"v.state": s})
	}
	rowsJSONList(c, a, p, b, []string{"id", "name", "state", "vcpus", "memory_mib",
		"root_disk_gib", "node_id", "image_source_name", "created_at", "private_ipv4"})
}

// ListVMAddresses GET /api/v1/vms/{id}/addresses：开通后 IP 视图。
// private = 主/副 NIC 的私网地址（声明式 IPAM 分配）；
// public = 经公网 IP + 端口转发的可达视角（NAT 模块数据聚合）。
func (a *API) ListVMAddresses(c *gin.Context) {
	p, ok := principal(c, "vms:read", true)
	if !ok {
		return
	}
	vmID, ok := parseUUIDParam(c, "id")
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
	nicSQL, nicArgs, err := query.Select("n.id", "n.mac::text", "n.private_ipv4::text").
		From("kvmcloud_core.vm_nics n").
		Where(sq.Eq{"n.vm_id": vmID, "n.tenant_id": p.TenantID.String()}).
		OrderBy("n.primary_nic DESC", "n.id").ToSql()
	if err != nil {
		databaseError(c, err)
		return
	}
	nicRows, err := tx.QueryContext(ctx, nicSQL, nicArgs...)
	if err != nil {
		databaseError(c, err)
		return
	}
	defer nicRows.Close()
	type nicAddress struct {
		NICID       string `json:"nic_id"`
		MAC         string `json:"mac"`
		PrivateIPv4 string `json:"private_ipv4,omitempty"`
	}
	private := []nicAddress{}
	for nicRows.Next() {
		var n nicAddress
		var ipv4 sql.NullString
		if err = nicRows.Scan(&n.NICID, &n.MAC, &ipv4); err != nil {
			databaseError(c, err)
			return
		}
		n.PrivateIPv4 = ipv4.String
		private = append(private, n)
	}
	if err = nicRows.Err(); err != nil {
		databaseError(c, err)
		return
	}
	pubSQL, pubArgs, err := query.Select("p.address::text", "pf.protocol",
		"pf.external_port", "pf.internal_port", "pf.state").
		From("kvmcloud_core.port_forwardings pf").
		Join("kvmcloud_core.public_ips p ON p.id = pf.public_ip_id").
		Join("kvmcloud_core.vm_nics n ON n.id = pf.nic_id").
		Where(sq.Eq{"n.vm_id": vmID, "pf.tenant_id": p.TenantID.String()}).
		Where(sq.NotEq{"pf.state": "deleted"}).
		OrderBy("p.address", "pf.external_port").ToSql()
	if err != nil {
		databaseError(c, err)
		return
	}
	pubRows, err := tx.QueryContext(ctx, pubSQL, pubArgs...)
	if err != nil {
		databaseError(c, err)
		return
	}
	defer pubRows.Close()
	public := []map[string]any{}
	for pubRows.Next() {
		var address, protocol, state string
		var external, internal int
		if err = pubRows.Scan(&address, &protocol, &external, &internal, &state); err != nil {
			databaseError(c, err)
			return
		}
		public = append(public, map[string]any{"address": address, "protocol": protocol,
			"external_port": external, "internal_port": internal, "state": state})
	}
	if err = pubRows.Err(); err != nil {
		databaseError(c, err)
		return
	}
	if err = tx.Commit(); err != nil {
		databaseError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"vm_id": vmID, "private": private, "public": public})
}

// ListVMPortForwardings GET /api/v1/vms/{id}/port-forwardings
func (a *API) ListVMPortForwardings(c *gin.Context) {
	p, ok := principal(c, "vms:read", true)
	if !ok {
		return
	}
	vmID, ok := parseUUIDParam(c, "id")
	if !ok {
		return
	}
	b := query.Select("pf.id", "pf.protocol", "pf.external_port", "pf.internal_port",
		"pf.state", "p.address::text AS public_address").
		From("kvmcloud_core.port_forwardings pf").
		LeftJoin("kvmcloud_core.public_ips p ON p.id = pf.public_ip_id").
		Where(sq.Eq{"pf.tenant_id": p.TenantID.String()}).
		Where("pf.nic_id IN (SELECT n.id FROM kvmcloud_core.vm_nics n WHERE n.vm_id = ?)", vmID).
		Where(sq.NotEq{"pf.state": "deleted"}).
		OrderBy("pf.external_port").Limit(readLimit)
	rowsJSONList(c, a, p, b, []string{"id", "protocol", "external_port", "internal_port",
		"state", "public_address"})
}

// ListVMSecurityGroups GET /api/v1/vms/{id}/security-groups：当前绑定组。
func (a *API) ListVMSecurityGroups(c *gin.Context) {
	p, ok := principal(c, "vms:read", true)
	if !ok {
		return
	}
	vmID, ok := parseUUIDParam(c, "id")
	if !ok {
		return
	}
	b := query.Select("g.id", "g.name").
		From("kvmcloud_core.vm_security_groups vsg").
		Join("kvmcloud_core.security_groups g ON g.id = vsg.group_id").
		Where(sq.Eq{"vsg.tenant_id": p.TenantID.String(), "vsg.vm_id": vmID}).
		OrderBy("g.name")
	rowsJSONList(c, a, p, b, []string{"id", "name"})
}

// ListSecurityGroups GET /api/v1/security-groups：组列表 + 各组规则（≤400 条封顶）。
func (a *API) ListSecurityGroups(c *gin.Context) {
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
	groupsSQL, groupsArgs, err := query.Select("g.id", "g.name", "g.version",
		"(SELECT count(*) FROM kvmcloud_core.security_group_rules r WHERE r.group_id = g.id) AS rules").
		From("kvmcloud_core.security_groups g").
		Where(sq.Eq{"g.tenant_id": p.TenantID.String()}).
		OrderBy("g.name").Limit(readLimit).ToSql()
	if err != nil {
		databaseError(c, err)
		return
	}
	groupRows, err := tx.QueryContext(ctx, groupsSQL, groupsArgs...)
	if err != nil {
		databaseError(c, err)
		return
	}
	defer groupRows.Close()
	type groupView struct {
		ID    string `json:"id"`
		Name  string `json:"name"`
		Rules int    `json:"rules"`
	}
	groups := []groupView{}
	ids := make([]string, 0, 16)
	for groupRows.Next() {
		var g groupView
		if err = groupRows.Scan(&g.ID, &g.Name, &g.Rules); err != nil {
			databaseError(c, err)
			return
		}
		groups = append(groups, g)
		ids = append(ids, g.ID)
	}
	if err = groupRows.Err(); err != nil {
		databaseError(c, err)
		return
	}
	rules := []map[string]any{}
	if len(ids) > 0 {
	rulesSQL, rulesArgs, err := query.Select("r.group_id", "r.direction",
		"r.ethertype", "r.protocol", "r.remote_cidr::text", "r.port_from", "r.port_to").
		From("kvmcloud_core.security_group_rules r").
		Where(sq.Eq{"r.tenant_id": p.TenantID.String()}).
		Where(sq.Eq{"r.group_id": ids}).
		OrderBy("r.group_id", "r.id").Limit(400).ToSql()
	if err != nil {
		databaseError(c, err)
		return
	}
	ruleRows, err := tx.QueryContext(ctx, rulesSQL, rulesArgs...)
		if err != nil {
			databaseError(c, err)
			return
		}
		defer ruleRows.Close()
		for ruleRows.Next() {
			item := map[string]any{}
			var groupID, direction, protocol, cidr string
			var ethertype int
			var from, to sql.NullInt64
			if err = ruleRows.Scan(&groupID, &direction, &ethertype, &protocol, &cidr, &from, &to); err != nil {
				databaseError(c, err)
				return
			}
			item = map[string]any{"group_id": groupID, "direction": direction,
				"ethertype": ethertype, "protocol": protocol, "remote_cidr": cidr}
			if from.Valid {
				item["port_from"] = from.Int64
			}
			if to.Valid {
				item["port_to"] = to.Int64
			}
			rules = append(rules, item)
		}
		if err = ruleRows.Err(); err != nil {
			databaseError(c, err)
			return
		}
	}
	if err = tx.Commit(); err != nil {
		databaseError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"groups": groups, "rules": rules})
}

// ListVolumes GET /api/v1/volumes?state=
func (a *API) ListVolumes(c *gin.Context) {
	p, ok := principal(c, "volumes:read", true)
	if !ok {
		return
	}
	b := query.Select("id", "name", "backend", "role", "size_gib", "state",
		"node_id", "vm_id", "created_at").
		From("kvmcloud_core.volumes").
		Where(sq.Eq{"tenant_id": p.TenantID.String()}).
		Where(sq.NotEq{"state": "deleted"}).
		OrderBy("created_at DESC, id DESC").Limit(readLimit)
	if s := c.Query("state"); s != "" {
		b = b.Where(sq.Eq{"state": s})
	}
	rowsJSONList(c, a, p, b, []string{"id", "name", "backend", "role", "size_gib",
		"state", "node_id", "vm_id", "created_at"})
}

// ListVolumeSnapshots GET /api/v1/volumes/{id}/snapshots
func (a *API) ListVolumeSnapshots(c *gin.Context) {
	p, ok := principal(c, "volumes:read", true)
	if !ok {
		return
	}
	volumeID, ok := parseUUIDParam(c, "id")
	if !ok {
		return
	}
	b := query.Select("id", "name", "consistency", "state", "retained_bytes::text", "created_at").
		From("kvmcloud_core.volume_snapshots").
		Where(sq.Eq{"tenant_id": p.TenantID.String(), "volume_id": volumeID}).
		Where(sq.NotEq{"state": "deleted"}).
		OrderBy("created_at DESC, id DESC").Limit(readLimit)
	rowsJSONList(c, a, p, b, []string{"id", "name", "consistency", "state",
		"retained_bytes", "created_at"})
}

// GetTrafficPackages GET /api/v1/tenants/{id}/traffic-packages：钱包余额 + 活跃包裹。
func (a *API) GetTrafficPackages(c *gin.Context) {
	p, ok := principal(c, "billing:read", true)
	if !ok {
		return
	}
	tenantID, err := uuid.Parse(c.Param("id"))
	if err != nil || tenantID == uuid.Nil || tenantID != p.TenantID {
		fail(c, http.StatusNotFound, "tenant_not_found")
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
	wallets := []map[string]any{}
	walletsSQL, walletsArgs, err := query.Select("currency", "balance_minor::text").
		From("kvmcloud_core.tenant_wallets").
		Where(sq.Eq{"tenant_id": p.TenantID.String()}).ToSql()
	if err != nil {
		databaseError(c, err)
		return
	}
	walletRows, err := tx.QueryContext(ctx, walletsSQL, walletsArgs...)
	if err != nil {
		databaseError(c, err)
		return
	}
	defer walletRows.Close()
	for walletRows.Next() {
		var currency, balance string
		if err = walletRows.Scan(&currency, &balance); err != nil {
			databaseError(c, err)
			return
		}
		wallets = append(wallets, map[string]any{"currency": currency, "balance_minor": balance})
	}
	if err = walletRows.Err(); err != nil {
		databaseError(c, err)
		return
	}
	pkgSQL, pkgArgs, err := query.Select("id", "total_bytes::text",
		"remaining_bytes::text", "purchased_at", "expires_at").
		From("kvmcloud_core.traffic_packages").
		Where(sq.Eq{"tenant_id": p.TenantID.String()}).
		Where("expires_at > now() AND remaining_bytes > 0").
		OrderBy("purchased_at").Limit(readLimit).ToSql() // FIFO 抵扣序
	if err != nil {
		databaseError(c, err)
		return
	}
	pkgRows, err := tx.QueryContext(ctx, pkgSQL, pkgArgs...)
	if err != nil {
		databaseError(c, err)
		return
	}
	defer pkgRows.Close()
	packages := []map[string]any{}
	for pkgRows.Next() {
		var id, total, remaining string
		var purchased, expires time.Time
		if err = pkgRows.Scan(&id, &total, &remaining, &purchased, &expires); err != nil {
			databaseError(c, err)
			return
		}
		packages = append(packages, map[string]any{"id": id, "total_bytes": total,
			"remaining_bytes": remaining, "purchased_at": purchased, "expires_at": expires})
	}
	if err = pkgRows.Err(); err != nil {
		databaseError(c, err)
		return
	}
	if err = tx.Commit(); err != nil {
		databaseError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"wallets": wallets, "packages": packages})
}

// ListTrafficProducts GET /api/v1/traffic-products：在售商品（购买表单数据源）。
func (a *API) ListTrafficProducts(c *gin.Context) {
	p, ok := principal(c, "billing:read", true)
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
	productsSQL, productsArgs, err := query.Select("id", "name", "bytes::text",
		"price_minor", "currency", "validity_seconds").
		From("kvmcloud_core.traffic_products").
		Where(sq.Eq{"active": true}).OrderBy("price_minor").Limit(100).ToSql()
	if err != nil {
		databaseError(c, err)
		return
	}
	rows, err := tx.QueryContext(ctx, productsSQL, productsArgs...)
	if err != nil {
		databaseError(c, err)
		return
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var id, name, total string
		var price int64
		var currency string
		var validity int64
		if err = rows.Scan(&id, &name, &total, &price, &currency, &validity); err != nil {
			databaseError(c, err)
			return
		}
		items = append(items, map[string]any{"id": id, "name": name, "bytes": total,
			"price_minor": price, "currency": currency, "validity_seconds": validity})
	}
	if err = rows.Err(); err != nil {
		databaseError(c, err)
		return
	}
	if err = tx.Commit(); err != nil {
		databaseError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items})
}

// ListTasks GET /api/v1/tasks?kind=&state=：最近任务（控制台任务中心/行内轮询）。
func (a *API) ListTasks(c *gin.Context) {
	p, ok := principal(c, "", true)
	if !ok {
		return
	}
	b := query.Select("id", "kind", "state", "progress", "error_code",
		"vm_id", "volume_id", "created_at", "updated_at").
		From("kvmcloud_core.tasks").
		Where(sq.Eq{"tenant_id": p.TenantID.String()}).
		OrderBy("created_at DESC, id DESC").Limit(readLimit)
	if k := c.Query("kind"); k != "" {
		b = b.Where(sq.Eq{"kind": k})
	}
	if s := c.Query("state"); s != "" {
		b = b.Where(sq.Eq{"state": s})
	}
	rowsJSONList(c, a, p, b, []string{"id", "kind", "state", "progress", "error_code",
		"vm_id", "volume_id", "created_at", "updated_at"})
}

// ---------------- 通用扫描辅助 -------------------------------------------------

// parseUUIDParam 解析路径 UUID 参数，失败直接 400。
func parseUUIDParam(c *gin.Context, name string) (uuid.UUID, bool) {
	id, err := uuid.Parse(c.Param(name))
	if err != nil || id == uuid.Nil {
		fail(c, http.StatusBadRequest, "invalid_"+name+"_id")
		return uuid.Nil, false
	}
	return id, true
}

// rowsJSONList 执行 SELECT（每列需 json.RawMessage 化的列表扫描样板）。
func rowsJSONList(c *gin.Context, a *API, p Principal, b sq.SelectBuilder, cols []string) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 3*time.Second)
	defer cancel()
	tx, err := beginTenant(ctx, a.DB, p.TenantID)
	if err != nil {
		databaseError(c, err)
		return
	}
	defer tx.Rollback()
	sqlText, args, err := b.ToSql()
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
	values := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range values {
		ptrs[i] = &values[i]
	}
	items := []map[string]any{}
	for rows.Next() {
		if err = rows.Scan(ptrs...); err != nil {
			databaseError(c, err)
			return
		}
		item := make(map[string]any, len(cols))
		for i, col := range cols {
			item[col] = normalizeCell(values[i])
		}
		items = append(items, item)
	}
	if err = rows.Err(); err != nil {
		databaseError(c, err)
		return
	}
	if err = tx.Commit(); err != nil {
		databaseError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "request_id": c.GetString(requestIDKey)})
}

// normalizeCell 驱动返回值 → JSON 友好类型（time/[]byte/nil 处理）。
func normalizeCell(v any) any {
	switch t := v.(type) {
	case nil:
		return nil
	case time.Time:
		return t
	case []byte:
		s := string(t)
		if isJSON(s) {
			return json.RawMessage(s)
		}
		return s
	default:
		return v
	}
}

func isJSON(s string) bool {
	if s == "" || (s[0] != '{' && s[0] != '[') {
		return false
	}
	return json.Valid([]byte(s))
}
