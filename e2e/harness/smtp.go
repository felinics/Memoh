package harness

import (
	"bufio"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// StartSMTP listens on loopback TCP and returns a snapshot of received messages.
func StartSMTP(t *testing.T) (string, int, func() []string) {
	t.Helper()

	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen loopback SMTP: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	h, pStr, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatalf("split SMTP addr: %v", err)
	}
	pNum, err := strconv.Atoi(pStr)
	if err != nil {
		t.Fatalf("parse SMTP port: %v", err)
	}

	var (
		mu       sync.Mutex
		messages []string
	)
	go func() {
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			go serveSMTPConn(conn, &mu, &messages)
		}
	}()

	return h, pNum, func() []string {
		mu.Lock()
		defer mu.Unlock()
		cp := make([]string, len(messages))
		copy(cp, messages)
		return cp
	}
}

func serveSMTPConn(conn net.Conn, mu *sync.Mutex, messages *[]string) {
	defer func() { _ = conn.Close() }()
	r := bufio.NewReader(conn)
	_, _ = conn.Write([]byte("220 localhost ESMTP ready\r\n"))

	inData := false
	var buf strings.Builder
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		if inData {
			if line == ".\r\n" || line == ".\n" {
				inData = false
				recordSMTPMessage(mu, messages, &buf)
				_, _ = conn.Write([]byte("250 2.0.0 queued\r\n"))
				continue
			}
			buf.WriteString(strings.TrimPrefix(line, "."))
			continue
		}
		quit, startData := handleSMTPCommand(conn, strings.ToUpper(strings.TrimSpace(line)))
		if startData {
			inData = true
		}
		if quit {
			return
		}
	}
}

func recordSMTPMessage(mu *sync.Mutex, messages *[]string, buf *strings.Builder) {
	mu.Lock()
	*messages = append(*messages, buf.String())
	mu.Unlock()
	buf.Reset()
}

func handleSMTPCommand(conn net.Conn, upper string) (bool, bool) {
	switch {
	case strings.HasPrefix(upper, "EHLO"), strings.HasPrefix(upper, "HELO"):
		_, _ = conn.Write([]byte("250-localhost\r\n250 8BITMIME\r\n"))
	case strings.HasPrefix(upper, "MAIL FROM:"), strings.HasPrefix(upper, "RCPT TO:"), strings.HasPrefix(upper, "RSET"), strings.HasPrefix(upper, "NOOP"):
		_, _ = conn.Write([]byte("250 2.1.0 OK\r\n"))
	case upper == "DATA":
		_, _ = conn.Write([]byte("354 End data with <CR><LF>.<CR><LF>\r\n"))
		return false, true
	case strings.HasPrefix(upper, "QUIT"):
		_, _ = conn.Write([]byte("221 2.0.0 Bye\r\n"))
		return true, false
	default:
		_, _ = conn.Write([]byte("250 OK\r\n"))
	}
	return false, false
}
