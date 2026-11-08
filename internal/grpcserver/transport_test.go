package grpcserver

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"testing"
	"time"
)

func TestLocalTLSListenerAllowsLocalPlainAndTLS(t *testing.T) {
	cert := testTransportCert(t)
	base, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listener := newLocalTLSListener(base, &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{"h2"}})
	defer listener.Close()

	accept := func() net.Conn {
		t.Helper()
		connCh := make(chan net.Conn, 1)
		errCh := make(chan error, 1)
		go func() {
			conn, err := listener.Accept()
			if err != nil {
				errCh <- err
				return
			}
			connCh <- conn
		}()
		select {
		case conn := <-connCh:
			return conn
		case err := <-errCh:
			t.Fatal(err)
			return nil
		case <-time.After(3 * time.Second):
			t.Fatal("accept timed out")
			return nil
		}
	}

	plain, err := net.Dial("tcp", base.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	// 先写后 accept：classify 在 Accept 返回前 Peek 首字节（gRPC 客户端
	// 连接后立即发 preface，与真实时序一致）。
	_, _ = plain.Write([]byte("local"))
	plainServer := accept()
	buf := make([]byte, 5)
	if _, err = plainServer.Read(buf); err != nil || string(buf) != "local" {
		t.Fatalf("loopback cleartext read = %q, %v", buf, err)
	}
	plain.Close()
	plainServer.Close()

	roots := x509.NewCertPool()
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	roots.AddCert(leaf)
	secure, err := tls.Dial("tcp", base.Addr().String(), &tls.Config{
		RootCAs: roots, ServerName: "localhost", MinVersion: tls.VersionTLS12,
	})
	if err != nil {
		t.Fatal(err)
	}
	secureServer := accept() // TLS 握手已在 Dial 内完成（ClientHello 0x16 触发 classify）
	_, _ = secure.Write([]byte("secure"))
	buf = make([]byte, 6)
	if _, err = secureServer.Read(buf); err != nil || string(buf) != "secure" {
		t.Fatalf("TLS read = %q, %v", buf, err)
	}
	secure.Close()
	secureServer.Close()
}

func TestLoopbackPeerCheck(t *testing.T) {
	if !isLoopbackRemoteAddr(&net.TCPAddr{IP: net.ParseIP("127.0.0.1")}) {
		t.Fatal("IPv4 loopback rejected")
	}
	if !isLoopbackRemoteAddr(&net.TCPAddr{IP: net.ParseIP("::1")}) {
		t.Fatal("IPv6 loopback rejected")
	}
	if isLoopbackRemoteAddr(&net.TCPAddr{IP: net.ParseIP("192.0.2.1")}) {
		t.Fatal("remote peer accepted as loopback")
	}
}

func TestRemoteCleartextIsRejected(t *testing.T) {
	base, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer base.Close()
	client, err := net.Dial("tcp", base.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	serverConn, err := base.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer serverConn.Close()
	_, _ = client.Write([]byte("P"))
	remote := &remoteAddrConn{Conn: serverConn, addr: &net.TCPAddr{IP: net.ParseIP("192.0.2.10"), Port: 50000}}
	listener := &localTLSListener{config: &tls.Config{}}
	if _, err = listener.classify(remote); err == nil {
		t.Fatal("remote cleartext connection was accepted")
	}
}

func testTransportCert(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "localhost"},
		DNSNames:     []string{"localhost"},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	return cert
}

type remoteAddrConn struct {
	net.Conn
	addr net.Addr
}

func (c *remoteAddrConn) RemoteAddr() net.Addr { return c.addr }
