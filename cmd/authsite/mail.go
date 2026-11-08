package main

// 授权站 SMTP 发信（QQ 邮箱 465 隐式 TLS）。
//
// 只用标准库 net/smtp + tls；不引第三方依赖。
// 配置全部来自环境变量，绝不写入源码/日志：
//   SMTP_HOST / SMTP_PORT / SMTP_USER / SMTP_PASS / SMTP_FROM / SMTP_FROM_NAME

import (
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"log/slog"
	"net"
	"net/smtp"
	"strconv"
	"strings"
	"time"
)

// Mailer 发信接口（测试可注入桩）。
type Mailer interface {
	Send(to, subject, body string) error
	Configured() bool
}

// SMTPMailer 生产实现。
type SMTPMailer struct {
	Host     string
	Port     int
	User     string
	Pass     string
	From     string
	FromName string
	Timeout  time.Duration
}

// NewSMTPMailerFromEnv 从环境变量构造；缺关键项时返回一个"未配置"实现。
func NewSMTPMailerFromEnv() *SMTPMailer {
	port, _ := strconv.Atoi(envOr("SMTP_PORT", "465"))
	return &SMTPMailer{
		Host:     envOr("SMTP_HOST", ""),
		Port:     port,
		User:     envOr("SMTP_USER", ""),
		Pass:     envOr("SMTP_PASS", ""),
		From:     envOr("SMTP_FROM", ""),
		FromName: envOr("SMTP_FROM_NAME", "KVMCloud 授权中心"),
		Timeout:  30 * time.Second,
	}
}

func (m *SMTPMailer) Configured() bool {
	return m != nil && m.Host != "" && m.From != ""
}

// Send 隐式 TLS（465）发信。
func (m *SMTPMailer) Send(to, subject, body string) error {
	if !m.Configured() {
		return fmt.Errorf("smtp_not_configured")
	}
	addr := net.JoinHostPort(m.Host, strconv.Itoa(m.Port))
	dialer := &net.Dialer{Timeout: m.Timeout}
	// 465 是隐式 TLS：先建 TLS 再说话。
	conn, err := tls.DialWithDialer(dialer, "tcp", addr, &tls.Config{
		ServerName: m.Host,
		MinVersion: tls.VersionTLS12,
	})
	if err != nil {
		return fmt.Errorf("连接 SMTP 失败: %w", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(m.Timeout))

	c, err := smtp.NewClient(conn, m.Host)
	if err != nil {
		return fmt.Errorf("SMTP 握手失败: %w", err)
	}
	defer c.Close()

	if m.User != "" {
		if ok, _ := c.Extension("AUTH"); ok {
			if err := c.Auth(smtp.PlainAuth("", m.User, m.Pass, m.Host)); err != nil {
				return fmt.Errorf("SMTP 认证失败: %w", err)
			}
		}
	}
	if err := c.Mail(m.From); err != nil {
		return fmt.Errorf("SMTP MAIL FROM 失败: %w", err)
	}
	if err := c.Rcpt(to); err != nil {
		return fmt.Errorf("SMTP RCPT TO 失败: %w", err)
	}
	w, err := c.Data()
	if err != nil {
		return fmt.Errorf("SMTP DATA 失败: %w", err)
	}
	msg := buildMessage(m.From, m.FromName, to, subject, body)
	if _, err := w.Write([]byte(msg)); err != nil {
		return fmt.Errorf("写入邮件正文失败: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("提交邮件失败: %w", err)
	}
	return c.Quit()
}

// buildMessage 组装 MIME 邮件（UTF-8 正文 + base64 编码头，避免中文乱码）。
func buildMessage(from, fromName, to, subject, body string) string {
	var b strings.Builder
	b.WriteString("From: ")
	if fromName != "" {
		b.WriteString(mimeEncode(fromName) + " ")
	}
	b.WriteString("<" + from + ">\r\n")
	b.WriteString("To: <" + to + ">\r\n")
	b.WriteString("Subject: " + mimeEncode(subject) + "\r\n")
	b.WriteString("MIME-Version: 1.0\r\n")
	b.WriteString("Content-Type: text/plain; charset=UTF-8\r\n")
	b.WriteString("Content-Transfer-Encoding: 8bit\r\n")
	b.WriteString("Date: " + time.Now().Format(time.RFC1123Z) + "\r\n")
	b.WriteString("\r\n")
	b.WriteString(strings.ReplaceAll(body, "\n", "\r\n"))
	return b.String()
}

// mimeEncode RFC 2047 base64 编码（中文主题/发件人名）。
func mimeEncode(s string) string {
	return "=?UTF-8?B?" + base64.StdEncoding.EncodeToString([]byte(s)) + "?="
}

// LogMailer 未配置 SMTP 时的兜底：不发送，只把内容记进日志（便于本地联调）。
type LogMailer struct{ Log *slog.Logger }

func (m *LogMailer) Configured() bool { return false }

func (m *LogMailer) Send(to, subject, body string) error {
	if m.Log != nil {
		m.Log.Warn("smtp not configured; mail suppressed",
			"to", to, "subject", subject)
	}
	return fmt.Errorf("smtp_not_configured")
}
