package driver_test

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ella.to/baker"
	"ella.to/baker/driver"
	"ella.to/baker/internal/httpclient"
)

// fakeDocker is a scriptable Docker API: container inspect payloads and the
// running list can be changed at any time, and every /events subscription gets
// its own pipe so tests can push events or drop the stream.
type fakeDocker struct {
	mu         sync.Mutex
	containers map[string]string // id -> inspect JSON
	running    []string
	streams    chan *io.PipeWriter
}

func newFakeDocker() *fakeDocker {
	return &fakeDocker{
		containers: map[string]string{},
		streams:    make(chan *io.PipeWriter, 16),
	}
}

func (f *fakeDocker) setContainer(id, ip string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.containers[id] = fmt.Sprintf(`{
		"Id": %q,
		"Config": {"Labels": {
			"baker.enable": "true",
			"baker.network": "baker_net",
			"baker.service.port": "8080",
			"baker.service.ping": "/config"
		}},
		"NetworkSettings": {"Networks": {"baker_net": {"IPAddress": %q}}}
	}`, id, ip)
}

func (f *fakeDocker) setRunning(ids ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.running = ids
}

func (f *fakeDocker) getter() httpclient.Getter {
	return httpclient.GetterFunc(func(ctx context.Context, url string) (io.ReadCloser, int, error) {
		f.mu.Lock()
		defer f.mu.Unlock()

		switch {
		case strings.HasPrefix(url, "/events"):
			pr, pw := io.Pipe()
			go func() {
				<-ctx.Done()
				pw.CloseWithError(ctx.Err())
			}()
			f.streams <- pw
			return pr, 200, nil
		case url == "/containers/json":
			parts := make([]string, 0, len(f.running))
			for _, id := range f.running {
				parts = append(parts, fmt.Sprintf(`{"Id":%q,"State":"running"}`, id))
			}
			return io.NopCloser(strings.NewReader("[" + strings.Join(parts, ",") + "]")), 200, nil
		case strings.HasPrefix(url, "/containers/"):
			id := strings.TrimSuffix(strings.TrimPrefix(url, "/containers/"), "/json")
			if body, ok := f.containers[id]; ok {
				return io.NopCloser(strings.NewReader(body)), 200, nil
			}
			return io.NopCloser(strings.NewReader(`{"message":"no such container"}`)), 404, nil
		}
		return io.NopCloser(strings.NewReader(`{}`)), 404, nil
	})
}

func (f *fakeDocker) nextStream(t *testing.T) *io.PipeWriter {
	t.Helper()
	select {
	case pw := <-f.streams:
		return pw
	case <-time.After(5 * time.Second):
		t.Fatal("driver never subscribed to /events")
		return nil
	}
}

// stateDriver tracks the current set of registered containers.
type stateDriver struct {
	mu    sync.Mutex
	state map[string]*baker.Container
}

func (d *stateDriver) Add(c *baker.Container) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.state[c.Id] = c
}

func (d *stateDriver) Remove(c *baker.Container) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.state, c.Id)
}

func (d *stateDriver) has(id string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, ok := d.state[id]
	return ok
}

func (d *stateDriver) addr(id string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if c, ok := d.state[id]; ok {
		return c.Addr.String()
	}
	return ""
}

func eventually(t *testing.T, cond func() bool, msg string) {
	t.Helper()
	require.Eventually(t, cond, 5*time.Second, 5*time.Millisecond, msg)
}

func writeEvent(t *testing.T, pw *io.PipeWriter, event string) {
	t.Helper()
	_, err := io.WriteString(pw, event+"\n")
	require.NoError(t, err)
}

// TestDockerEventsModernSchema reproduces the redeploy bug: Docker API v1.52+
// only sends Type/Action/Actor (no legacy status/id), so baker must use those
// fields to notice a newly started container without being restarted.
func TestDockerEventsModernSchema(t *testing.T) {
	fake := newFakeDocker()
	state := &stateDriver{state: map[string]*baker.Container{}}

	d := driver.NewDocker(fake.getter())
	d.RegisterDriver(state)
	t.Cleanup(d.Close)

	stream := fake.nextStream(t)

	// Redeploy: the new container starts...
	fake.setContainer("new", "172.18.0.5")
	fake.setRunning("new")
	writeEvent(t, stream, `{"Type":"container","Action":"start","Actor":{"ID":"new","Attributes":{}}}`)
	eventually(t, func() bool { return state.has("new") }, "new container was not registered from a modern start event")

	// ...and later dies.
	writeEvent(t, stream, `{"Type":"container","Action":"die","Actor":{"ID":"new","Attributes":{}}}`)
	eventually(t, func() bool { return !state.has("new") }, "container was not removed on die")
}

// TestDockerEventsLegacySchema keeps older daemons working.
func TestDockerEventsLegacySchema(t *testing.T) {
	fake := newFakeDocker()
	state := &stateDriver{state: map[string]*baker.Container{}}

	d := driver.NewDocker(fake.getter())
	d.RegisterDriver(state)
	t.Cleanup(d.Close)

	stream := fake.nextStream(t)
	fake.setContainer("old", "172.18.0.6")
	writeEvent(t, stream, `{"status":"start","id":"old"}`)
	eventually(t, func() bool { return state.has("old") }, "legacy start event ignored")
}

// TestDockerEventsNetworkConnect registers a container whose IP only becomes
// available once it is attached to the baker network.
func TestDockerEventsNetworkConnect(t *testing.T) {
	fake := newFakeDocker()
	state := &stateDriver{state: map[string]*baker.Container{}}

	d := driver.NewDocker(fake.getter())
	d.RegisterDriver(state)
	t.Cleanup(d.Close)

	stream := fake.nextStream(t)

	fake.setContainer("late", "") // started, but no IP yet
	writeEvent(t, stream, `{"Type":"container","Action":"start","Actor":{"ID":"late"}}`)

	fake.setContainer("late", "172.18.0.7")
	writeEvent(t, stream, `{"Type":"network","Action":"connect","Actor":{"ID":"netid","Attributes":{"container":"late","name":"baker_net"}}}`)
	eventually(t, func() bool { return state.addr("late") == "172.18.0.7:8080" }, "network connect did not register container")
}

// TestDockerEventsReconnect verifies that a dropped event stream is
// re-established, and that the resync picks up containers started and removes
// containers that died while baker was not listening.
func TestDockerEventsReconnect(t *testing.T) {
	fake := newFakeDocker()
	fake.setContainer("a", "172.18.0.2")
	fake.setRunning("a")
	state := &stateDriver{state: map[string]*baker.Container{}}

	d := driver.NewDocker(fake.getter())
	d.RegisterDriver(state)
	t.Cleanup(d.Close)

	stream := fake.nextStream(t)
	eventually(t, func() bool { return state.has("a") }, "initial sync did not register container")

	// While the stream is down, "a" is replaced by "b".
	fake.setContainer("b", "172.18.0.3")
	fake.setRunning("b")
	stream.Close() // EOF, e.g. the daemon restarted

	_ = fake.nextStream(t)
	eventually(t, func() bool { return state.has("b") && !state.has("a") }, "resync after reconnect did not reconcile containers")
}

// TestDockerEventsDecodeError makes sure a corrupt stream triggers a reconnect
// instead of spinning forever on the same decoder error.
func TestDockerEventsDecodeError(t *testing.T) {
	fake := newFakeDocker()
	state := &stateDriver{state: map[string]*baker.Container{}}

	d := driver.NewDocker(fake.getter())
	d.RegisterDriver(state)
	t.Cleanup(d.Close)

	stream := fake.nextStream(t)
	writeEvent(t, stream, `{not json`)

	second := fake.nextStream(t)
	fake.setContainer("c", "172.18.0.4")
	writeEvent(t, second, `{"Type":"container","Action":"start","Actor":{"ID":"c"}}`)
	eventually(t, func() bool { return state.has("c") }, "events after reconnect were not processed")
}
