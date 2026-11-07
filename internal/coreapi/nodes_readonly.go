package coreapi

// 节点概要列表（仪表盘地图/占用卡片数据源）：nodes 是平台级表（无租户 RLS），
// 逐台附水位与心跳新鲜度。与 GetNodeMetrics 单台端点同口径（used/physical*ratio）。

import (
	"context"
	"database/sql"
	"net/http"
	"strings"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/gin-gonic/gin"
)

// onlySchedulable 解析 schedulable 查询参数（1/true/yes 视为真）。
func onlySchedulable(c *gin.Context) bool {
	return truthySchedulable(c.Query("schedulable"))
}

// truthySchedulable 是 onlySchedulable 的纯函数内核（单测直接覆盖）。
func truthySchedulable(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes":
		return true
	}
	return false
}

// GetNodeOverviews GET /api/v1/node-overviews
//
// 可选查询参数 schedulable=1：只返回可调度节点（排除 seed 的控制面占位节点）。
// 控制台「系统设置 → 节点网络」用它选 NAT 网关，避免把公网 IP 登记到
// 不代表真实主机的 control-plane 占位节点上；仪表盘不传该参数，仍看全量。
func (a *API) GetNodeOverviews(c *gin.Context) {
	p, ok := principal(c, "dashboard:read", true)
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
	b := query.Select(
		"n.id", "n.hostname", "n.state", "n.schedulable",
		"n.physical_vcpus", "n.physical_memory_mib", "n.physical_disk_gib", "n.physical_nic_kbps",
		"n.cpu_ratio", "n.memory_ratio", "n.disk_ratio", "n.bandwidth_ratio",
		"n.used_vcpus", "n.used_memory_mib", "n.used_disk_gib", "n.used_min_kbps",
		"n.last_seen_at",
		"c.region").
		From("kvmcloud_core.nodes n").
		LeftJoin("kvmcloud_core.clusters c ON c.id = n.cluster_id").
		OrderBy("n.hostname")
	if onlySchedulable(c) {
		b = b.Where(sq.Eq{"n.schedulable": true})
	}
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

	// 本租户在每台节点上的实例数（一把聚合，避免 N+1）。
	vmCounts := map[string]int64{}
	countSQL, countArgs, err := query.Select("node_id", "count(*)").
		From("kvmcloud_core.vms").
		Where(sq.Eq{"tenant_id": p.TenantID.String()}).
		Where(sq.NotEq{"state": "deleted"}).
		GroupBy("node_id").ToSql()
	if err == nil {
		if countRows, cerr := tx.QueryContext(ctx, countSQL, countArgs...); cerr == nil {
			for countRows.Next() {
				var nodeID string
				var cnt int64
				if countRows.Scan(&nodeID, &cnt) == nil {
					vmCounts[nodeID] = cnt
				}
			}
			countRows.Close()
		}
	}

	items := []map[string]any{}
	for rows.Next() {
		var id, hostname, state string
		var schedulable bool
		var physVCPUs, physMem, physDisk, physNic int64
		var cpuRatio, memRatio, diskRatio, bwRatio float64
		var usedVCPUs, usedMem, usedDisk, usedMinKbps int64
		var lastSeen time.Time
		var region sql.NullString
		if err = rows.Scan(&id, &hostname, &state, &schedulable,
			&physVCPUs, &physMem, &physDisk, &physNic,
			&cpuRatio, &memRatio, &diskRatio, &bwRatio,
			&usedVCPUs, &usedMem, &usedDisk, &usedMinKbps,
			&lastSeen, &region); err != nil {
			databaseError(c, err)
			return
		}
		util := func(used, physical int64, ratio float64) float64 {
			denom := float64(physical) * ratio
			if denom <= 0 {
				return 0
			}
			return float64(used) / denom
		}
		items = append(items, map[string]any{
			"id": id, "hostname": hostname, "state": state, "schedulable": schedulable,
			"region":       region.String, // 集群位置（大概国家/城市），地图定位用
			"vm_count":     vmCounts[id],
			"last_seen_at": lastSeen,
			"stale":        a.Now().Sub(lastSeen) > nodeHeartbeatTTL,
			"physical": gin.H{"vcpus": physVCPUs, "memory_mib": physMem,
				"disk_gib": physDisk, "nic_kbps": physNic},
			"allocated": gin.H{"vcpus": usedVCPUs, "memory_mib": usedMem,
				"disk_gib": usedDisk, "min_kbps": usedMinKbps},
			"utilization": gin.H{
				"cpu":       util(usedVCPUs, physVCPUs, cpuRatio),
				"memory":    util(usedMem, physMem, memRatio),
				"disk":      util(usedDisk, physDisk, diskRatio),
				"bandwidth": util(usedMinKbps, physNic, bwRatio),
			},
		})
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
