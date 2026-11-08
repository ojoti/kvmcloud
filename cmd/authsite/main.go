// kvmcloud-auth 授权站服务。
//
// 部署：auth.kvm.mianyun.cloud（单机，nginx 反代到 127.0.0.1:27500）。
//
// 职责：
//  1. 安装器申请授权码（/api/install/issue）—— 主控安装时自动调用；
//  2. 用户面板（/app/）—— 登录后绑定账户名、改密码、绑定邮箱（SMTP 验证）；
//  3. 管理后台（AUTHSITE_ADMIN_PATH，随机 20 位路径）—— 查看/启停/备注。
//
// 配置全部来自环境变量（见 deploy/authsite.env.example）；不含任何硬编码凭据。
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
)

var (
	version = "dev"
	commit  = "none"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(log)

	if len(os.Args) > 1 && (os.Args[1] == "--version" || os.Args[1] == "-version") {
		fmt.Printf("kvmcloud-auth %s (commit %s)\n", version, commit)
		return
	}
	// 首次启动生成配置文件模板（运维参考），不覆盖已有文件。
	if len(os.Args) > 1 && os.Args[1] == "init" {
		if err := writeEnvTemplate(); err != nil {
			log.Error("write env template", "err", err)
			os.Exit(1)
		}
		return
	}

	cfg := loadConfig()
	store, err := OpenStore(cfg.DataFile)
	if err != nil {
		log.Error("open license store", "path", cfg.DataFile, "err", err)
		os.Exit(1)
	}
	mailer := pickMailer(log)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	srv := NewServer(cfg, store, mailer, log)
	go srv.sessions.gc(ctx)

	go func() {
		<-ctx.Done()
		log.Info("shutting down")
	}()

	if err := srv.ListenAndServe(); err != nil {
		log.Error("listen", "addr", cfg.Addr, "err", err)
		os.Exit(1)
	}
}

// pickMailer 有 SMTP 配置就用真实发信，否则退化为日志桩（站点仍可用，只是发不出邮件）。
func pickMailer(log *slog.Logger) Mailer {
	m := NewSMTPMailerFromEnv()
	if m.Configured() {
		log.Info("smtp configured", "host", m.Host, "port", m.Port, "from", m.From)
		return m
	}
	log.Warn("smtp not configured; verification mails will fail")
	return &LogMailer{Log: log}
}

// writeEnvTemplate 输出配置模板到当前目录（不覆盖）。
func writeEnvTemplate() error {
	const name = "authsite.env.example"
	if _, err := os.Stat(name); err == nil {
		return fmt.Errorf("%s 已存在，未覆盖", name)
	}
	body := `# kvmcloud-auth 授权站配置（0600）
AUTHSITE_ADDR=127.0.0.1:27500
AUTHSITE_DATA=/var/lib/kvmcloud-auth/licenses.json
AUTHSITE_WEB=/opt/kvmcloud-auth/web

# 管理后台路径（随机 20 位以上，避免被扫描发现）
AUTHSITE_ADMIN_PATH=/admin-CHANGE-ME-20CHARS
# 管理后台密码（HTTP Basic）
AUTHSITE_ADMIN_PASSWORD=CHANGE-ME

# 安装器申请授权码所需的令牌（与主控安装器共用；留空则不校验，仅限内网）
AUTHSITE_INSTALL_TOKEN=

# 会话 Cookie 是否只在 HTTPS 下发送（本机 http 调试时设 false）
AUTHSITE_COOKIE_SECURE=true

# SMTP（QQ 邮箱 465 隐式 TLS）
SMTP_HOST=smtp.qq.com
SMTP_PORT=465
SMTP_USER=
SMTP_PASS=
SMTP_FROM=
SMTP_FROM_NAME=KVMCloud 授权中心
`
	f, err := os.OpenFile(filepath.Clean(name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.WriteString(body)
	return err
}
