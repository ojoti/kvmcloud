// kvmcloud-control 控制面：HTTP API + gRPC 注册/心跳 + 水位监控。
// 配置仅从环境变量读取（凭据不落盘）。
package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/kvm-cloud/platform/internal/api"
	"github.com/kvm-cloud/platform/internal/auth"
	"github.com/kvm-cloud/platform/internal/coreapi"
	"github.com/kvm-cloud/platform/internal/grpcserver"
	"github.com/kvm-cloud/platform/internal/monitor"
	"github.com/kvm-cloud/platform/internal/store"
	"github.com/kvm-cloud/platform/internal/tlsmgr"
	"github.com/kvm-cloud/platform/internal/updater"
)

var (
	version = "dev"
	commit  = "none"
)

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envFloat(key string, def float64) float64 {
	if v := os.Getenv(key); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			return f
		}
	}
	return def
}

func envDur(key string, def time.Duration) time.Duration {
	if v := os.Getenv(key); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return def
}

// validateDSN 校验并规范化数据库连接串，返回由解析结果重建的字符串。
//
// 安全边界：仅接受 postgres:// 或 postgresql:// scheme，且拒绝引用本地
// 文件系统的 TLS 参数（pgx 会按其路径读取文件，如 sslrootcert=/etc/shadow
// —— 连接串一旦被污染即成任意文件读取面）。
//
// 返回重建值而非原始输入：下游（store.New）拿到的是经 scheme/host 白名单
// 校验后重新拼装的连接串，原始环境变量字符串不再流入连接层。
func validateDSN(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", errors.New("DATABASE_URL 无法解析")
	}
	if u.Scheme != "postgres" && u.Scheme != "postgresql" {
		return "", errors.New("DATABASE_URL 必须是 postgres:// 或 postgresql://")
	}
	if u.Host == "" {
		return "", errors.New("DATABASE_URL 缺少主机地址")
	}
	q := u.Query()
	for _, p := range []string{"sslrootcert", "sslcert", "sslkey", "sslcrl", "sslcrldir"} {
		if v := q.Get(p); v != "" {
			// 相对路径不允许向上跳转（拒绝 ..）；绝对路径直接拒绝。
			if filepath.IsAbs(v) || strings.Contains(v, "..") {
				return "", fmt.Errorf("DATABASE_URL 的 %s 不允许绝对路径或路径跳转", p)
			}
		}
	}
	// 按白名单字段重建：scheme / 凭据 / 主机 / 路径 / 查询串。
	rebuilt := &url.URL{
		Scheme:   u.Scheme,
		User:     u.User,
		Host:     u.Host,
		Path:     u.Path,
		RawQuery: q.Encode(),
	}
	return rebuilt.String(), nil
}

// runPasswd passwd 子命令：重置控制台用户密码（bcrypt）+ 纪元自增（旧会话全失效）。
// 需 DATABASE_URL 与 REDIS_URL（coredb 直连属主连接，本机 root 执行）。
func runPasswd(username, password string) {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if len(password) < 8 {
		fmt.Fprintln(os.Stderr, "新密码至少 8 位")
		os.Exit(2)
	}
	dsn, err := validateDSN(os.Getenv("DATABASE_URL"))
	if err != nil {
		log.Error("DATABASE_URL invalid", "err", err)
		os.Exit(1)
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		log.Error("open db", "err", err)
		os.Exit(1)
	}
	defer db.Close()
	rOpts, rerr := goredis.ParseURL(envOr("REDIS_URL", "redis://127.0.0.1:6379"))
	if rerr != nil {
		log.Error("redis url", "err", rerr)
		os.Exit(1)
	}
	cache := coreapi.NewRedisCache(goredis.NewClient(rOpts))
	if err := coreapi.SetPassword(context.Background(), db, cache, username, password); err != nil {
		log.Error("passwd failed", "err", err)
		os.Exit(1)
	}
	log.Info("password updated (all sessions invalidated)", "username", username)
}

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(log)

	if len(os.Args) > 1 && (os.Args[1] == "--version" || os.Args[1] == "-version") {
		fmt.Printf("kvmcloud-control %s (commit %s)\n", version, commit)
		return
	}
	// passwd 子命令：重置控制台用户密码 + 纪元自增（旧会话全体失效）。
	// 恢复路径：管理员忘密码且丢静态令牌时，在主控本机执行即可。
	// v0.9.6（M-11）：推荐 `passwd <user>`（密码从 stdin 读）——
	// argv 形态会留在 shell history 与 /proc/<pid>/cmdline；argv 形态保留兼容。
	if len(os.Args) > 2 && os.Args[1] == "passwd" {
		password := ""
		if len(os.Args) > 3 {
			password = os.Args[3]
		} else {
			// stdin 模式：read -s 密码管道进入，不落 argv。
			raw, rerr := io.ReadAll(io.LimitReader(os.Stdin, 256))
			if rerr != nil {
				fmt.Fprintln(os.Stderr, "读取 stdin 失败:", rerr)
				os.Exit(2)
			}
			password = strings.TrimSpace(string(raw))
		}
		runPasswd(os.Args[2], password)
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "passwd" {
		fmt.Fprintln(os.Stderr, "usage: kvmcloud-control passwd <username> [new-password]")
		fmt.Fprintln(os.Stderr, "  推荐: echo -n '<new-password>' | kvmcloud-control passwd <username>   （不进 argv）")
		os.Exit(2)
	}

	rawDSN := os.Getenv("DATABASE_URL")
	if rawDSN == "" {
		log.Error("DATABASE_URL is required (e.g. postgres://user:pass@host:5432/kvmcloud)")
		os.Exit(1)
	}
	// 校验并重建连接串：下游只拿到白名单重建值，原始环境变量字符串不外流。
	dsn, err := validateDSN(rawDSN)
	if err != nil {
		log.Error("DATABASE_URL invalid", "err", err)
		os.Exit(1)
	}
	httpAddr := envOr("CONTROL_HTTP_ADDR", ":8080")
	grpcAddr := envOr("CONTROL_GRPC_ADDR", ":9443")

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	st, err := store.New(ctx, dsn)
	if err != nil {
		log.Error("connect database", "err", err)
		os.Exit(1)
	}
	defer st.Close()

	if err := st.Migrate(ctx); err != nil {
		log.Error("migrate database", "err", err)
		os.Exit(1)
	}
	log.Info("database ready", "version", version, "commit", commit)

	mon := monitor.New(st, monitor.Thresholds{
		Alert:              envFloat("OVERCOMMIT_ALERT_THRESHOLD", monitor.DefaultAlertThreshold),
		DiskFullProtection: envFloat("DISK_FULL_PROTECT_THRESHOLD", 0.95),
	}, log, envDur("MONITOR_INTERVAL", 10*time.Second))

	joinAuth := auth.NewValidator(func() *auth.JoinTokenConfig {
		cfg, err := auth.LoadFromEnv()
		if err != nil {
			log.Warn("join token not configured; node registration disabled until CONTROL_JOIN_TOKEN is set", "err", err)
			return nil
		}
		return cfg
	}())

	go mon.Run(ctx)

	// --- 本体自动更新：定时检测新版本，auto 模式后台自更新（失败自动回滚） ---
	selfUpdate, err := updater.FromEnv("control", version, "cloud-control.service", log)
	if err != nil {
		log.Warn("auto update disabled", "err", err)
	} else if selfUpdate != nil {
		go selfUpdate.Run(ctx)
		log.Info("auto updater enabled", "mode", "on", "channel", os.Getenv("KC_UPDATE_CHANNEL"))
	}

	// --- 新架构租户面（12 模块 + 镜像模块）：前置缺失时降级 legacy-only ---
	core, coreErr := mountCoreAPI(ctx, log)
	if coreErr != nil {
		log.Warn("core api disabled (legacy console keeps working)", "err", coreErr)
	}

	gs := grpcserver.New(st, mon, joinAuth, log)
	// core 节点表桥接：Agent 注册/心跳同步进 kvmcloud_core.nodes，
	// 否则 coreapi 建机调度永远找不到候选节点（409 capacity_unavailable）。
	if core != nil {
		gs.SetCoreNodeSyncer(core)
		// 心跳凭据校验（H-01）：节点 enroll 后强制，未 enroll 兼容放行。
		gs.SetCredentialValidator(core)
	}
	go func() {
		if err := gs.Listen(ctx, grpcAddr); err != nil {
			log.Error("grpc server", "err", err)
			stop()
		}
	}()
	go gs.Watchdog(ctx, envDur("NODE_STALE_AFTER", 90*time.Second), envDur("NODE_WATCHDOG_INTERVAL", 30*time.Second))

	hs := api.New(st, mon, log, version)
	if core != nil {
		hs.SetCoreAPI(core)
	} else if coreErr != nil {
		// 把降级原因带给 API 层：/healthz 与相关端点会明确报 503 + 原因，
		// 而不是让控制台拿到 404「no such api endpoint」无从排查。
		hs.SetCoreAPIError(coreErr.Error())
	}
	// --- 控制台隐身入口：CONTROL_UI_PREFIX 未配置时自动生成随机前缀并持久化
	// （控制台隐藏在 http://IP:<port>/<随机段>/ 后面，/ 与其它路径一律通用 404）。
	if p := resolveUIPrefix(log); p != "" {
		hs.SetUIPrefix(p)
	}

	// --- 内置 HTTPS（可选）：CONTROL_TLS_CERT/CONTROL_TLS_KEY 齐备则额外监听
	// CONTROL_HTTPS_ADDR（默认 :443）；否则回退控制台上次上传的证书。 ---
	// v0.9.6（H-02）：显式配置的 env 证书加载失败 → fail-closed 拒绝启动。
	// 静默降级 = 管理员以为在跑 HTTPS 实际全明文（口令/Bearer/私钥上传全裸奔）。
	tlsMgr, tlsErr := tlsmgr.FromEnv(log, tlsDataDir(), envOr("CONTROL_HTTPS_ADDR", ":443"))
	if tlsErr != nil {
		if envTLSRequested() {
			log.Error("env TLS certificate invalid; refusing to start (fail-closed, H-02)", "err", tlsErr)
			os.Exit(1)
		}
		log.Warn("builtin https disabled (no cert configured; UI upload can enable it later)", "err", tlsErr)
	} else {
		tlsMgr.LoadPersisted()
		// mgr 无条件注入：settings 上传端点是"零证书 → 有证书"的唯一入口，
		// 只在 Enabled 时注入会死锁（没证书 → 挂不上 mgr → 永远 409）。
		hs.SetTLSManager(tlsMgr)
		if core != nil {
			core.SetTLSManager(tlsMgr)
		}
		// 443 监听常驻：证书未就绪时握手被拒，就绪后（env 配置/上传/持久化
		// 恢复）新握手立即成功——上传即热生效，无需重启。
		go func() {
			if err := hs.ListenAndServeTLS(ctx, tlsMgr.HTTPSAddr()); err != nil {
				log.Error("https server", "err", err)
				stop()
			}
		}()
		// SIGHUP 触发 env 证书重载（acme.sh --reloadcmd 友好；无新端点/攻击面）。
		// upload 模式下 Reload 返回 ErrEnvMode，仅记日志。
		go func() {
			sig := make(chan os.Signal, 1)
			signal.Notify(sig, syscall.SIGHUP)
			for range sig {
				if err := tlsMgr.Reload(); err != nil {
					log.Warn("tls reload on SIGHUP", "err", err)
				}
			}
		}()
	}

	if err := hs.ListenAndServe(ctx, httpAddr); err != nil {
		log.Error("http server", "err", err)
		os.Exit(1)
	}
	log.Info("control plane stopped")
}

// tlsDataDir TLS 持久化目录：优先 KVCLOUD_DATA_DIR，退到 /var/lib/kvmcloud。
func tlsDataDir() string {
	if d := os.Getenv("KVCLOUD_DATA_DIR"); d != "" {
		return d
	}
	return "/var/lib/kvmcloud"
}

// envTLSRequested 管理员是否显式要求 env 证书（两个路径都非空）。
// 显式要求 + 加载失败 = 配置错误，fail-closed；从未配置 = 正常降级。
func envTLSRequested() bool {
	return os.Getenv("CONTROL_TLS_CERT") != "" && os.Getenv("CONTROL_TLS_KEY") != ""
}

// resolveUIPrefix 控制台隐身入口前缀：
//   - CONTROL_UI_PREFIX 显式配置 → 原样使用（api 层校验格式，非法忽略）；
//   - 未配置 → 自动生成 /kc-<8hex> 并持久化到 <data>/control-ui-path（0600），
//     重启沿用（持久化值不合法则重新生成；管理员可随时从该文件找回入口）。
//
// 显式空串 CONTROL_UI_PREFIX=off 关闭隐身（入口回到 / 直出）。
func resolveUIPrefix(log *slog.Logger) string {
	if v, ok := os.LookupEnv("CONTROL_UI_PREFIX"); ok {
		if v == "off" {
			log.Info("console hidden entry disabled (CONTROL_UI_PREFIX=off)")
			return ""
		}
		return v
	}
	dir := tlsDataDir()
	path := filepath.Join(dir, "control-ui-path")
	if b, err := os.ReadFile(path); err == nil {
		if p := strings.TrimSpace(string(b)); uiPrefixShape(p) {
			return p
		}
		log.Warn("persisted ui prefix invalid; regenerating", "file", path)
	}
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		log.Warn("ui prefix generation failed; console served at /", "err", err)
		return ""
	}
	p := "/kc-" + hex.EncodeToString(b)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		log.Warn("ui prefix not persisted (still active this boot)", "err", err)
		return p
	}
	if err := os.WriteFile(path, []byte(p), 0o600); err != nil {
		log.Warn("ui prefix not persisted (still active this boot)", "err", err)
		return p
	}
	log.Info("console hidden entry generated", "persisted", path)
	return p
}

// uiPrefixShape 与 internal/api 的 uiPrefixOK 同形（避免 cmd 依赖 internal 包循环）。
func uiPrefixShape(p string) bool {
	if len(p) < 3+8 || len(p) > 64 {
		return false
	}
	if p[0] != '/' {
		return false
	}
	for _, c := range p[1:] {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '-' && c != '_' {
			return false
		}
	}
	return true
}
