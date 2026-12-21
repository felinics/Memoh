package redis_test

import (
	"bufio"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// startRESPHandlerServer starts a loopback RESP server that tracks accepted connections
// and waits for all accept/serve goroutines to exit during t.Cleanup.
// Returning an empty string from handler falls back to standard HELLO, PING, and +OK replies.
func startRESPHandlerServer(t *testing.T, handler func(args []string) string) string {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fake RESP server: %v", err)
	}

	var (
		mu     sync.Mutex
		closed bool
		conns  = make(map[net.Conn]struct{})
		wg     sync.WaitGroup
	)
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		closed = true
		active := make([]net.Conn, 0, len(conns))
		for c := range conns {
			active = append(active, c)
		}
		mu.Unlock()
		for _, c := range active {
			_ = c.Close()
		}
		wg.Wait()
	})

	wg.Go(func() {
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			mu.Lock()
			if closed {
				mu.Unlock()
				_ = conn.Close()
				return
			}
			conns[conn] = struct{}{}
			mu.Unlock()
			wg.Go(func() {
				defer func() {
					mu.Lock()
					delete(conns, conn)
					mu.Unlock()
					_ = conn.Close()
				}()
				serveRESPConn(conn, handler)
			})
		}
	})
	return ln.Addr().String()
}

func serveRESPConn(c net.Conn, handler func(args []string) string) {
	r := bufio.NewReader(c)
	for {
		args, err := readRESPCommand(r)
		if err != nil {
			return
		}
		if len(args) == 0 {
			continue
		}
		var reply string
		if handler != nil {
			reply = handler(args)
		}
		if reply == "" {
			switch strings.ToUpper(args[0]) {
			case "HELLO":
				reply = "%2\r\n$5\r\nproto\r\n:3\r\n$7\r\nversion\r\n$5\r\n8.0.0\r\n"
			case "PING":
				reply = "+PONG\r\n"
			default:
				reply = "+OK\r\n"
			}
		}
		if _, wErr := c.Write([]byte(reply)); wErr != nil {
			return
		}
	}
}

func readRESPCommand(r *bufio.Reader) ([]string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	line = strings.TrimSpace(line)
	if !strings.HasPrefix(line, "*") {
		return strings.Fields(line), nil
	}
	count, err := strconv.Atoi(line[1:])
	if err != nil || count < 0 {
		return nil, io.EOF
	}
	args := make([]string, count)
	for i := range count {
		hdr, hErr := r.ReadString('\n')
		if hErr != nil || !strings.HasPrefix(hdr, "$") {
			return nil, io.EOF
		}
		n, convErr := strconv.Atoi(strings.TrimSpace(hdr[1:]))
		if convErr != nil || n < 0 {
			return nil, io.EOF
		}
		buf := make([]byte, n+2)
		if _, fErr := io.ReadFull(r, buf); fErr != nil {
			return nil, fErr
		}
		args[i] = string(buf[:n])
	}
	return args, nil
}
