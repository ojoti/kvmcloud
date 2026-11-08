package coreapi

// 节点网络模式配置（v0.8.0）：每节点一份 NAT/桥接配置。
//
// 模型（008 迁移）：
//   - nodes.network_mode  'nat' | 'bridge'
//   - nodes.public_ip     该节点承载的公网 IPv4（NAT 出口 / DNAT 目标），可空
//   - nodes.wan_iface     主机承载公网地址的网卡名（Agent 侧 masquerade 出接口）
//
// 保存设置时同步登记 public_ips（网关节点 = 本节点，租户 = 平台租户），
// 端口转发页即可直接选用；登记走 UPSERT（address 全局唯一，同 IP 重复保存幂等）。
//
// 安全：public_ip 经 netip.ParseAddr + Is4 校验；wan_iface 与 Agent 侧
// ValidateIface 同形（[a-z0-9][a-z0-9._-]{0,14}），避免用户输入进入 nft 规则。

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/netip"
	"regexp"
	"strings"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/kvm-cloud/platform/internal/coredb"
)

// nodeIfaceRe 与 internal/agentlib 的 ifaceRe 同形（该包不导出正则，此处复刻；
// 两处任一变更需同步——nft 渲染前的最终校验在 Agent 侧）。
var nodeIfaceRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,14}$`)

// nodeNetworkRequest PUT /api/v1/nodes/{id}/network 请求体。
type nodeNetworkRequest struct {
	Mode         string `json:"mode"`        // nat | bridge
	PublicIP     string `json:"public_ip"`   // 可空（桥接或纯内网）
	WANIFace     string `json:"wan_iface"`   // 可空（bridge 模式不用）
	PublicIPNote string `json:"description"` // 可选备注，写入 public_ips.description
}

// valid 校验并规范化；返回错误信息字段级（供 422 details）。
func (r *nodeNetworkRequest) valid() (field, reason string, ok bool) {
	r.Mode = strings.ToLower(strings.TrimSpace(r.Mode))
	if r.Mode != "nat" && r.Mode != "bridge" {
		return "mode", "must_be_nat_or_bridge", false
	}
	r.PublicIP = strings.TrimSpace(r.PublicIP)
	if r.PublicIP != "" {
		addr, err := netip.ParseAddr(r.PublicIP)
		if err != nil || !addr.Is4() || addr.Zone() != "" || addr.IsLoopback() ||
			addr.IsPrivate() || addr.IsUnspecified() || addr.IsMulticast() {
			return "public_ip", "must_be_public_ipv4", false
		}
		r.PublicIP = addr.String()
		// NAT 模式必须有公网 IP + WAN 网卡；桥接模式 IP 可选（VM 直持地址场景）。
		if r.Mode == "nat" {
			r.WANIFace = strings.ToLower(strings.TrimSpace(r.WANIFace))
			if !nodeIfaceRe.MatchString(r.WANIFace) {
				return "wan_iface", "must_match_[a-z0-9][a-z0-9._-]{0,14}", false
			}
		}
	}
	if len(r.PublicIPNote) > 512 {
		return "description", "max_512_chars", false
	}
	return "", "", true
}

// GetNodeNetwork GET /api/v1/nodes/{id}/network — 该节点网络配置 + 已登记公网 IP。
func (a *API) GetNodeNetwork(c *gin.Context) {
	p, ok := principal(c, "nodes:read", true)
	if !ok {
		return
	}
	nodeID, ok := parseUUIDParam(c, "id")
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 3*time.Second)
	defer cancel()
	var (
		hostname, mode, wanIface string
		publicIP                 sql.NullString
	)
	err := a.DB.QueryRowContext(ctx,
		"SELECT hostname, network_mode, COALESCE(public_ip::text, ''), wan_iface "+
			"FROM kvmcloud_core.nodes WHERE id = $1", nodeID.String()).
		Scan(&hostname, &mode, &publicIP, &wanIface)
	if errors.Is(err, sql.ErrNoRows) {
		fail(c, http.StatusNotFound, "node_not_found")
		return
	}
	if err != nil {
		databaseError(c, err)
		return
	}
	// 该节点已登记的公网 IP（端口转发页数据源）。
	// host() 去掉 inet 掩码，否则界面显示成 1.2.3.4/32。
	rows, err := a.DB.QueryContext(ctx,
		"SELECT id, host(address), state, COALESCE(description,'') FROM kvmcloud_core.public_ips "+
			"WHERE gateway_node_id = $1 AND tenant_id = $2 ORDER BY address",
		nodeID.String(), p.TenantID.String())
	if err != nil {
		databaseError(c, err)
		return
	}
	defer rows.Close()
	ips := []gin.H{}
	for rows.Next() {
		var id, addr, state, desc string
		if err = rows.Scan(&id, &addr, &state, &desc); err != nil {
			databaseError(c, err)
			return
		}
		ips = append(ips, gin.H{"id": id, "address": addr, "state": state, "description": desc})
	}
	c.JSON(http.StatusOK, gin.H{
		"node_id": nodeID, "hostname": hostname, "mode": mode,
		"public_ip": publicIP.String, "wan_iface": wanIface, "public_ips": ips,
	})
}

// PutNodeNetwork PUT /api/v1/nodes/{id}/network — 保存配置并登记公网 IP。
func (a *API) PutNodeNetwork(c *gin.Context) {
	p, ok := principal(c, "settings:write", true)
	if !ok {
		return
	}
	nodeID, ok := parseUUIDParam(c, "id")
	if !ok {
		return
	}
	var req nodeNetworkRequest
	if !strictJSON(c, &req) {
		return
	}
	if field, reason, valid := req.valid(); !valid {
		failWithDetails(c, http.StatusUnprocessableEntity, "invalid_network_config",
			gin.H{"field": field, "reason": reason})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()
	tx, err := a.DB.BeginTx(ctx, &sql.TxOptions{})
	if err != nil {
		databaseError(c, err)
		return
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx,
		"SELECT set_config('app.tenant_id', $1, true)", coredb.PlatformTenantID); err != nil {
		return
	}

	// 节点存在性（平台级表）。
	var exists bool
	if err = tx.QueryRowContext(ctx,
		"SELECT EXISTS (SELECT 1 FROM kvmcloud_core.nodes WHERE id = $1)", nodeID.String()).Scan(&exists); err != nil {
		databaseError(c, err)
		return
	}
	if !exists {
		fail(c, http.StatusNotFound, "node_not_found")
		return
	}

	var publicIPArg any
	if req.PublicIP != "" {
		publicIPArg = req.PublicIP
	}
	if _, err = tx.ExecContext(ctx,
		"UPDATE kvmcloud_core.nodes SET network_mode = $1, public_ip = $2, wan_iface = $3 WHERE id = $4",
		req.Mode, publicIPArg, req.WANIFace, nodeID.String()); err != nil {
		databaseError(c, err)
		return
	}

	// 公网 IP 登记（NAT 模式且填了地址）：address 全局唯一 → UPSERT。
	var ipID uuid.UUID
	if req.PublicIP != "" {
		ipID = uuid.New()
		if _, err = tx.ExecContext(ctx,
			"INSERT INTO kvmcloud_core.public_ips (id, tenant_id, gateway_node_id, address, state, description) "+
				"VALUES ($1, $2, $3, $4, 'active', $5) "+
				"ON CONFLICT (address) DO UPDATE SET state = 'active', "+
				"gateway_node_id = EXCLUDED.gateway_node_id, description = EXCLUDED.description",
			ipID.String(), coredb.PlatformTenantID, nodeID.String(), req.PublicIP,
			req.PublicIPNote); err != nil {
			databaseError(c, err)
			return
		}
		if err = tx.QueryRowContext(ctx,
			"SELECT id::text FROM kvmcloud_core.public_ips WHERE address = $1", req.PublicIP).
			Scan(&ipID); err != nil {
			databaseError(c, err)
			return
		}
	}
	if _, err = tx.ExecContext(ctx,
		"INSERT INTO kvmcloud_core.audit_logs (id, tenant_id, actor_id, request_id, action, "+
			"resource_type, resource_id, outcome, safe_metadata) "+
			"VALUES ($1, $2, $3, $4, 'nodes.network', 'node', $5, 'accepted', "+
			"jsonb_build_object('mode', $6::text, 'public_ip', $7::text, 'wan_iface', $8::text))",
		uuid.NewString(), coredb.PlatformTenantID, p.ID.String(), c.GetString(requestIDKey),
		nodeID.String(), req.Mode, req.PublicIP, req.WANIFace); err != nil {
		databaseError(c, err)
		return
	}
	if err = tx.Commit(); err != nil {
		databaseError(c, err)
		return
	}
	resp := gin.H{"node_id": nodeID, "mode": req.Mode,
		"public_ip": req.PublicIP, "wan_iface": req.WANIFace, "registered": req.PublicIP != ""}
	if req.PublicIP != "" {
		resp["public_ip_id"] = ipID
	}
	c.JSON(http.StatusOK, resp)
}

// ---------------- 公网 IP 显式登记（非 NAT 设置路径） ----------------

type createPublicIPRequest struct {
	Address       string `json:"address"`
	GatewayNodeID string `json:"gateway_node_id"`
	Description   string `json:"description"`
}

// isInCGNAT 100.64.0.0/10（RFC 6598 运营商级 NAT）：不可路由的"伪公网"。
func isInCGNAT(addr netip.Addr) bool {
	if !addr.Is4() {
		return false
	}
	b := addr.As4()
	return b[0] == 100 && b[1] >= 64 && b[1] <= 127
}

// CreatePublicIP POST /api/v1/public-ips — 显式登记公网 IPv4（管理员）。
func (a *API) CreatePublicIP(c *gin.Context) {
	p, ok := principal(c, "settings:write", true)
	if !ok {
		return
	}
	var req createPublicIPRequest
	if !strictJSON(c, &req) {
		return
	}
	addr, err := netip.ParseAddr(strings.TrimSpace(req.Address))
	// v0.9.6（M-06）：补拒绝链路本地（169.254）、组播/保留段与 CGNAT
	//（100.64/10，运营商 NAT 不可能作为公网转发出口）。
	if err != nil || !addr.Is4() || addr.IsLoopback() || addr.IsPrivate() ||
		addr.IsUnspecified() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() || addr.Is4In6() || isInCGNAT(addr) {
		failWithDetails(c, http.StatusUnprocessableEntity, "invalid_public_ip",
			gin.H{"field": "address", "reason": "must_be_public_ipv4"})
		return
	}
	nodeID, err := uuid.Parse(req.GatewayNodeID)
	if err != nil || nodeID == uuid.Nil {
		failWithDetails(c, http.StatusUnprocessableEntity, "invalid_public_ip",
			gin.H{"field": "gateway_node_id", "reason": "must_be_uuid"})
		return
	}
	if len(req.Description) > 512 {
		failWithDetails(c, http.StatusUnprocessableEntity, "invalid_public_ip",
			gin.H{"field": "description", "reason": "max_512_chars"})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()
	tx, err := a.DB.BeginTx(ctx, &sql.TxOptions{})
	if err != nil {
		databaseError(c, err)
		return
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx,
		"SELECT set_config('app.tenant_id', $1, true)", p.TenantID.String()); err != nil {
		return
	}
	ipID := uuid.New()
	if _, err = exec(ctx, tx, query.Insert("kvmcloud_core.public_ips").
		Columns("id", "tenant_id", "gateway_node_id", "address", "state", "description").
		Values(ipID.String(), p.TenantID.String(), nodeID.String(), addr.String(),
			"active", req.Description)); err != nil {
		databaseError(c, err)
		return
	}
	if err = audit(ctx, tx, c, p, p.TenantID.String(), "public_ips.create", "public_ip", ipID); err != nil {
		databaseError(c, err)
		return
	}
	if err = tx.Commit(); err != nil {
		databaseError(c, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"id": ipID, "address": addr.String(),
		"gateway_node_id": nodeID, "state": "active"})
}

// DeletePublicIP DELETE /api/v1/public-ips/{id} — 停用（软删除：port_forwardings 有外键）。
func (a *API) DeletePublicIP(c *gin.Context) {
	p, ok := principal(c, "settings:write", true)
	if !ok {
		return
	}
	ipID, ok := parseUUIDParam(c, "id")
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()
	tx, err := a.DB.BeginTx(ctx, &sql.TxOptions{})
	if err != nil {
		databaseError(c, err)
		return
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx,
		"SELECT set_config('app.tenant_id', $1, true)", p.TenantID.String()); err != nil {
		return
	}
	var gatewayNodeID, ipState string
	err = row(ctx, tx, query.Select("gateway_node_id", "state").
		From("kvmcloud_core.public_ips").
		Where(sq.Eq{"id": ipID.String(), "tenant_id": p.TenantID.String()}).
		Suffix("FOR UPDATE"), &gatewayNodeID, &ipState)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && ipState != "active") {
		fail(c, http.StatusNotFound, "public_ip_not_found")
		return
	}
	if err != nil {
		databaseError(c, err)
		return
	}
	res, err := exec(ctx, tx, query.Update("kvmcloud_core.public_ips").
		Set("state", "disabled").
		Where(sq.Eq{"id": ipID.String(), "tenant_id": p.TenantID.String(), "state": "active"}))
	if err != nil {
		databaseError(c, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		fail(c, http.StatusNotFound, "public_ip_not_found")
		return
	}
	// Disabling an address must also remove its live nftables mappings. Locking
	// the IP row above serializes this against CreatePortForwarding, which takes
	// the same row lock before accepting a new mapping.
	var syncVMID string
	err = row(ctx, tx, query.Select("n.vm_id::text").
		From("kvmcloud_core.port_forwardings pf").
		Join("kvmcloud_core.vm_nics n ON n.id = pf.nic_id").
		Where(sq.Eq{"pf.public_ip_id": ipID.String(), "pf.tenant_id": p.TenantID.String()}).
		Where("pf.state <> 'deleted'").OrderBy("pf.id").Limit(1), &syncVMID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		databaseError(c, err)
		return
	}
	if err == nil {
		taskID, eventID := uuid.New(), uuid.New()
		payload, _, marshalErr := digestJSON(struct {
			EventID uuid.UUID `json:"event_id"`
			TaskID  uuid.UUID `json:"task_id"`
			VMID    string    `json:"vm_id"`
			Action  string    `json:"action"`
		}{eventID, taskID, syncVMID, "sync"})
		if marshalErr != nil {
			fail(c, http.StatusInternalServerError, "serialization_failed")
			return
		}
		writes := []sq.Sqlizer{
			query.Update("kvmcloud_core.port_forwardings").
				Set("state", "deleting").
				Set("desired_version", sq.Expr("desired_version + 1")).
				Where(sq.Eq{"public_ip_id": ipID.String(), "tenant_id": p.TenantID.String()}).
				Where("state IN ('pending','active','error')"),
			query.Insert("kvmcloud_core.tasks").
				Columns("id", "tenant_id", "vm_id", "node_id", "kind").
				Values(taskID.String(), p.TenantID.String(), syncVMID, gatewayNodeID, "vm.nat"),
			query.Insert("kvmcloud_core.outbox_events").
				Columns("id", "tenant_id", "task_id", "node_id", "subject", "payload").
				Values(eventID.String(), p.TenantID.String(), taskID.String(), gatewayNodeID,
					"kvmcloud.commands."+gatewayNodeID, string(payload)),
		}
		for _, write := range writes {
			if _, err = exec(ctx, tx, write); err != nil {
				databaseError(c, err)
				return
			}
		}
	}
	if err = audit(ctx, tx, c, p, p.TenantID.String(), "public_ips.disable", "public_ip", ipID); err != nil {
		databaseError(c, err)
		return
	}
	if err = tx.Commit(); err != nil {
		databaseError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"id": ipID, "state": "disabled"})
}
