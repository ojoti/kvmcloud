package grpcserver

import (
	"bufio"
	"crypto/tls"
	"errors"
	"net"
	"sync"
	"time"
)

const maxPendingHandshakes = 64

type acceptedConn struct {
	conn net.Conn
	err  error
}

// localTLSListener serves TLS to network peers and keeps cleartext gRPC limited
// to loopback for the all-in-one deployment. TLS terminates before grpc.Serve.
type localTLSListener struct {
	net.Listener
	config   *tls.Config
	accepted chan acceptedConn
	permits  chan struct{}
	done     chan struct{}
	once     sync.Once
}

func newLocalTLSListener(inner net.Listener, config *tls.Config) net.Listener {
	l := &localTLSListener{
		Listener: inner,
		config:   config,
		accepted: make(chan acceptedConn, maxPendingHandshakes),
		permits:  make(chan struct{}, maxPendingHandshakes),
		done:     make(chan struct{}),
	}
	go l.acceptLoop()
	return l
}

func (l *localTLSListener) acceptLoop() {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			select {
			case l.accepted <- acceptedConn{err: err}:
			case <-l.done:
			}
			return
		}
		select {
		case l.permits <- struct{}{}:
			go func(conn net.Conn) {
				defer func() { <-l.permits }()
				accepted, err := l.classify(conn)
				if err != nil {
					_ = conn.Close()
					return
				}
				select {
				case l.accepted <- acceptedConn{conn: accepted}:
				case <-l.done:
					_ = accepted.Close()
				}
			}(conn)
		default:
			_ = conn.Close()
		}
	}
}

func (l *localTLSListener) classify(conn net.Conn) (net.Conn, error) {
	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		return nil, err
	}
	reader := bufio.NewReader(conn)
	first, err := reader.Peek(1)
	if err != nil {
		return nil, err
	}
	buffered := &bufferedConn{Conn: conn, reader: reader}
	if first[0] != 0x16 {
		if !isLoopbackRemoteAddr(conn.RemoteAddr()) {
			return nil, errors.New("cleartext gRPC is restricted to loopback")
		}
		if err = buffered.SetDeadline(time.Time{}); err != nil {
			return nil, err
		}
		return buffered, nil
	}
	tlsConn := tls.Server(buffered, l.config)
	if err = tlsConn.Handshake(); err != nil {
		return nil, err
	}
	if err = tlsConn.SetDeadline(time.Time{}); err != nil {
		return nil, err
	}
	return tlsConn, nil
}

func (l *localTLSListener) Accept() (net.Conn, error) {
	select {
	case result := <-l.accepted:
		return result.conn, result.err
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *localTLSListener) Close() error {
	var err error
	l.once.Do(func() {
		close(l.done)
		err = l.Listener.Close()
	})
	return err
}

func isLoopbackRemoteAddr(addr net.Addr) bool {
	tcp, ok := addr.(*net.TCPAddr)
	return ok && tcp.IP != nil && tcp.IP.IsLoopback()
}

type bufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.reader.Read(p) }
