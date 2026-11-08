package main

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
)

func controlTargetHost(target string) (string, error) {
	host, port, err := net.SplitHostPort(target)
	if err != nil || host == "" {
		return "", fmt.Errorf("control address must be host:port")
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return "", fmt.Errorf("control address port must be between 1 and 65535")
	}
	return strings.Trim(host, "[]"), nil
}

func isLoopbackControlTarget(target string) bool {
	host, err := controlTargetHost(target)
	if err != nil {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func controlTLSConfig(caFile, serverName string) (*tls.Config, error) {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: serverName}
	if caFile == "" {
		return cfg, nil
	}
	if !filepath.IsAbs(caFile) {
		return nil, errors.New("AGENT_TLS_CA_CERT must be an absolute path")
	}
	roots, err := x509.SystemCertPool()
	if err != nil || roots == nil {
		roots = x509.NewCertPool()
	}
	pem, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("read AGENT_TLS_CA_CERT: %w", err)
	}
	if ok := roots.AppendCertsFromPEM(pem); !ok {
		return nil, errors.New("AGENT_TLS_CA_CERT contains no PEM certificates")
	}
	cfg.RootCAs = roots
	return cfg, nil
}

func grpcTransportCredentials(target, caFile, serverName string) (credentials.TransportCredentials, error) {
	if isLoopbackControlTarget(target) {
		return insecure.NewCredentials(), nil
	}
	if _, err := controlTargetHost(target); err != nil {
		return nil, err
	}
	cfg, err := controlTLSConfig(caFile, serverName)
	if err != nil {
		return nil, err
	}
	return credentials.NewTLS(cfg), nil
}

func newControlHTTPTransport(caFile, serverName string) (*http.Transport, error) {
	cfg, err := controlTLSConfig(caFile, serverName)
	if err != nil {
		return nil, err
	}
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return nil, errors.New("default HTTP transport is not configurable")
	}
	transport := base.Clone()
	transport.TLSClientConfig = cfg
	return transport, nil
}

func newControlHTTPClient(timeout time.Duration, transport *http.Transport) *http.Client {
	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func validateControlHTTPURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" ||
		u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return errors.New("CONTROL_HTTP_ADDR must be an origin URL without userinfo, path, query, or fragment")
	}
	if port := u.Port(); port != "" {
		p, convErr := strconv.Atoi(port)
		if convErr != nil || p < 1 || p > 65535 {
			return errors.New("CONTROL_HTTP_ADDR port must be between 1 and 65535")
		}
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return nil
	case "http":
		if strings.EqualFold(u.Hostname(), "localhost") {
			return nil
		}
		if ip := net.ParseIP(u.Hostname()); ip != nil && ip.IsLoopback() {
			return nil
		}
		return errors.New("remote Agent HTTP endpoint must use HTTPS")
	default:
		return errors.New("CONTROL_HTTP_ADDR must use http or https")
	}
}
