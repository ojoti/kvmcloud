package coreapi

// 镜像源管理 + 按需拉取（模块 13）。
//
// Handler 职责边界：参数校验 → principal/RLS → 元数据入库 → 任务 + outbox
// → 202。同步/下载/转换是异步任务，绝不在此发起 HTTP 抓取，也绝不接收任意
// URL 或文件路径——download_url 只由源同步 worker 写入 remote_images，
// storage_ref 只由镜像 worker 角色回报（列级授权隔离）。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/lib/pq"
)

const (
	imageSourceNameMax = 128
	sourceNameMax      = 64
	listHardLimit      = 500
)

var (
	// 镜像源规范名（image_sources.name，varchar(64)）。
	sourceName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{1,63}$`)
	// 镜像规范名（remote_images.name / local_images.name，varchar(128)）。
	imageRefName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]+$`)
	// 源根地址：https + 主机 + 以 / 结尾的路径（目录）。
	baseURL = regexp.MustCompile(`^https://[A-Za-z0-9.-]+(:[0-9]+)?(/[A-Za-z0-9_-]+(\.[A-Za-z0-9_-]+)*)*/?$`)
	// 下载域名白名单条目。
	domainLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
)

type CreateImageSourceRequest struct {
	Name             string   `json:"name"`
	Kind             string   `json:"kind"` // domestic | overseas | custom
	BaseURL          string   `json:"base_url"`
	DomainAllowlist  []string `json:"domain_allowlist"`
	EgressBytesLimit int64    `json:"egress_bytes_limit"`
	Priority         int      `json:"priority"`
	Description      string   `json:"description"` // 可选；预置第三方源在此携带免责声明
}

func validSourceDomains(address string, domains []string) bool {
	u, err := url.Parse(address)
	if err != nil || !slices.Contains(domains, strings.ToLower(u.Hostname())) {
		return false
	}
	if u.Port() != "" {
		if n, err := strconv.ParseUint(u.Port(), 10, 16); err != nil || n == 0 {
			return false
		}
	}
	for _, domain := range domains {
		if len(domain) > 253 || net.ParseIP(domain) != nil {
			return false
		}
		for _, label := range strings.Split(domain, ".") {
			if !domainLabel.MatchString(label) {
				return false
			}
		}
	}
	return true
}

// isCGNATAddr 100.64/10。
func isCGNATAddr(addr netip.Addr) bool {
	b := addr.As4()
	return b[0] == 100 && b[1] >= 64 && b[1] <= 127
}

// isCloudMetadata 常见云元数据端点（AWS/GCP/OpenStack 169.254.169.254、
// Azure 168.63.129.16、阿里云 100.100.100.200）。
func isCloudMetadata(addr netip.Addr) bool {
	b := addr.As4()
	switch {
	case b[0] == 169 && b[1] == 254: // link-local 已含，防御性重复
		return true
	case b[0] == 168 && b[1] == 63 && b[2] == 129 && b[3] == 16:
		return true
	case b[0] == 100 && b[1] == 100 && b[2] == 100 && b[3] == 200:
		return true
	}
	return false
}

func (r CreateImageSourceRequest) valid() bool {
	if !sourceName.MatchString(r.Name) || !baseURL.MatchString(r.BaseURL) {
		return false
	}
	if !validSourceDomains(r.BaseURL, r.DomainAllowlist) {
		return false
	}
	if r.Kind != "domestic" && r.Kind != "overseas" && r.Kind != "custom" {
		return false
	}
	if r.Priority < 0 || r.Priority > 1000 {
		return false
	}
	if r.EgressBytesLimit < 1 || r.EgressBytesLimit > 1<<50 {
		return false
	}
	return len([]rune(r.Description)) <= 512
}

type UpdateImageSourceRequest struct {
	Priority         *int     `json:"priority"`
	State            *string  `json:"state"` // active | disabled
	DomainAllowlist  []string `json:"domain_allowlist"`
	EgressBytesLimit *int64   `json:"egress_bytes_limit"`
	Description      *string  `json:"description"`
}

type PullLocalImageRequest struct {
	RemoteImageID uuid.UUID `json:"remote_image_id"`
	NodeID        uuid.UUID `json:"node_id,omitempty"`
	OSType        string    `json:"os_type"`  // linux | windows（Cloud-Init / virtio 注入路径分叉）
	Platform      bool      `json:"platform"` // true = 产出平台公共镜像（仅平台管理员）
}

// handlerError 让 mutate 闭包内的业务错误以预期 HTTP 码/错误码呈现。
type handlerError struct {
	code   string
	status int
}

func (e handlerError) Error() string { return e.code }

func errNotFound(code string) error { return handlerError{code: code, status: http.StatusNotFound} }

// mutateTenantRow 开租户事务执行写路径：handlerError 精确映射，其余走统一
// 脱敏兜底；成功提交。返回 false 表示响应已写出，Handler 直接 return。
func (a *API) mutateTenantRow(c *gin.Context, p Principal, mutate func(tx *sql.Tx) error) bool {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()
	tx, err := beginTenant(ctx, a.DB, p.TenantID)
	if err != nil {
		databaseError(c, err)
		return false
	}
	defer tx.Rollback()
	if err = mutate(tx); err != nil {
		var he handlerError
		if errors.As(err, &he) {
			fail(c, he.status, he.code)
			return false
		}
		databaseError(c, err)
		return false
	}
	if err = tx.Commit(); err != nil {
		databaseError(c, err)
		return false
	}
	return true
}

func created(c *gin.Context, id string) {
	c.Header("Location", "/api/v1/image-sources/"+id)
	c.JSON(http.StatusCreated, gin.H{"id": id, "request_id": c.GetString(requestIDKey)})
}

func acceptedTask(c *gin.Context, taskID uuid.UUID) {
	c.Header("Location", "/api/v1/tasks/"+taskID.String())
	c.JSON(http.StatusAccepted, gin.H{
		"task_id": taskID, "state": "pending", "request_id": c.GetString(requestIDKey),
	})
}

// CreateImageSource POST /api/v1/image-sources（租户 custom 源；平台源由运维种子）。
func (a *API) CreateImageSource(c *gin.Context) {
	p, ok := principal(c, "images:write", false)
	if !ok {
		return
	}
	var request CreateImageSourceRequest
	if !strictJSON(c, &request) {
		return
	}
	if !request.valid() {
		fail(c, http.StatusUnprocessableEntity, "invalid_image_source")
		return
	}
	sourceID := uuid.NewString()
	if !a.mutateTenantRow(c, p, func(tx *sql.Tx) error {
		var tenant any
		if p.TenantID != uuid.Nil {
			tenant = p.TenantID.String()
		}
		_, err := exec(c.Request.Context(), tx, query.Insert("kvmcloud_core.image_sources").
			Columns("id", "tenant_id", "name", "kind", "base_url",
				"egress_bytes_limit", "domain_allowlist", "priority", "state", "description").
			Values(sourceID, tenant, request.Name, request.Kind, strings.TrimSuffix(request.BaseURL, "/")+"/",
				request.EgressBytesLimit, pq.Array(request.DomainAllowlist),
				request.Priority, "active", request.Description))
		return err
	}) {
		return
	}
	created(c, sourceID)
}

// ListImageSources GET /api/v1/image-sources?kind=&state=
// 可见范围：平台源（tenant_id IS NULL）+ 本租户源；不含 base_url 与 allowlist。
func (a *API) ListImageSources(c *gin.Context) {
	p, ok := principal(c, "images:read", false)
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
	sqlText, args, err := listImageSourcesSQL(p.TenantID, c.Query("kind"), c.Query("state"))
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
	count := 0
	out := make([]gin.H, 0, 16)
	for rows.Next() {
		if count++; count > 200 {
			fail(c, http.StatusBadRequest, "too_many_results")
			return
		}
		var id, name, kind, state, description string
		var priority, imageCount, checksumCount int
		var lastSynced, syncUpdated sql.NullTime
		var taskID, syncState, syncCode sql.NullString
		var platform bool
		if err := rows.Scan(&id, &name, &kind, &state, &priority, &lastSynced, &description, &platform,
			&imageCount, &checksumCount, &taskID, &syncState, &syncCode, &syncUpdated); err != nil {
			databaseError(c, err)
			return
		}
		item := gin.H{"id": id, "name": name, "kind": kind, "state": state, "priority": priority,
			"description": description, "platform": platform, "image_count": imageCount, "checksum_count": checksumCount}
		if lastSynced.Valid {
			item["last_synced_at"] = lastSynced.Time
		}
		if taskID.Valid {
			item["sync_task_id"], item["sync_state"], item["sync_updated_at"] = taskID.String, syncState.String, syncUpdated.Time
			if syncCode.Valid {
				item["sync_error_code"] = syncCode.String
			}
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		databaseError(c, err)
		return
	}
	if err = tx.Commit(); err != nil {
		databaseError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": out, "request_id": c.GetString(requestIDKey)})
}

// GetImageSource exposes configuration only to writers of the owning tenant.
func (a *API) GetImageSource(c *gin.Context) {
	p, ok := principal(c, "images:write", true)
	if !ok {
		return
	}
	id, err := uuid.Parse(c.Param("id"))
	if err != nil || id == uuid.Nil {
		fail(c, http.StatusBadRequest, "invalid_source_id")
		return
	}
	var src CreateImageSourceRequest
	var domains pq.StringArray
	if !a.mutateTenantRow(c, p, func(tx *sql.Tx) error {
		err := row(c.Request.Context(), tx, query.Select("name", "kind", "base_url", "domain_allowlist",
			"egress_bytes_limit", "priority", "description").From("kvmcloud_core.image_sources").
			Where(sq.Eq{"id": id.String(), "tenant_id": p.TenantID.String()}),
			&src.Name, &src.Kind, &src.BaseURL, &domains, &src.EgressBytesLimit, &src.Priority, &src.Description)
		if errors.Is(err, sql.ErrNoRows) {
			return errNotFound("image_source_not_found")
		}
		return err
	}) {
		return
	}
	src.DomainAllowlist = domains
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, src)
}

// UpdateImageSource PUT /api/v1/image-sources/{id}（仅本租户源；平台源由运维管）。
func (a *API) UpdateImageSource(c *gin.Context) {
	p, ok := principal(c, "images:write", true)
	if !ok {
		return
	}
	sourceID, err := uuid.Parse(c.Param("id"))
	if err != nil || sourceID == uuid.Nil {
		fail(c, http.StatusBadRequest, "invalid_source_id")
		return
	}
	var request UpdateImageSourceRequest
	if !strictJSON(c, &request) {
		return
	}
	if request.State != nil && *request.State != "active" && *request.State != "disabled" {
		fail(c, http.StatusUnprocessableEntity, "invalid_state")
		return
	}
	if request.Priority != nil && (*request.Priority < 0 || *request.Priority > 1000) {
		fail(c, http.StatusUnprocessableEntity, "invalid_priority")
		return
	}
	if request.EgressBytesLimit != nil && (*request.EgressBytesLimit < 1 || *request.EgressBytesLimit > 1<<50) ||
		request.Description != nil && len([]rune(*request.Description)) > 512 {
		fail(c, http.StatusUnprocessableEntity, "invalid_image_source")
		return
	}
	var updated bool
	if !a.mutateTenantRow(c, p, func(tx *sql.Tx) error {
		owned := sq.Eq{"id": sourceID.String(), "tenant_id": p.TenantID.String()}
		update := query.Update("kvmcloud_core.image_sources").
			Set("priority", sq.Expr("COALESCE(?, priority)", nullInt(request.Priority))).
			Set("state", sq.Expr("COALESCE(?, state)", nullStr(request.State))).
			Where(owned)
		if request.DomainAllowlist != nil {
			var address string
			err := row(c.Request.Context(), tx, query.Select("base_url").From("kvmcloud_core.image_sources").Where(owned), &address)
			if errors.Is(err, sql.ErrNoRows) {
				return errNotFound("image_source_not_found")
			}
			if err != nil {
				return err
			}
			if !validSourceDomains(address, request.DomainAllowlist) {
				return handlerError{code: "invalid_image_source", status: http.StatusUnprocessableEntity}
			}
			update = update.Set("domain_allowlist", pq.Array(request.DomainAllowlist))
		}
		if request.EgressBytesLimit != nil {
			update = update.Set("egress_bytes_limit", *request.EgressBytesLimit)
		}
		if request.Description != nil {
			update = update.Set("description", *request.Description)
		}
		result, err := exec(c.Request.Context(), tx, update)
		updated, err = changed(result, err)
		return err
	}) {
		return
	}
	if !updated {
		fail(c, http.StatusNotFound, "image_source_not_found")
		return
	}
	c.Status(http.StatusNoContent)
}

// DeleteImageSource DELETE /api/v1/image-sources/{id}：软禁用（保留 remote_images
// 缓存与审计链路），不物理删除；平台级源对租户不可操作（RLS 0 行 → 404）。
func (a *API) DeleteImageSource(c *gin.Context) {
	p, ok := principal(c, "images:write", false)
	if !ok {
		return
	}
	sourceID, err := uuid.Parse(c.Param("id"))
	if err != nil || sourceID == uuid.Nil {
		fail(c, http.StatusBadRequest, "invalid_source_id")
		return
	}
	var disabled bool
	if !a.mutateTenantRow(c, p, func(tx *sql.Tx) error {
		result, err := exec(c.Request.Context(), tx, query.Update("kvmcloud_core.image_sources").
			Set("state", "disabled").
			Where(sq.Eq{"id": sourceID.String(), "state": "active"}))
		disabled, err = changed(result, err)
		return err
	}) {
		return
	}
	if !disabled {
		fail(c, http.StatusNotFound, "image_source_not_found")
		return
	}
	c.Status(http.StatusNoContent)
}

// SyncImageSources POST /api/v1/image-sources/{id}/sync
// 入队 image.source.sync 任务 + outbox 事件；目录抓取与 upsert 由同步 worker 执行。
func (a *API) SyncImageSources(c *gin.Context) {
	p, ok := principal(c, "images:write", true)
	if !ok {
		return
	}
	sourceID, err := uuid.Parse(c.Param("id"))
	if err != nil || sourceID == uuid.Nil {
		fail(c, http.StatusBadRequest, "invalid_source_id")
		return
	}
	taskID := uuid.New()
	state := "pending"
	if !a.mutateTenantRow(c, p, func(tx *sql.Tx) error {
		// 源必须对调用者可见，否则 404（不泄露存在性）。
		var id string
		if err := row(c.Request.Context(), tx, query.Select("id").
			From("kvmcloud_core.image_sources").
			Where(sq.Eq{"id": sourceID.String(), "state": "active"}).
			Where("(tenant_id IS NULL OR tenant_id = ?)", platformTenant(p)), &id); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return errNotFound("image_source_not_found")
			}
			return err
		}
		// A platform source is shared, but tasks and their status belong to one tenant.
		ctx := c.Request.Context()
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))",
			"image.source.sync:"+p.TenantID.String()+":"+id); err != nil {
			return err
		}
		var existing uuid.UUID
		err := row(ctx, tx, query.Select("id", "state").From("kvmcloud_core.tasks").
			Where("tenant_id = ? AND kind = 'image.source.sync' AND safe_result->>'image_source_id' = ?", p.TenantID.String(), id).
			Where("state IN ('pending','running')").OrderBy("created_at DESC", "id DESC").Limit(1), &existing, &state)
		if err == nil {
			taskID = existing
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if _, err := exec(c.Request.Context(), tx, query.Insert("kvmcloud_core.tasks").
			Columns("id", "tenant_id", "node_id", "kind", "safe_result").
			Values(taskID.String(), platformTenant(p), controlNodeID(), "image.source.sync",
				fmt.Sprintf(`{"image_source_id":%q}`, sourceID.String()))); err != nil {
			return err
		}
		// 控制面 worker 订阅自己的 subject；node_id 为控制面占位节点（部署时种子）。
		_, err = exec(c.Request.Context(), tx, query.Insert("kvmcloud_core.outbox_events").
			Columns("id", "tenant_id", "task_id", "node_id", "subject", "payload").
			Values(uuid.NewString(), platformTenant(p), taskID.String(), controlNodeID(),
				"kvmcloud.commands."+controlNodeID(),
				fmt.Sprintf(`{"task_id":%q,"source_id":%q}`, taskID.String(), sourceID.String())))
		return err
	}) {
		return
	}
	c.Header("Location", "/api/v1/tasks/"+taskID.String())
	c.JSON(http.StatusAccepted, gin.H{"task_id": taskID, "state": state, "request_id": c.GetString(requestIDKey)})
}

// ListRemoteImages GET /api/v1/remote-images?source_id=&name=&arch=&format=&q=&limit=&offset=
func (a *API) ListRemoteImages(c *gin.Context) {
	p, ok := principal(c, "images:read", false)
	if !ok {
		return
	}
	limit, ok := listLimit(c, listHardLimit)
	if !ok {
		return
	}
	offset, err := strconv.ParseUint(c.DefaultQuery("offset", "0"), 10, 31)
	if err != nil {
		fail(c, http.StatusBadRequest, "invalid_offset")
		return
	}
	if id := c.Query("source_id"); id != "" {
		if _, err := uuid.Parse(id); err != nil {
			fail(c, http.StatusBadRequest, "invalid_source_id")
			return
		}
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 3*time.Second)
	defer cancel()
	tx, err := beginTenant(ctx, a.DB, p.TenantID)
	if err != nil {
		databaseError(c, err)
		return
	}
	defer tx.Rollback()
	catalog := remoteImagesQuery(p.TenantID,
		c.Query("source_id"), c.Query("name"), c.Query("arch"), c.Query("format"),
		strings.TrimSpace(c.Query("q")))
	sqlText, args, err := catalog.Columns("r.id", "r.name", "r.version", "r.arch", "r.format", "r.size_bytes",
		"r.sha256", "s.id", "s.name", "count(*) OVER ()").
		OrderBy("r.name", "r.version DESC", "s.priority", "r.id").Limit(uint64(limit)).Offset(offset).ToSql()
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
	total := 0
	out := make([]gin.H, 0, 32)
	for rows.Next() {
		var id, name, version, arch, format, sourceID, sourceName string
		var size sql.NullInt64
		var sha sql.NullString
		if err := rows.Scan(&id, &name, &version, &arch, &format, &size, &sha, &sourceID, &sourceName, &total); err != nil {
			databaseError(c, err)
			return
		}
		item := gin.H{"id": id, "name": name, "version": version, "arch": arch, "format": format,
			"source_id": sourceID, "source_name": sourceName}
		if size.Valid {
			item["size_bytes"] = size.Int64
		}
		if sha.Valid {
			item["sha256"] = sha.String
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		databaseError(c, err)
		return
	}
	// 目录缩小导致翻到空页时，没有行可以携带窗口计数。
	if offset > 0 && len(out) == 0 {
		if err := row(ctx, tx, catalog.Column("count(*)"), &total); err != nil {
			databaseError(c, err)
			return
		}
	}
	if err = tx.Commit(); err != nil {
		databaseError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": out, "total": total, "request_id": c.GetString(requestIDKey)})
}

// PullLocalImage POST /api/v1/local-images/pull
// 同一节点的相同远端镜像和系统类型可复用既有任务。
func (a *API) PullLocalImage(c *gin.Context) {
	p, ok := principal(c, "images:write", false)
	if !ok {
		return
	}
	var request PullLocalImageRequest
	if !strictJSON(c, &request) {
		return
	}
	if request.RemoteImageID == uuid.Nil ||
		(request.OSType != "linux" && request.OSType != "windows") {
		fail(c, http.StatusUnprocessableEntity, "invalid_pull_request")
		return
	}
	if request.Platform && !a.HasScope(c, "platform:read") {
		fail(c, http.StatusForbidden, "platform_scope_required")
		return
	}
	taskID := uuid.New()
	if !a.mutateTenantRow(c, p, func(tx *sql.Tx) (err error) {
		tenantID := p.TenantID.String()
		if request.Platform {
			if _, err = tx.ExecContext(c.Request.Context(),
				"SELECT set_config('app.platform_read', 'true', true)"); err != nil {
				return err
			}
			tenantID = "" // 平台公共镜像：tenant_id NULL（仅平台管理员 scope 可达）
		}
		// 远端镜像必须对调用者可见（平台源或本租户源），否则 404 不泄露存在性。
		var remoteID, sourceID, name string
		var sha sql.NullString
		err = row(c.Request.Context(), tx, query.Select("r.id", "r.source_id", "r.name", "r.sha256").
			From("kvmcloud_core.remote_images r").
			Join("kvmcloud_core.image_sources s ON s.id = r.source_id").
			Where(sq.Eq{"r.id": request.RemoteImageID.String(), "s.state": "active"}).
			Where("(s.tenant_id IS NULL OR s.tenant_id = ?)", platformTenant(p)),
			&remoteID, &sourceID, &name, &sha)
		if errors.Is(err, sql.ErrNoRows) {
			return errNotFound("remote_image_not_found")
		}
		if err != nil {
			return err
		}
		if !validSHA256(sha.String) {
			return handlerError{status: http.StatusConflict, code: "image_checksum_missing"}
		}
		var nodeID string
		nodeQuery := query.Select("id").From("kvmcloud_core.nodes").
			Where(sq.Eq{"state": "online", "schedulable": true}).
			Where("last_seen_at > now() - interval '90 seconds'").
			Where(sq.NotEq{"id": controlNodeID()})
		if request.NodeID != uuid.Nil {
			nodeQuery = nodeQuery.Where(sq.Eq{"id": request.NodeID.String()})
		} else {
			nodeQuery = nodeQuery.
				OrderBy("used_vcpus::numeric / NULLIF(physical_vcpus::numeric * cpu_ratio, 0), id").
				Limit(1)
		}
		err = row(c.Request.Context(), tx, nodeQuery.Suffix("FOR UPDATE SKIP LOCKED"), &nodeID)
		if errors.Is(err, sql.ErrNoRows) {
			return handlerError{status: http.StatusConflict, code: "capacity_unavailable"}
		}
		if err != nil {
			return err
		}
		var existing, existingRemote, existingOS string
		err = row(c.Request.Context(), tx, query.Select("id", "remote_image_id", "os_type").
			From("kvmcloud_core.local_images").
			Where(sq.Eq{"name": name, "node_id": nodeID}).
			Where("tenant_id IS NOT DISTINCT FROM ?", nullableText(tenantID)).
			Where("pull_state NOT IN ('failed','retired')"), &existing, &existingRemote, &existingOS)
		if err == nil {
			if existingRemote != remoteID || existingOS != request.OSType {
				return handlerError{status: http.StatusConflict, code: "image_name_conflict"}
			}
			var existingTask string
			if err = row(c.Request.Context(), tx, query.Select("id").
				From("kvmcloud_core.tasks").
				Where(sq.Eq{"kind": []string{"image.pull", "vm.create"}}).
				Where("safe_result->>'local_image_id' = ?", existing).
				Where("state IN ('pending','running','succeeded')").
				OrderBy("created_at DESC").Limit(1), &existingTask); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return handlerError{status: http.StatusConflict, code: "image_already_exists"}
				}
				return err
			}
			taskID, err = uuid.Parse(existingTask)
			return err
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		// 仅复用当前节点的失败记录；换节点时保留原节点的历史，不改写归属。
		localImageID := uuid.NewString()
		var failedID string
		failedErr := row(c.Request.Context(), tx, query.Select("id").
			From("kvmcloud_core.local_images").
			Where(sq.Eq{"source_id": sourceID, "remote_image_id": remoteID, "node_id": nodeID}).
			Where("tenant_id IS NOT DISTINCT FROM ?", nullableText(tenantID)).
			Where(sq.Eq{"pull_state": "failed"}).
			OrderBy("updated_at DESC").Limit(1).Suffix("FOR UPDATE"), &failedID)
		switch {
		case failedErr == nil:
			localImageID = failedID
			if _, err = exec(c.Request.Context(), tx, query.Update("kvmcloud_core.local_images").
				Set("pull_state", "pending").
				Set("error_code", nil).
				Set("os_type", request.OSType).
				Set("updated_at", sq.Expr("now()")).
				Where(sq.Eq{"id": failedID})); err != nil {
				return err
			}
		case errors.Is(failedErr, sql.ErrNoRows):
			if _, err = exec(c.Request.Context(), tx, query.Insert("kvmcloud_core.local_images").
				Columns("id", "tenant_id", "source_id", "remote_image_id", "name", "os_type", "node_id", "pull_state").
				Values(localImageID, nullableText(tenantID), sourceID, remoteID,
					name, request.OSType, nodeID, "pending")); err != nil {
				return err
			}
		default:
			return failedErr
		}
		if _, err = exec(c.Request.Context(), tx, query.Insert("kvmcloud_core.tasks").
			Columns("id", "tenant_id", "node_id", "kind", "safe_result").
			Values(taskID.String(), platformTenant(p), nodeID, "image.pull",
				fmt.Sprintf(`{"local_image_id":%q,"local_image_name":%q,"remote_image_id":%q}`,
					localImageID, name, remoteID))); err != nil {
			return err
		}
		eventID := uuid.New()
		_, err = exec(c.Request.Context(), tx, query.Insert("kvmcloud_core.outbox_events").
			Columns("id", "tenant_id", "task_id", "node_id", "subject", "payload").
			Values(eventID.String(), platformTenant(p), taskID.String(), nodeID,
				"kvmcloud.commands."+nodeID,
				fmt.Sprintf(`{"local_image_id":%q}`, localImageID)))
		return err
	}) {
		return
	}
	acceptedTask(c, taskID)
}

// ListLocalImages GET /api/v1/local-images?state=（不含 storage_ref 本地路径）。
func (a *API) ListLocalImages(c *gin.Context) {
	p, ok := principal(c, "images:read", false)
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
	sqlText, args, err := listLocalImagesSQL(p.TenantID, c.Query("state"))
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
	count := 0
	out := make([]gin.H, 0, 32)
	for rows.Next() {
		if count++; count > listHardLimit {
			fail(c, http.StatusBadRequest, "too_many_results")
			return
		}
		var id, name, osType, pullState string
		var remoteID, sourceID string
		var nodeID, errorCode sql.NullString
		var updated time.Time
		var platform bool
		var size sql.NullInt64
		if err := rows.Scan(&id, &name, &osType, &pullState, &size, &nodeID, &remoteID, &sourceID,
			&errorCode, &updated, &platform); err != nil {
			databaseError(c, err)
			return
		}
		item := gin.H{"id": id, "name": name, "os_type": osType, "pull_state": pullState,
			"remote_image_id": remoteID, "source_id": sourceID, "updated_at": updated, "platform": platform}
		if errorCode.Valid {
			item["error_code"] = errorCode.String
		}
		if nodeID.Valid {
			item["node_id"] = nodeID.String
		}
		if size.Valid {
			item["size_bytes"] = size.Int64
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		databaseError(c, err)
		return
	}
	if err = tx.Commit(); err != nil {
		databaseError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": out, "request_id": c.GetString(requestIDKey)})
}

// ---------------- SQL 组装（全部参数绑定） -------------------------------------

func listImageSourcesSQL(tenant uuid.UUID, kind, state string) (string, []any, error) {
	b := query.Select("s.id", "s.name", "s.kind", "s.state", "s.priority",
		"GREATEST(s.last_synced_at, c.last_seen)", "s.description", "s.tenant_id IS NULL",
		"COALESCE(c.images, 0)", "COALESCE(c.checksums, 0)", "t.id", "t.state", "t.error_code", "t.updated_at").
		From("kvmcloud_core.image_sources s").
		LeftJoin(`(SELECT r.source_id, max(r.last_seen_at) AS last_seen, count(*) AS images, count(r.sha256) AS checksums
			FROM kvmcloud_core.remote_images r GROUP BY r.source_id) c ON c.source_id = s.id`).
		LeftJoin(`LATERAL (SELECT id, state, error_code, updated_at FROM kvmcloud_core.tasks
			WHERE tenant_id = ? AND kind = 'image.source.sync' AND safe_result->>'image_source_id' = s.id::text
			ORDER BY created_at DESC, id DESC LIMIT 1) t ON true`, tenant.String()).
		Where("(s.tenant_id IS NULL OR s.tenant_id = ?)", tenant.String())
	if kind != "" {
		b = b.Where(sq.Eq{"s.kind": kind})
	}
	if state != "" {
		b = b.Where(sq.Eq{"s.state": state})
	}
	b = b.OrderBy("s.priority", "s.name", "s.id").Limit(200)
	return b.ToSql()
}

func remoteImagesQuery(tenant uuid.UUID, sourceID, name, arch, format, search string) sq.SelectBuilder {
	b := query.Select().
		From("kvmcloud_core.remote_images r").
		Join("kvmcloud_core.image_sources s ON s.id = r.source_id").
		Where("(s.tenant_id IS NULL OR s.tenant_id = ?)", tenant.String()).
		Where("s.state = 'active'")
	if sourceID != "" {
		b = b.Where(sq.Eq{"s.id": sourceID})
	}
	if name != "" {
		b = b.Where(sq.Like{"r.name": name + "%"})
	}
	if search != "" {
		b = b.Where("strpos(lower(r.name || ' ' || r.version || ' ' || s.name), lower(?)) > 0", search)
	}
	if arch != "" {
		b = b.Where(sq.Eq{"r.arch": arch})
	}
	if format != "" {
		b = b.Where(sq.Eq{"r.format": format})
	}
	return b
}

func listLocalImagesSQL(tenant uuid.UUID, state string) (string, []any, error) {
	b := query.Select("id", "name", "os_type", "pull_state", "size_bytes", "node_id::text",
		"remote_image_id", "source_id", "error_code", "updated_at", "tenant_id IS NULL").
		From("kvmcloud_core.local_images").
		Where("(tenant_id IS NULL OR tenant_id = ?)", tenant.String())
	if state != "" {
		b = b.Where(sq.Eq{"pull_state": state})
	}
	b = b.OrderBy("updated_at DESC", "id").Limit(listHardLimit)
	return b.ToSql()
}

// ---------------- 小工具 -------------------------------------------------------

// platformTenant 平台级操作占位租户（coredb.PlatformTenantID；历史版本曾用
// 全零 UUID，与 principal() 的 uuid.Nil 哨兵冲突——见 coredb 迁移注释）。
func platformTenant(p Principal) string {
	if p.TenantID == uuid.Nil {
		return "00000000-0000-0000-0000-000000000010"
	}
	return p.TenantID.String()
}

// controlNodePlaceholder 控制面占位节点：镜像同步任务无数据面节点，
// 部署时须种子该节点行以满足 tasks.node_id 外键。
const controlNodePlaceholder = "00000000-0000-0000-0000-000000000001"

func controlNodeID() string { return controlNodePlaceholder }

func nullableText(v string) any {
	if v == "" {
		return nil
	}
	return v
}

func nullable(ns sql.NullString) any {
	if ns.Valid {
		return ns.String
	}
	return nil
}

func nullInt(i *int) any {
	if i == nil {
		return nil
	}
	return *i
}

func nullStr(s *string) any {
	if s == nil {
		return nil
	}
	return *s
}

// uuidText uuid.UUID → 文本（零值返回空串，调用方配 nullableText 转 NULL）。
func uuidText(id uuid.UUID) string {
	if id == uuid.Nil {
		return ""
	}
	return id.String()
}
