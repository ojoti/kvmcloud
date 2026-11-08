package coreapi

import "testing"

func TestSetEnrollmentTransportValidatesAndNormalizesOrigins(t *testing.T) {
	tests := []struct {
		name, grpcAddr, httpURL, wantGRPC, wantHTTP string
	}{
		{
			name: "dns origins",
			grpcAddr: "Control.Example.com:9443", httpURL: "HTTPS://Control.Example.com/",
			wantGRPC: "control.example.com:9443", wantHTTP: "https://control.example.com",
		},
		{
			name: "ipv6 origins",
			grpcAddr: "[2001:db8::1]:9443", httpURL: "https://[2001:db8::1]:8443/",
			wantGRPC: "[2001:db8::1]:9443", wantHTTP: "https://[2001:db8::1]:8443",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := &API{}
			if err := a.SetEnrollmentTransport(tt.grpcAddr, tt.httpURL); err != nil {
				t.Fatal(err)
			}
			if a.publicGRPCAddr != tt.wantGRPC || a.publicHTTPURL != tt.wantHTTP || a.enrollmentTransportErr != nil {
				t.Fatalf("configured endpoints = %q %q error=%v", a.publicGRPCAddr, a.publicHTTPURL, a.enrollmentTransportErr)
			}
		})
	}
}

func TestSetEnrollmentTransportRejectsUnsafeOrAmbiguousValues(t *testing.T) {
	tests := []struct {
		name, grpcAddr, httpURL string
	}{
		{name: "missing grpc address", httpURL: "https://control.example.com"},
		{name: "missing https origin", grpcAddr: "control.example.com:9443"},
		{name: "grpc port missing", grpcAddr: "control.example.com", httpURL: "https://control.example.com"},
		{name: "grpc port zero", grpcAddr: "control.example.com:0", httpURL: "https://control.example.com"},
		{name: "grpc port out of range", grpcAddr: "control.example.com:65536", httpURL: "https://control.example.com"},
		{name: "grpc userinfo", grpcAddr: "user@control.example.com:9443", httpURL: "https://control.example.com"},
		{name: "grpc shell metacharacter", grpcAddr: "control.example.com;id:9443", httpURL: "https://control.example.com"},
		{name: "http scheme", grpcAddr: "control.example.com:9443", httpURL: "http://control.example.com"},
		{name: "http path", grpcAddr: "control.example.com:9443", httpURL: "https://control.example.com/api"},
		{name: "http query", grpcAddr: "control.example.com:9443", httpURL: "https://control.example.com?x=1"},
		{name: "http fragment", grpcAddr: "control.example.com:9443", httpURL: "https://control.example.com#frag"},
		{name: "http userinfo", grpcAddr: "control.example.com:9443", httpURL: "https://user@control.example.com"},
		{name: "http invalid port", grpcAddr: "control.example.com:9443", httpURL: "https://control.example.com:65536"},
		{name: "http shell metacharacter", grpcAddr: "control.example.com:9443", httpURL: "https://control.example.com;id"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := &API{}
			if err := a.SetEnrollmentTransport(tt.grpcAddr, tt.httpURL); err == nil {
				t.Fatal("invalid enrollment endpoints accepted")
			}
			if a.publicGRPCAddr != "" || a.publicHTTPURL != "" || a.enrollmentTransportErr == nil {
				t.Fatal("invalid endpoints remained configured")
			}
		})
	}
}
