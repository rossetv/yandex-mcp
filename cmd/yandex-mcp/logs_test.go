//go:build darwin || linux

package main

import (
	"bufio"
	"io"
	stdlog "log"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"testing"
)

// Write lets screen gather a log too.
func (s *screen) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.shown.Write(p)
}

// Go itself logs the first bytes a server sends unasked, so this has one do so.
func TestWhatAServerSendsUnaskedNeverReachesTheLog(t *testing.T) {
	before, writer, flags := slog.Default(), stdlog.Writer(), stdlog.Flags()
	t.Cleanup(func() {
		slog.SetDefault(before)
		stdlog.SetOutput(writer)
		stdlog.SetFlags(flags)
	})
	out := &screen{}
	setDefaultLog(slog.New(slog.NewTextHandler(out, nil)))

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		if _, err := http.ReadRequest(bufio.NewReader(conn)); err != nil {
			return
		}
		_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\nSECRET-unasked")
		_, _ = conn.Read(make([]byte, 1)) // until the client gives the connection up
	}()
	client := &http.Client{Transport: &http.Transport{}}
	res, err := client.Get("http://" + ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	out.waitFor(t, "unasked on an idle connection")
	if strings.Contains(out.text(), "SECRET") {
		t.Errorf("log: %s", out.text())
	}
	stdlog.Print("another line of the standard library")
	out.waitFor(t, "another line of the standard library")
}
