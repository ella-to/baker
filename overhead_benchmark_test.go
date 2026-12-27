package baker_test

import (
	"bufio"
	"bytes"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"ella.to/baker"
	bakerotel "ella.to/baker/internal/otel"
)

// BenchmarkProxyOverhead measures what baker itself costs per request. The
// client and the backend are raw TCP loops that do not allocate, so ns/op,
// B/op and allocs/op belong to baker and its net/http server and transport.
//
//   - plain: the bare baker.Server
//   - full:  the handler stack cmd/baker serves (access log to a file +
//     OpenTelemetry instrumentation, without exporters)
//   - otel-disabled: the same stack with ELLA_OTEL_DISABLED=true
func BenchmarkProxyOverhead(b *testing.B) {
	logFile, err := os.OpenFile(filepath.Join(b.TempDir(), "access.log"), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		b.Fatal(err)
	}
	defer logFile.Close()

	stacks := []struct {
		name string
		wrap func(http.Handler) http.Handler
	}{
		{"plain", func(h http.Handler) http.Handler { return h }},
		{"full", func(h http.Handler) http.Handler {
			return baker.AccessLog(logFile)(bakerotel.NewHandler(h))
		}},
		{"otel-disabled", func(h http.Handler) http.Handler {
			return baker.AccessLog(logFile)(bakerotel.NewDisabledHandler(h))
		}},
	}
	for _, st := range stacks {
		for _, size := range []int{2, 16 << 10} {
			b.Run(fmt.Sprintf("%s/body=%d", st.name, size), func(b *testing.B) {
				benchmarkOverhead(b, st.wrap, size)
			})
		}
	}
}

func benchmarkOverhead(b *testing.B, wrap func(http.Handler) http.Handler, bodySize int) {
	const domain = "raw.example.com"
	quietLogs(b)

	srv := baker.NewServer(baker.WithPingDuration(time.Hour))
	b.Cleanup(srv.Close)
	var driver baker.Driver
	srv.RegisterDriver(func(d baker.Driver) { driver = d })
	driver.Add(staticContainer(b, "raw-1", domain, "/*", rawBackend(b, bodySize)))
	waitForDomain(b, srv, domain)

	front := httptest.NewServer(wrap(srv))
	b.Cleanup(front.Close)

	request := []byte("GET /api/v1/users?active=true HTTP/1.1\r\nHost: " + domain + "\r\n" +
		"User-Agent: Mozilla/5.0 (X11; Linux x86_64)\r\nAccept: */*\r\n" +
		"Accept-Encoding: gzip, deflate, br\r\nAccept-Language: en-US,en;q=0.9\r\n" +
		"Cookie: session=0123456789abcdef\r\n\r\n")

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		conn, err := net.Dial("tcp", front.Listener.Addr().String())
		if err != nil {
			b.Error(err)
			return
		}
		defer conn.Close()
		br := bufio.NewReaderSize(conn, 32<<10)
		for pb.Next() {
			if _, err := conn.Write(request); err != nil {
				b.Error(err)
				return
			}
			status, err := skipHead(br)
			if err != nil || status != '2' {
				b.Errorf("status %cxx, err %v", status, err)
				return
			}
			if _, err := br.Discard(bodySize); err != nil {
				b.Error(err)
				return
			}
		}
	})
}

// skipHead consumes one HTTP/1.1 message head and returns the first digit of
// the status code (meaningless for requests).
func skipHead(br *bufio.Reader) (byte, error) {
	var status byte
	for first := true; ; first = false {
		line, err := br.ReadSlice('\n')
		if err != nil {
			return 0, err
		}
		if first && len(line) > 9 {
			status = line[9]
		}
		if len(line) <= 2 {
			return status, nil
		}
	}
}

// rawBackend answers every request on a keep-alive connection with a canned
// response and performs no per-request allocation.
func rawBackend(tb testing.TB, bodySize int) string {
	tb.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { ln.Close() })

	response := append([]byte("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\n"+
		"Date: Thu, 01 Jan 2026 00:00:00 GMT\r\nCache-Control: no-store\r\n"+
		fmt.Sprintf("Content-Length: %d\r\n\r\n", bodySize)), bytes.Repeat([]byte("x"), bodySize)...)

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				br := bufio.NewReader(conn)
				for {
					if _, err := skipHead(br); err != nil {
						return
					}
					if _, err := conn.Write(response); err != nil {
						return
					}
				}
			}()
		}
	}()
	return ln.Addr().String()
}
