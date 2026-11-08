package coreapi

// imagesync.go — 镜像源目录同步 worker（v0.9.6，审计 L-06 的功能落地）。
//
// 「镜像市场 → 同步」把 image.source.sync 事件投到控制面占位节点的 outbox；
// 事件的本体执行者就是控制面自身（Agent 只执行 image.pull 下载）：
// 	GET base_url（目录页）→ 解析镜像链接 → upsert remote_images → 任务收敛。
//
// 之前该 worker 从未实现：事件挂在占位节点上永远 pending（Agent 按 hostname
// 领取真实节点的事件，领不到占位节点），任务列表里一堆 pending 同步。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/google/uuid"
)

// logger worker 需要的最小日志接口（*slog.Logger 满足；测试可注入桩）。
type logger interface {
	Warn(string, ...any)
	Info(string, ...any)
}

const (
	maxSyncSubdirs      = 12
	imageSyncInterval   = 5 * time.Second
	imageSyncFetchLimit = 8 << 20 // 目录页上限 8 MiB
	imageSyncTimeout    = 20 * time.Second
)

// imageFileRe 镜像文件名（目录页 href 尾段）。
var imageFileRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._%+~-]{2,120}$`)

// imageExtRe 可分发的镜像/校验后缀。
var imageExtRe = regexp.MustCompile(`\.(iso|qcow2|qcow2\.xz|raw|img|vhd|vhdx|tar\.gz)$`)

// StartImageSyncWorker 控制面内置的镜像源同步循环（阻塞；随 ctx 退出）。
func (a *API) StartImageSyncWorker(ctx context.Context, log logger) {
	t := time.NewTicker(imageSyncInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := a.runImageSyncOnce(ctx, log); err != nil {
				log.Warn("image sync round", "err", err)
			}
		}
	}
}

// runImageSyncOnce 领取一轮占位节点上的 sync 事件并执行。
func (a *API) runImageSyncOnce(ctx context.Context, log logger) error {
	tx, err := a.commandDB().BeginTx(ctx, &sql.TxOptions{})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx,
		"SELECT set_config('app.node_id', $1, true)", controlNodePlaceholder); err != nil {
		return err
	}
	// 领取（租约语义与命令通道一致）：node_id=占位节点、未发布、租约过期。
	claimSQL, args, err := query.Update("kvmcloud_core.outbox_events").
		Set("lease_owner", controlNodePlaceholder).
		Set("lease_until", sq.Expr("now() + (? * interval '1 second')", 300)).
		Set("attempts", sq.Expr("attempts + 1")).
		Where("id IN (SELECT id FROM kvmcloud_core.outbox_events WHERE node_id = ? "+
			"AND published_at IS NULL AND next_attempt_at <= now() "+
			"AND (lease_until IS NULL OR lease_until < now()) "+
			"ORDER BY created_at LIMIT 8 FOR UPDATE SKIP LOCKED)",
			controlNodePlaceholder).
		Suffix("RETURNING id, tenant_id::text, task_id::text, payload").
		ToSql()
	if err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, claimSQL, args...)
	if err != nil {
		return err
	}
	type evt struct {
		id, tenantID, taskID string
		payload              []byte
	}
	events := []evt{}
	for rows.Next() {
		var e evt
		if err = rows.Scan(&e.id, &e.tenantID, &e.taskID, &e.payload); err != nil {
			rows.Close()
			return err
		}
		events = append(events, e)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return err
	}
	if len(events) == 0 {
		return nil
	}
	if err = tx.Commit(); err != nil {
		return err
	}

	for _, e := range events {
		var p struct {
			SourceID string `json:"source_id"`
		}
		_ = json.Unmarshal(e.payload, &p)
		syncErr := a.syncImageSource(ctx, e.tenantID, p.SourceID)
		a.finishImageSyncTask(ctx, log, e, syncErr)
	}
	return nil
}

// syncImageSource 拉取源的目录页并 upsert remote_images。
func (a *API) syncImageSource(ctx context.Context, tenantID, sourceID string) error {
	srcCtx, cancel := context.WithTimeout(ctx, imageSyncTimeout)
	defer cancel()

	var sourceName, baseURL, allowCSV string
	err := a.DB.QueryRowContext(srcCtx,
		"SELECT name, base_url, array_to_string(domain_allowlist, ',') "+
			"FROM kvmcloud_core.image_sources "+
			"WHERE id = $1 AND state = 'active' AND (tenant_id IS NULL OR tenant_id = $2)",
		sourceID, tenantID).Scan(&sourceName, &baseURL, &allowCSV)
	allow := strings.Split(allowCSV, ",")
	if err != nil {
		return fmt.Errorf("source lookup: %w", err)
	}
	body, err := a.fetchDirectory(srcCtx, baseURL, allow)
	if err != nil {
		return fmt.Errorf("目录拉取失败: %w", err)
	}
	files, subdirs := parseDirectoryLinks(baseURL, body)
	// 两级目录下钻：多数发行版源把镜像放在版本子目录（如 releases.ubuntu.com/noble/）。
	if len(files) == 0 {
		for i, d := range subdirs {
			if i >= maxSyncSubdirs {
				break
			}
			select {
			case <-srcCtx.Done():
				return errors.New("目录遍历超时")
			default:
			}
			subBody, serr := a.fetchDirectory(srcCtx, d.URL, allow)
			if serr != nil {
				continue
			}
			subFiles, _ := parseDirectoryLinks(d.URL, subBody)
			files = append(files, subFiles...)
		}
	}
	if len(files) == 0 {
		return errors.New("目录页未发现镜像文件（含一层子目录）")
	}

	// 写事务走 worker 通道：remote_images 的 INSERT 策略只授 command_worker。
	tx, err := beginTenant(srcCtx, a.commandDB(), uuid.MustParse(tenantID))
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, l := range files {
		name := l.Name
		if !imageFileRe.MatchString(name) || len(name) > 128 {
			continue
		}
		arch := "x86_64"
		if strings.Contains(strings.ToLower(name), "arm64") || strings.Contains(strings.ToLower(name), "aarch64") {
			arch = "aarch64"
		}
		format := imageFormatFromName(name)
		if format == "" {
			continue
		}
		version := imageVersionFromName(name)
		// upsert：同 (source,name,version,arch,format) 刷新 URL 与 last_seen。
		if _, err = exec(srcCtx, tx, query.Insert("kvmcloud_core.remote_images").
			Columns("source_id", "name", "version", "arch", "format", "download_url").
			Values(sourceID, name, version, arch, format, l.URL).
			Suffix("ON CONFLICT (source_id, name, version, arch, format) "+
				"DO UPDATE SET download_url = EXCLUDED.download_url, last_seen_at = now()")); err != nil {
			return err
		}
	}
	return tx.Commit()
}

type dirLink struct {
	Name string
	URL  string
}

// parseDirectoryLinks 从目录 HTML 提取镜像文件链接与子目录（绝对 URL）。
// 多数镜像源（releases.ubuntu.com 等）把 ISO 放在版本子目录里，根页只有目录；
// 调用方对空结果下钻一层（syncImageSource 控制）。
func parseDirectoryLinks(baseURL, body string) (files, dirs []dirLink) {
	base, err := url.Parse(baseURL)
	if err != nil {
		return nil, nil
	}
	hrefRe := regexp.MustCompile(`href="([^"?][^"]*)"`)
	seen := map[string]bool{}
	for _, m := range hrefRe.FindAllStringSubmatch(body, -1) {
		ref, rerr := url.Parse(m[1])
		if rerr != nil || (ref.Host != "" && ref.Host != base.Host) {
			continue
		}
		full := base.ResolveReference(ref)
		if full.Scheme != "https" || full.Host != base.Host ||
			!strings.HasPrefix(full.Path, base.Path) || full.Path == base.Path {
			continue
		}
		if seen[full.String()] {
			continue
		}
		seen[full.String()] = true
		seg := strings.TrimPrefix(full.Path, base.Path)
		seg = strings.Trim(seg, "/")
		if strings.Contains(seg, "/") || seg == "" {
			continue
		}
		name, derr := url.PathUnescape(seg)
		if derr != nil {
			continue
		}
		if strings.HasSuffix(seg, "/") || !strings.Contains(name, ".") {
			dirs = append(dirs, dirLink{Name: name, URL: full.String() + "/"})
			continue
		}
		if imageExtRe.MatchString(strings.ToLower(name)) {
			files = append(files, dirLink{Name: name, URL: full.String()})
		}
	}
	return files, dirs
}

// fetchDirectory 拉取目录页：https、allowlist 主机、DNS 解析公网、大小/超时限制。
func (a *API) fetchDirectory(ctx context.Context, baseURL string, allow []string) (string, error) {
	u, err := url.Parse(baseURL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.Path == "" {
		return "", errors.New("base_url 非法")
	}
	host := strings.ToLower(u.Hostname())
	allowed := false
	for _, d := range allow {
		d = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(d)), ".")
		if _, ipErr := netip.ParseAddr(d); ipErr == nil {
			continue
		}
		if host == d {
			allowed = true
			break
		}
	}
	if !allowed {
		return "", fmt.Errorf("下载主机 %q 不在源 allowlist 内", host)
	}
	addrs, derr := net.DefaultResolver.LookupIPAddr(ctx, host)
	if derr != nil || len(addrs) == 0 {
		return "", errors.New("DNS 解析失败")
	}
	for _, ad := range addrs {
		na, ok := netip.AddrFromSlice(ad.IP)
		if !ok || na.Unmap().IsPrivate() || na.Unmap().IsLoopback() ||
			na.Unmap().IsLinkLocalUnicast() || na.Unmap().Is4In6() {
			return "", errors.New("解析到非公网地址，拒绝连接")
		}
	}
	req, rerr := http.NewRequestWithContext(ctx, http.MethodGet, baseURL, nil)
	if rerr != nil {
		return "", rerr
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, imageSyncFetchLimit))
	if err != nil {
		return "", err
	}
	return string(body), nil
}

// imageFormatFromName 后缀 → format 枚举。
func imageFormatFromName(name string) string {
	l := strings.ToLower(name)
	switch {
	case strings.HasSuffix(l, ".iso"):
		return "iso"
	case strings.HasSuffix(l, ".qcow2") || strings.HasSuffix(l, ".qcow2.xz"):
		return "qcow2"
	case strings.HasSuffix(l, ".raw") || strings.HasSuffix(l, ".img"):
		return "raw"
	case strings.HasSuffix(l, ".vhd") || strings.HasSuffix(l, ".vhdx"):
		return "vhd"
	}
	return ""
}

// imageVersionFromName 从文件名提取版本线索（日期/版本号段），缺省日期占位。
var versionRe = regexp.MustCompile(`(\d{8}|\d+\.\d+(\.\d+)?)`)

func imageVersionFromName(name string) string {
	if m := versionRe.FindString(name); m != "" {
		return m
	}
	return strconv.FormatInt(time.Now().Unix()/86400, 10)
}

// finishImageSyncTask 事件收敛：published + 任务终态（成功/失败原因进 safe_result）。
func (a *API) finishImageSyncTask(ctx context.Context, log logger,
	e struct {
		id, tenantID, taskID string
		payload              []byte
	}, syncErr error) {
	tx, err := a.commandDB().BeginTx(ctx, &sql.TxOptions{})
	if err != nil {
		log.Warn("image sync finish begin", "err", err)
		return
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx,
		"SELECT set_config('app.node_id', $1, true)", controlNodePlaceholder); err != nil {
		log.Warn("image sync finish guc", "err", err)
		return
	}
	if _, err = tx.ExecContext(ctx,
		"UPDATE kvmcloud_core.outbox_events SET published_at = now() WHERE id = $1", e.id); err != nil {
		log.Warn("image sync publish", "err", err)
		return
	}
	tenantID, perr := uuid.Parse(e.tenantID)
	if perr != nil {
		log.Warn("image sync tenant parse", "err", perr)
		return
	}
	if _, err = tx.ExecContext(ctx,
		"SELECT set_config('app.tenant_id', $1, true)", tenantID.String()); err != nil {
		log.Warn("image sync finish tenant guc", "err", err)
		return
	}
	state, result := "succeeded", "目录同步完成"
	if syncErr != nil {
		state, result = "failed", syncErr.Error()
	}
	resultJSON, _ := json.Marshal(map[string]any{"summary": result})
	if _, err = tx.ExecContext(ctx,
		"UPDATE kvmcloud_core.tasks SET state = $2, safe_result = $3, updated_at = now() "+
			"WHERE id = $1", e.taskID, state, resultJSON); err != nil {
		log.Warn("image sync task finish", "err", err)
		return
	}
	if err = tx.Commit(); err != nil {
		log.Warn("image sync finish commit", "err", err)
		return
	}
	if syncErr != nil {
		log.Warn("image source sync failed", "task_id", e.taskID, "err", syncErr)
	} else {
		log.Info("image source sync done", "task_id", e.taskID)
	}
}

