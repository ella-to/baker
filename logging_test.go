package baker_test

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"ella.to/baker"
)

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func (s *syncBuffer) lines() []string {
	return strings.Split(strings.TrimRight(s.String(), "\n"), "\n")
}

// TestSteadyPingsAreQuiet verifies that repeated pings returning the same
// config produce no info-level logs after the initial registration.
func TestSteadyPingsAreQuiet(t *testing.T) {
	logs := &syncBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	container := createDummyContainer(t, &baker.Config{Endpoints: []baker.Endpoint{
		{Domain: "quiet.example.com", Path: "/a"},
		{Domain: "quiet.example.com", Path: "/b"},
	}})
	container.Name = "quiet-svc"

	srv := baker.NewServer(baker.WithPingDuration(20 * time.Millisecond))
	t.Cleanup(srv.Close)
	var driver baker.Driver
	srv.RegisterDriver(func(d baker.Driver) { driver = d })
	driver.Add(container)
	waitForDomain(t, srv, "quiet.example.com")

	time.Sleep(300 * time.Millisecond) // ~15 ping cycles

	counts := map[string]int{}
	for _, line := range logs.lines() {
		var rec struct {
			Msg       string `json:"msg"`
			Container string `json:"container"`
		}
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("bad log line %q: %v", line, err)
		}
		if rec.Container != "quiet-svc" {
			t.Errorf("log %q is missing the container name", line)
		}
		counts[rec.Msg]++
	}

	want := map[string]int{"container registered": 1, "route added": 2}
	if len(counts) != len(want) || counts["container registered"] != 1 || counts["route added"] != 2 {
		t.Fatalf("log messages = %v, want %v\n%s", counts, want, logs.String())
	}
}
