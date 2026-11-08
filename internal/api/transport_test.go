package api

import "testing"

func TestValidateLoopbackHTTPAddr(t *testing.T) {
	for _, addr := range []string{"127.0.0.1:8080", "[::1]:8080", "localhost:8080"} {
		if err := validateLoopbackHTTPAddr(addr); err != nil {
			t.Errorf("%s rejected: %v", addr, err)
		}
	}
	for _, addr := range []string{":8080", "0.0.0.0:8080", "192.0.2.4:8080", "control.example:8080"} {
		if err := validateLoopbackHTTPAddr(addr); err == nil {
			t.Errorf("%s accepted", addr)
		}
	}
}
