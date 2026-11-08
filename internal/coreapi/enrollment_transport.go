package coreapi

import (
	"errors"
	"net"
	"net/url"
	"strconv"
	"strings"
)

var errEnrollmentTransportNotConfigured = errors.New("public enrollment endpoints are not configured")

// SetEnrollmentTransport configures the public endpoints embedded in generated
// Agent install commands. Invalid or missing values disable command issuance
// without taking the rest of the control-plane API offline.
func (a *API) SetEnrollmentTransport(grpcAddr, httpOrigin string) error {
	a.publicGRPCAddr = ""
	a.publicHTTPURL = ""
	a.enrollmentTransportErr = errEnrollmentTransportNotConfigured
	if grpcAddr == "" || httpOrigin == "" {
		return a.enrollmentTransportErr
	}

	addr, err := validateEnrollmentGRPCAddr(grpcAddr)
	if err != nil {
		a.enrollmentTransportErr = err
		return err
	}
	origin, err := validateEnrollmentHTTPOrigin(httpOrigin)
	if err != nil {
		a.enrollmentTransportErr = err
		return err
	}
	a.publicGRPCAddr = addr
	a.publicHTTPURL = origin
	a.enrollmentTransportErr = nil
	return nil
}

func validateEnrollmentGRPCAddr(raw string) (string, error) {
	if raw != strings.TrimSpace(raw) {
		return "", errors.New("CONTROL_PUBLIC_GRPC_ADDR must be a host:port address")
	}
	host, port, err := net.SplitHostPort(raw)
	if err != nil || !validEnrollmentHost(host) {
		return "", errors.New("CONTROL_PUBLIC_GRPC_ADDR must be a valid host:port address")
	}
	port, err = canonicalEnrollmentPort(port)
	if err != nil {
		return "", errors.New("CONTROL_PUBLIC_GRPC_ADDR port must be between 1 and 65535")
	}
	return net.JoinHostPort(strings.ToLower(host), port), nil
}

func validateEnrollmentHTTPOrigin(raw string) (string, error) {
	if raw != strings.TrimSpace(raw) || strings.ContainsAny(raw, "\\?#") {
		return "", errors.New("CONTROL_PUBLIC_HTTP_URL must be an HTTPS origin without path, query, or fragment")
	}
	u, err := url.Parse(raw)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Opaque != "" ||
		u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
		u.Path != "" && u.Path != "/" || u.RawPath != "" || u.Host == "" ||
		strings.HasSuffix(u.Host, ":") {
		return "", errors.New("CONTROL_PUBLIC_HTTP_URL must be an HTTPS origin without path, query, or fragment")
	}
	host := u.Hostname()
	if !validEnrollmentHost(host) {
		return "", errors.New("CONTROL_PUBLIC_HTTP_URL must contain a valid host")
	}
	authority := strings.ToLower(host)
	if strings.Contains(host, ":") {
		authority = "[" + strings.ToLower(host) + "]"
	}
	if port := u.Port(); port != "" {
		port, err = canonicalEnrollmentPort(port)
		if err != nil {
			return "", errors.New("CONTROL_PUBLIC_HTTP_URL port must be between 1 and 65535")
		}
		authority = net.JoinHostPort(strings.ToLower(host), port)
	}
	return "https://" + authority, nil
}

func validEnrollmentHost(host string) bool {
	if host == "" || strings.ContainsAny(host, " \t\r\n%/\\") {
		return false
	}
	if net.ParseIP(host) != nil {
		return true
	}
	if len(host) > 253 || strings.Contains(host, ":") {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 ||
			!isASCIIAlphaNumeric(label[0]) || !isASCIIAlphaNumeric(label[len(label)-1]) {
			return false
		}
		for i := 1; i < len(label)-1; i++ {
			c := label[i]
			if !isASCIIAlphaNumeric(c) && c != '-' {
				return false
			}
		}
	}
	return true
}

func isASCIIAlphaNumeric(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

func canonicalEnrollmentPort(port string) (string, error) {
	if port == "" {
		return "", errors.New("empty port")
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != port {
		return "", errors.New("invalid port")
	}
	return port, nil
}

func shellQuoteArg(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}
