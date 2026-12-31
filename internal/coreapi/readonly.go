package coreapi

// 控制台只读查询端点：列表/详情数据面。
// 全部沿用统一模式：principal scope 校验 → beginTenant（RLS + 超时）→ squirrel
// 参数化查询 → 提交 → JSON {items}；不触发任何底层操作，绝不写 Redis 之外的缓存。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

const readLimit = 200

// vmCapabilities 状态驱动的客户区能力位（模块按此隐藏开关机/重置密码/重装等按钮）。
// power/reset_password/reinstall 由 core API 契约提供（电源为类型化枚举指令；
// 初始凭据仍禁止经创建请求传递，重置密码走独立端点一次性交付）。
func vmCapabilities(state string, purgeAfter, now time.Time) gin.H {
	return gin.H{
		"power":          state == "running" || state == "stopped",
		"reset_password": state == "running",
		"reinstall":      state == "stopped",
		"resize":         state == "running" || state == "stopped",
		"migrate":        state == "running" || state == "stopped",
		"bandwidth":      vmStateMutable(state),
		"delete":         vmStateMutable(state),
		"restore":        canRestoreVM(state, purgeAfter, now),
	}
}

// ListVMs GET /api/v1/vms?state=&ids=&limit=：新架构 VM 列表（主 NIC 私网 IP + capabilities）。
// ids 精确批查（≤100）供集成方按已知 ID 同步，绕开默认 200 条最近列表窗口。
func (a *API) ListVMs(c *gin.Context) {
	p, ok := principal(c, "vms:read", true)
	if !ok {
		return
	}
	limit := readLimit
	if raw := c.Query("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 500 {
			fail(c, http.StatusBadRequest, "invalid_limit")
			return
		}
		limit = n
	}
	// v0.9.0：补 mac / deleted_at / node_id 过滤 / 时间范围 / 游标，
	// 供详情页展示与外部系统增量同步（财务/资产对账需要按时间窗口拉取）。
	b := query.Select("v.id", "v.name", "v.state", "v.vcpus", "v.memory_mib", "v.root_disk_gib",
		"v.node_id", "v.image_source_name", "v.created_at", "v.deleted_at", "v.purge_after",
		"host(n.private_ipv4) AS private_ipv4", "n.mac::text AS mac").
		From("kvmcloud_core.vms v").
		LeftJoin("kvmcloud_core.vm_nics n ON n.vm_id = v.id AND n.primary_nic").
		Where(sq.Eq{"v.tenant_id": p.TenantID.String()}).
		OrderBy("v.created_at DESC, v.id DESC").Limit(uint64(limit))
	if s := c.Query("state"); s != "" {
		b = b.Where(sq.Eq{"v.state": s})
	} else {
		b = b.Where(sq.NotEq{"v.state": []string{"deleted", "recycled"}})
	}
	// 按节点过滤（仪表盘地图点击节点后拉取该节点的 VM）。
	if nodeParam := c.Query("node_id"); nodeParam != "" {
		u, err := uuid.Parse(strings.TrimSpace(nodeParam))
		if err != nil || u == uuid.Nil {
			fail(c, http.StatusBadRequest, "invalid_node_id")
			return
		}
		b = b.Where(sq.Eq{"v.node_id": u.String()})
	}
	// 时间窗口（增量同步）：created_after / created_before（RFC3339）。
	for _, spec := range []struct{ param, op string }{
		{"created_after", ">"}, {"created_before", "<"},
	} {
		raw := c.Query(spec.param)
		if raw == "" {
			continue
		}
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			failWithDetails(c, http.StatusUnprocessableEntity, "invalid_time_window",
				gin.H{"field": spec.param, "reason": "must_be_rfc3339"})
			return
		}
		b = b.Where("v.created_at "+spec.op+" ?", t.UTC())
	}
	if idsParam := c.Query("ids"); idsParam != "" {
		parts := strings.Split(idsParam, ",")
		if len(parts) > 100 {
			fail(c, http.StatusUnprocessableEntity, "too_many_ids")
			return
		}
		ids := make([]string, 0, len(parts))
		for _, s := range parts {
			u, err := uuid.Parse(strings.TrimSpace(s))
			if err != nil || u == uuid.Nil {
				fail(c, http.StatusBadRequest, "invalid_ids")
				return
			}
			ids = append(ids, u.String())
		}
		b = b.Where(sq.Eq{"v.id": ids})
	}
	now := a.Now()
	rowsJSONList(c, a, p, b, []string{"id", "name", "state", "vcpus", "memory_mib",
		"root_disk_gib", "node_id", "image_source_name", "created_at", "deleted_at", "purge_after",
		"private_ipv4", "mac"},
		func(item map[string]any) {
			if s, ok := item["state"].(string); ok {
				purgeAfter, _ := item["purge_after"].(time.Time)
				item["capabilities"] = vmCapabilities(s, purgeAfter, now)
			}
		})
}

// GetVM GET /api/v1/vms/{id}：单实例详情（集成方状态同步不再受列表窗口限制）。
func (a *API) GetVM(c *gin.Context) {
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
	var id, name, state, nodeID, createdAt string
	var vcpus, memoryMib, rootDiskGib int64
	var imageSourceName, preState, imageID sql.NullString
	var deletedAt, purgeAfter sql.NullTime
	var desiredVersion, observedVersion int64
	err = row(ctx, tx, query.Select("id", "name", "state", "vcpus", "memory_mib",
		"root_disk_gib", "node_id", "image_source_name", "image_id", "pre_delete_state",
		"deleted_at", "purge_after", "created_at", "desired_version", "observed_version").
		From("kvmcloud_core.vms").
		Where(sq.Eq{"id": vmID.String(), "tenant_id": p.TenantID.String()}),
		&id, &name, &state, &vcpus, &memoryMib, &rootDiskGib, &nodeID, &imageSourceName,
		&imageID, &preState, &deletedAt, &purgeAfter, &createdAt, &desiredVersion, &observedVersion)
	if errors.Is(err, sql.ErrNoRows) {
		fail(c, http.StatusNotFound, "vm_not_found")
		return
	}
	if err != nil {
		databaseError(c, err)
		return
	}
	var mac, privateIPv4 sql.NullString
	err = row(ctx, tx, query.Select("mac::text", "host(private_ipv4)").
		From("kvmcloud_core.vm_nics").
		Where(sq.Eq{"vm_id": vmID.String()}).OrderBy("primary_nic DESC").Limit(1), &mac, &privateIPv4)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		databaseError(c, err)
		return
	}
	var activeTask sql.NullString
	err = row(ctx, tx, query.Select("id").From("kvmcloud_core.tasks").
		Where(sq.Eq{"vm_id": vmID}).
		Where("state IN ('pending','running','unknown')").Limit(1), &activeTask)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		databaseError(c, err)
		return
	}
	if err = tx.Commit(); err != nil {
		databaseError(c, err)
		return
	}
	item := gin.H{
		"id": id, "name": name, "state": state,
		"vcpus": vcpus, "memory_mib": memoryMib, "root_disk_gib": rootDiskGib,
		"node_id": nodeID, "image_source_name": imageSourceName.String,
		"image_id": imageID.String, "created_at": createdAt,
		"private_ipv4": privateIPv4.String, "mac": mac.String,
		"desired_version": desiredVersion, "observed_version": observedVersion,
		"capabilities":   vmCapabilities(state, purgeAfter.Time, a.Now()),
		"active_task_id": activeTask.String, // nullable
	}
	if deletedAt.Valid {
		item["deleted_at"] = deletedAt.Time
	}
	if purgeAfter.Valid {
		item["purge_after"] = purgeAfter.Time // 回收站剩余保留期（控制台/集成方展示）
		item["restore_target"] = restoreTarget(preState.String)
	}
	c.JSON(http.StatusOK, item)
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
	nicSQL, nicArgs, err := query.Select("n.id", "n.mac::text", "host(n.private_ipv4)").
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
	pubSQL, pubArgs, err := query.Select("host(p.address) AS public_address", "pf.protocol",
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
		"pf.state", "host(p.address) AS public_address").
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
		ID      string `json:"id"`
		Name    string `json:"name"`
		Version int    `json:"version"`
		Rules   int    `json:"rules"`
	}
	groups := []groupView{}
	ids := make([]string, 0, 16)
	for groupRows.Next() {
		var g groupView
		// 查询选了 4 列（id/name/version/rules），这里必须 4 个目标。
		if err = groupRows.Scan(&g.ID, &g.Name, &g.Version, &g.Rules); err != nil {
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
	// 按实例对账：集成方查询"这台机发生过什么"。
	if vmParam := c.Query("vm_id"); vmParam != "" {
		vmID, err := uuid.Parse(vmParam)
		if err != nil || vmID == uuid.Nil {
			fail(c, http.StatusBadRequest, "invalid_vm_id")
			return
		}
		b = b.Where(sq.Eq{"vm_id": vmID.String()})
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

// rowsJSONList 执行 SELECT 的列表扫描样板；enrich 可选地按行加工（如 capabilities）。
func rowsJSONList(c *gin.Context, a *API, p Principal, b sq.SelectBuilder, cols []string,
	enrich ...func(map[string]any)) {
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
	// 数组列标记：pgx 把 text[] 扫进 *any 时给的是 Postgres 数组字面量字符串
	// （如 "{vms:read,volumes:read}"），不是 []string → 前端拿到字符串后调
	// .join() 会 TypeError，整个页面白屏（v0.9.6 修的对接密钥黑屏）。
	// ColumnTypes 的 DatabaseTypeName 对数组返回前导下划线（_TEXT/_UUID…）。
	isArray := make([]bool, len(cols))
	for i, ct := range mustColumnTypes(rows) {
		if i < len(isArray) && strings.HasPrefix(ct, "_") {
			isArray[i] = true
		}
	}
	items := []map[string]any{}
	for rows.Next() {
		if err = rows.Scan(ptrs...); err != nil {
			databaseError(c, err)
			return
		}
		item := make(map[string]any, len(cols))
		for i, col := range cols {
			item[col] = normalizeCellWithType(values[i], isArray[i])
		}
		for _, fn := range enrich {
			fn(item)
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

// mustColumnTypes 取列数据库类型名；驱动不提供时返回 nil（调用方按非数组处理）。
func mustColumnTypes(rows *sql.Rows) []string {
	cts, err := rows.ColumnTypes()
	if err != nil {
		return nil
	}
	out := make([]string, len(cts))
	for i, ct := range cts {
		out[i] = ct.DatabaseTypeName()
	}
	return out
}

// normalizeCellWithType 在 normalizeCell 基础上处理数组列。
// pgx 对 text[] 的 *any 扫描给出 Postgres 数组字面量字符串，这里解析成 []string，
// 保证 JSON 里是数组。解析失败时回退原值（不让展示层因格式异常整页崩）。
func normalizeCellWithType(v any, isArray bool) any {
	if !isArray || v == nil {
		return normalizeCell(v)
	}
	var s string
	switch t := v.(type) {
	case string:
		s = t
	case []byte:
		s = string(t)
	default:
		return normalizeCell(v) // 驱动已给出切片（如 []string）
	}
	elems, ok := parsePGArray(s)
	if !ok {
		return s
	}
	return elems
}

// parsePGArray 解析 Postgres 一维数组字面量 `{a,b,"c,d"}`。
// 支持双引号内的逗号/转义（"" 表示字面量双引号）；NULL 元素按空串处理。
func parsePGArray(s string) ([]string, bool) {
	if len(s) < 2 || s[0] != '{' || s[len(s)-1] != '}' {
		return nil, false
	}
	body := s[1 : len(s)-1]
	if body == "" {
		return []string{}, true
	}
	var (
		out    []string
		cur    strings.Builder
		inQuot bool
		esc    bool // 上一个字符是 \（反斜杠转义）
	)
	flush := func() {
		out = append(out, cur.String())
		cur.Reset()
	}
	for i := 0; i < len(body); i++ {
		c := body[i]
		if esc {
			cur.WriteByte(c)
			esc = false
			continue
		}
		switch {
		case c == '\\' && !inQuot:
			esc = true
		case c == '"':
			if inQuot && i+1 < len(body) && body[i+1] == '"' {
				cur.WriteByte('"') // "" → 字面量双引号
				i++
			} else {
				inQuot = !inQuot
			}
		case c == ',' && !inQuot:
			flush()
		default:
			cur.WriteByte(c)
		}
	}
	if inQuot || esc {
		return nil, false // 引号/转义未闭合 → 不是合法数组字面量
	}
	flush()
	return out, true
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
