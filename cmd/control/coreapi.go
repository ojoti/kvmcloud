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
	"path/filepath"
	"time"

	"github.com/google/uuid"
	goredis "github.com/redis/go-redis/v9"

	"github.com/kvm-cloud/platform/internal/auth"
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
	"settings:read", "settings:write", "legacy:admin", "billing:topup",
}

// mountCoreAPI 组装并返回 coreapi；前置缺失时返回 nil 与原因。
func mountCoreAPI(ctx context.Context, log *slog.Logger, joinAuth *auth.Validator) (*coreapi.API, error) {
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
			// 迁移失败不再整体禁用 coreapi（v0.9.3）：
			// 历史行为是直接 return nil，导致 /auth/login 等路由根本不注册，
			// 控制台登录返回 404「no such api endpoint」——管理员被彻底锁在门外，
			// 连查看原因的入口都没有。改为降级挂载：登录/鉴权所需的
			// principals/tenant_memberships 若存在即可进入控制台排错；
			// 真正缺表的端点会返回明确错误而不是让人无从下手。
			log.Error("core migrate failed; core api mounted in DEGRADED mode "+
				"(console login may work, some endpoints will fail until migration is fixed)",
				"err", err)
		} else {
			log.Info("kvmcloud_core baseline ready")
		}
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
	// v0.9.6（H-08）：静态令牌增加撤销与过期控制（见 consoleTokenUsable）。
	cache := coreapi.NewRedisCache(rdb)
	sessionHMACKey, err := ensureSessionHMACKey()
	if err != nil {
		_ = rdb.Close()
		return nil, fmt.Errorf("session HMAC key: %w", err)
	}
	sensitiveDataKey, err := coreapi.LoadSensitiveDataKey(filepath.Join(tokenStateDir(), "sensitive-data.key"))
	if err != nil {
		_ = rdb.Close()
		return nil, fmt.Errorf("sensitive data key: %w", err)
	}
	authenticate := func(ctx context.Context, r *http.Request) (coreapi.Principal, error) {
		const prefix = "Bearer "
		h := r.Header.Get("Authorization")
		if len(h) <= len(prefix) || h[:len(prefix)] != prefix {
			return coreapi.Principal{}, errors.New("missing bearer token")
		}
		tok := h[len(prefix):]
		// ① 对接密钥（kc_ 前缀，256 bit）：外部系统 API 对接鉴权。
		if coreapi.IsAPIKey(tok) {
			if p, ok := coreapi.ResolveAPIKey(ctx, coreDB, tok); ok {
				return p, nil
			}
			return coreapi.Principal{}, errors.New("invalid api key")
		}
		// ② 控制台会话令牌。
		if p, ok := coreapi.ResolveSession(ctx, cache, tok, sessionHMACKey); ok {
			return p, nil
		}
		// ③ 静态 break-glass 令牌：撤销/过期控制后常数时间比较。
		if !consoleTokenUsable(log, consoleToken) {
			return coreapi.Principal{}, errors.New("console token disabled or expired")
		}
		if subtle.ConstantTimeCompare([]byte(tok), []byte(consoleToken)) != 1 {
			return coreapi.Principal{}, errors.New("invalid console token")
		}
		return coreapi.Principal{ID: principalID, TenantID: tenantUUID, Scopes: scopes,
			Username: "console", Role: "console"}, nil
	}
	core, err := coreapi.New(coreDB, coreDB, cache, authenticate, "", "")
	if err != nil {
		_ = rdb.Close()
		return nil, err
	}
	if err := core.SetSessionHMACKey(sessionHMACKey); err != nil {
		_ = rdb.Close()
		return nil, fmt.Errorf("session HMAC key: %w", err)
	}
	if err = core.SetSensitiveDataKey(sensitiveDataKey); err != nil {
		_ = rdb.Close()
		return nil, err
	}
	// 节点凭据签发（enroll）与注册通道共用同一 join token 语义。
	core.JoinTokenValidator = joinAuth
	// 初始管理员惰性建号 / 补密码（幂等，不覆盖已有密码）。
	//
	// 初始密码来源：ADMIN_PASSWORD（v0.6.0+ 安装器生成，写入 control.env）。
	// v0.9.6（H-08）：不再回退 KVMCLOUD_CONSOLE_TOKEN —— 静态令牌是全权
	// break-glass 凭据，拿它当初始密码等于把"口令"与"应急通道"耦合：
	// 任何一处泄露即两处全失，且改密码无法吊销令牌。缺 ADMIN_PASSWORD 时
	// 生成随机密码落盘（0600），管理员从文件读取。
	adminUser := envOr("ADMIN_USERNAME", "admin")
	adminPassword := os.Getenv("ADMIN_PASSWORD")
	if adminPassword == "" {
		if generated, gerr := ensureGeneratedAdminPassword(); gerr == nil && generated != "" {
			adminPassword = generated
			log.Info("admin initial password generated (no ADMIN_PASSWORD configured); read /var/lib/kvmcloud/admin-password (0600)")
		} else {
			log.Warn("admin initial password unavailable (ADMIN_PASSWORD empty and generation failed)", "err", gerr)
		}
	}
	if err := core.BootstrapAdmin(ctx, adminUser, adminPassword); err != nil {
		log.Warn("admin bootstrap skipped", "err", err)
	} else if adminPassword != "" {
		log.Info("admin bootstrap ensured", "username", adminUser)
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
	log.Info("core api mounted", "install_token_issuer_enabled", false)
	return core, nil
}
