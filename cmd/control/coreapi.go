// 新架构租户面（coreapi）装配：基线迁移 → Redis → 控制台静态令牌鉴权 → 注入 legacy 引擎。
// 任一前置缺失即返回错误，由 main 降级为 legacy-only（老控制台不受影响）。
package main

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/google/uuid"
	goredis "github.com/redis/go-redis/v9"

	"github.com/kvm-cloud/platform/internal/coreapi"
	"github.com/kvm-cloud/platform/internal/coredb"
)

// parseUUID 解析固定种子 UUID（格式常量，失败仅可能因常量被改坏）。
func parseUUID(s string) (uuid.UUID, error) { return uuid.Parse(s) }

// consoleScopes 控制台静态主体的全部 scope（v1 单平台租户视角）。
var consoleScopes = []string{
	"vms:write", "vms:read", "nodes:enroll", "nodes:read", "tenants:read",
	"images:read", "images:write", "dashboard:read", "billing:write", "billing:read",
	"audit:read", "volumes:write", "bandwidth:priority:high",
	"settings:read", "settings:write",
}

// mountCoreAPI 组装并返回 coreapi；前置缺失时返回 nil 与原因。
func mountCoreAPI(ctx context.Context, log *slog.Logger) (*coreapi.API, error) {
	consoleToken := os.Getenv("KVMCLOUD_CONSOLE_TOKEN")
	if consoleToken == "" {
		return nil, errors.New("KVMCLOUD_CONSOLE_TOKEN not set")
	}
	// 新架构 DSN 与主 DSN 同源同校验：同样经白名单重建后再交给驱动。
	coreDSN, err := validateDSN(envOr("KVMCLOUD_CORE_DSN", os.Getenv("DATABASE_URL")))
	if err != nil {
		return nil, fmt.Errorf("KVMCLOUD_CORE_DSN invalid: %w", err)
	}
	coreDB, err := sql.Open("pgx", coreDSN)
	if err != nil {
		return nil, err
	}
	coreDB.SetMaxOpenConns(16)
	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err = coreDB.PingContext(pingCtx); err != nil {
		return nil, fmt.Errorf("core db unreachable: %w", err)
	}
	if envOr("KVMCLOUD_CORE_MIGRATE", "true") == "true" {
		if err = coredb.MigrateCore(pingCtx, coreDB); err != nil {
			return nil, fmt.Errorf("core migrate: %w（迁移账号需要 CREATEROLE 权限）", err)
		}
		log.Info("kvmcloud_core baseline ready")
	}
	if envOr("REDIS_URL", "redis://127.0.0.1:6379") == "none" {
		return nil, errors.New("REDIS_URL=none")
	}
	rOpts, err := goredis.ParseURL(envOr("REDIS_URL", "redis://127.0.0.1:6379"))
	if err != nil {
		return nil, fmt.Errorf("redis url: %w", err)
	}
	rdb := goredis.NewClient(rOpts)
	redisCtx, redisCancel := context.WithTimeout(ctx, 3*time.Second)
	defer redisCancel()
	if err = rdb.Ping(redisCtx).Err(); err != nil {
		_ = rdb.Close()
		return nil, fmt.Errorf("redis unreachable: %w", err)
	}
	tenantUUID, _ := parseUUID(coredb.PlatformTenantID)
	principalID, _ := parseUUID(coredb.ConsolePrincipalID)
	scopes := make(map[string]bool, len(consoleScopes))
	for _, s := range consoleScopes {
		scopes[s] = true
	}
	// 双轨鉴权：用户名密码会话（v0.6.0 主路径）优先，静态令牌 fallback
	//（break-glass 运维通道；节点接入向导从不使用控制台令牌）。
	cache := coreapi.NewRedisCache(rdb)
	authenticate := func(ctx context.Context, r *http.Request) (coreapi.Principal, error) {
		const prefix = "Bearer "
		h := r.Header.Get("Authorization")
		if len(h) <= len(prefix) || h[:len(prefix)] != prefix {
			return coreapi.Principal{}, errors.New("missing bearer token")
		}
		tok := h[len(prefix):]
		if p, ok := coreapi.ResolveSession(ctx, cache, tok); ok {
			return p, nil
		}
		// 常数时间比较，防时序侧信道。
		if subtle.ConstantTimeCompare([]byte(tok), []byte(consoleToken)) != 1 {
			return coreapi.Principal{}, errors.New("invalid console token")
		}
		return coreapi.Principal{ID: principalID, TenantID: tenantUUID, Scopes: scopes,
			Username: "console", Role: "console"}, nil
	}
	core, err := coreapi.New(coreDB, coreDB, cache, authenticate,
		os.Getenv("INSTALLER_URL"), os.Getenv("INSTALLER_SHA256"))
	if err != nil {
		_ = rdb.Close()
		return nil, err
	}
	// 初始管理员惰性建号：ADMIN_USERNAME（默认 admin）/ ADMIN_PASSWORD 已配置
	// 且用户不存在时创建（安装器生成初始密码写入 control.env）。
	if err := core.BootstrapAdmin(ctx, envOr("ADMIN_USERNAME", "admin"),
		os.Getenv("ADMIN_PASSWORD")); err != nil {
		log.Warn("admin bootstrap skipped", "err", err)
	} else if os.Getenv("ADMIN_PASSWORD") != "" {
		log.Info("admin bootstrap ensured", "username", envOr("ADMIN_USERNAME", "admin"))
	}
	// Agent 命令通道（004_worker_grants.sql）：领取/回报需要 outbox_events/tasks
	// 的列级 UPDATE + worker 角色 RLS 策略。可选独立 DSN；缺省回退 coreDB
	//（开发/单机部署的迁移属主连接即具备权限；加固部署应显式配置 worker DSN）。
	if workerDSN := os.Getenv("KVMCLOUD_CORE_WORKER_DSN"); workerDSN != "" {
		workerDB, werr := sql.Open("pgx", workerDSN)
		if werr != nil {
			_ = rdb.Close()
			return nil, fmt.Errorf("worker dsn: %w", werr)
		}
		workerDB.SetMaxOpenConns(4)
		if werr = workerDB.PingContext(pingCtx); werr != nil {
			_ = workerDB.Close()
			_ = rdb.Close()
			return nil, fmt.Errorf("worker db unreachable: %w", werr)
		}
		core.CommandDB = workerDB
		log.Info("agent command channel: worker dsn attached")
	} else {
		log.Info("agent command channel: worker dsn not set, falling back to core dsn")
	}
	log.Info("core api mounted", "installer_configured", os.Getenv("INSTALLER_URL") != "")
	return core, nil
}
