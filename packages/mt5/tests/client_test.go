package mt5_test

import (
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"portexa/mt5"
)

func TestInvalidConfigurationStopsBeforeDial(t *testing.T) {
	_, err := mt5.Fetch(t.Context(), mt5.Config{
		IPAddress: "broker.example", Port: 2085, Server: "Synthetic-MT5",
		Login: 1, Password: "synthetic-pw",
	})
	if !errors.Is(err, mt5.ErrConfig) {
		t.Fatalf("invalid address error = %v", err)
	}
}

func TestDialTimeoutDoesNotShrinkHandshakeRead(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	peerDone := make(chan struct{})
	go func() {
		defer close(peerDone)
		conn, acceptErr := listener.Accept()
		if acceptErr != nil {
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
		_, _ = io.CopyN(io.Discard, conn, 16)
		// Sleep longer than DialTimeout (50ms) to verify post-connect handshake keeps caller deadline.
		time.Sleep(120 * time.Millisecond)
	}()

	addr := listener.Addr().(*net.TCPAddr)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	started := time.Now()
	_, err = mt5.FetchWithOptions(ctx, mt5.Config{
		IPAddress: "127.0.0.1",
		Port:      addr.Port,
		Server:    "Synthetic-MT5",
		Login:     1001,
		Password:  "synthetic-pw",
	}, mt5.SnapshotOptions{
		DialTimeout:     50 * time.Millisecond,
		DisableFallback: true,
	})
	<-peerDone

	if cls := mt5.NetErrorClass(err); cls == mt5.NetErrDialTimeout || cls == mt5.NetErrReadTimeout {
		t.Fatalf("DialTimeout leaked into post-connect handshake (class=%s elapsed=%v err=%v)", cls, time.Since(started), err)
	}
	if time.Since(started) < 100*time.Millisecond {
		t.Fatalf("expected handshake read to wait until peer close (~120ms), returned in %v (%v)", time.Since(started), err)
	}
}
