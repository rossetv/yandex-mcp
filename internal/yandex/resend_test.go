package yandex

import (
	"crypto/tls"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// refusingServer speaks just enough HTTP/2 to refuse the first request after reading it whole, which
// Go's transport answers by sending it again when it can, and to answer any later one with success.
func refusingServer(conn net.Conn, orders *atomic.Int32) {
	defer func() { _ = conn.Close() }()
	const data, headers, rstStream, settings, endStream, endHeaders, refusedStream = 0, 1, 3, 4, 1, 4, 7
	frame := func(kind, flags byte, stream uint32, payload ...byte) {
		h := []byte{0, 0, byte(len(payload)), kind, flags, 0, 0, 0, 0}
		binary.BigEndian.PutUint32(h[5:], stream)
		_, _ = conn.Write(append(h, payload...))
	}
	if _, err := io.ReadFull(conn, make([]byte, len("PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"))); err != nil {
		return
	}
	frame(settings, 0, 0)
	for {
		h := make([]byte, 9)
		if _, err := io.ReadFull(conn, h); err != nil {
			return
		}
		length := int64(h[0])<<16 | int64(h[1])<<8 | int64(h[2])
		if _, err := io.CopyN(io.Discard, conn, length); err != nil {
			return
		}
		kind, flags, stream := h[3], h[4], binary.BigEndian.Uint32(h[5:])
		switch {
		case kind == settings && flags&1 == 0:
			frame(settings, 1, 0)
		case (kind == data || kind == headers) && flags&endStream != 0:
			if orders.Add(1) == 1 {
				frame(rstStream, 0, stream, 0, 0, 0, refusedStream)
				continue
			}
			frame(headers, endStream|endHeaders, stream, 0x88) // :status 200
		}
	}
}

func TestAnOrderTheServerRefusesToProcessIsNotSentAgain(t *testing.T) {
	t.Parallel()
	certs := httptest.NewTLSServer(nil)
	t.Cleanup(certs.Close)
	l, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: certs.TLS.Certificates, NextProtos: []string{"h2"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	var orders atomic.Int32
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go refusingServer(conn, &orders)
		}
	}()

	c := New(testHost, WithBaseURL("https://"+l.Addr().String()), WithOrdering())
	transport := c.http.Transport.(*http.Transport)
	transport.TLSClientConfig = certs.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	transport.TLSClientConfig.ServerName = "example.com" // the name the test certificate is for
	err = c.do(as("a"), request{Method: http.MethodPost, Path: "/api/v1/orders", Token: layout.Token, Body: struct{}{}}, nil)
	if !isTransient(err) || orders.Load() != 1 {
		t.Fatalf("err=%v, the server got the order %d times", err, orders.Load())
	}
}
