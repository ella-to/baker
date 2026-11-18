package driver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"ella.to/baker"
	"ella.to/baker/internal/httpclient"
)

type Docker struct {
	driver baker.Driver
	getter httpclient.GetterFunc
	close  chan struct{}

	// known holds the ids of containers currently registered with the driver.
	// It is only accessed from the run goroutine.
	known map[string]struct{}
}

type Label struct {
	Enable  bool
	Network string
	Service struct {
		Port int
		Ping string

		Static struct {
			Domain  string
			Path    string
			Headers map[string]string
		}
	}
}

func parseLabels(labels map[string]string) (*Label, error) {
	var err error

	l := &Label{}

	for key, value := range labels {
		switch key {
		case "baker.enable":
			l.Enable = strings.ToLower(value) == "true"
		case "baker.network":
			l.Network = value
		case "baker.service.port":
			l.Service.Port, err = strconv.Atoi(value)
			if err != nil {
				return nil, fmt.Errorf("failed to parse port because %s", err)
			}

		case "baker.service.ping":
			l.Service.Ping = value
		case "baker.service.static.domain":
			l.Service.Static.Domain = value
		case "baker.service.static.path":
			l.Service.Static.Path = value
		default:
			if strings.HasPrefix(key, "baker.service.static.headers.") {
				if l.Service.Static.Headers == nil {
					l.Service.Static.Headers = make(map[string]string)
				}
				l.Service.Static.Headers[strings.TrimPrefix(key, "baker.service.static.headers.")] = value
			}
		}
	}

	return l, nil
}

// errNotManaged is returned by loadContainerById for containers that baker
// should not route to (no "baker.enable=true" label). It is expected for most
// containers on a host, so it is logged at debug level only.
var errNotManaged = errors.New("container is not managed by baker")

// eventsPath subscribes to the Docker event stream, filtered server-side to the
// only events that affect routing:
//
//   - container start / die: a container came up or went away
//   - network connect / disconnect: a container's address on the baker network
//     appeared, changed or vanished (e.g. "docker network connect" after start)
var eventsPath = "/events?filters=" + url.QueryEscape(
	`{"type":["container","network"],"event":["start","die","connect","disconnect"]}`,
)

const (
	minReconnectDelay = 500 * time.Millisecond
	maxReconnectDelay = 30 * time.Second
)

func (d *Docker) loadContainerById(ctx context.Context, id string) (*baker.Container, error) {
	r, statusCode, err := d.getter(ctx, "/containers/"+id+"/json")
	if err != nil {
		return nil, err
	}
	defer r.Close()

	if statusCode >= 400 {
		return nil, fmt.Errorf("docker returned status %d inspecting container '%s'", statusCode, id)
	}

	payload := struct {
		Config struct {
			Labels map[string]string `json:"Labels"`
		} `json:"Config"`
		NetworkSettings struct {
			Networks map[string]struct {
				IPAddress string `json:"IPAddress"`
			} `json:"Networks"`
		} `json:"NetworkSettings"`
		ID   string `json:"Id"`
		Name string `json:"Name"`
	}{}

	err = json.NewDecoder(r).Decode(&payload)
	if err != nil {
		return nil, err
	}

	labels, err := parseLabels(payload.Config.Labels)
	if err != nil {
		return nil, fmt.Errorf("failed to parse labels for container '%s' because %s", id, err)
	}

	if !labels.Enable {
		return nil, errNotManaged
	}

	network, ok := payload.NetworkSettings.Networks[labels.Network]
	if !ok {
		return nil, fmt.Errorf("network '%s' not exists in labels", labels.Network)
	}

	// Without an IP the container is not reachable yet (for example it is
	// attached to the network after start). Registering it with an empty
	// address would only produce failing pings; the network "connect" event
	// will trigger a reload once the address is assigned.
	if network.IPAddress == "" {
		return nil, fmt.Errorf("container '%s' has no IP address on network '%s' yet", id, labels.Network)
	}

	addr, err := netip.ParseAddrPort(fmt.Sprintf("%s:%d", network.IPAddress, labels.Service.Port))
	if err != nil {
		return nil, fmt.Errorf("failed to parse address for container '%s' because %s", id, err)
	}

	slog.Debug("docker driver loaded container", "id", id, "addr", addr, "config", labels.Service.Ping)

	container := &baker.Container{
		Id:         id,
		Name:       strings.TrimPrefix(payload.Name, "/"),
		Addr:       addr,
		ConfigPath: labels.Service.Ping,
	}

	container.Meta.Static.Domain = labels.Service.Static.Domain
	container.Meta.Static.Path = labels.Service.Static.Path
	container.Meta.Static.Headers = labels.Service.Static.Headers

	return container, nil
}

// refreshContainer (re)loads a container and registers it with the driver. If
// the container is no longer routable (labels removed, network detached) but
// was previously registered, it is removed so traffic stops flowing to it.
func (d *Docker) refreshContainer(ctx context.Context, id string) {
	container, err := d.loadContainerById(ctx, id)
	if err != nil {
		if errors.Is(err, errNotManaged) {
			slog.Debug("docker driver skipped container", "id", id)
		} else if ctx.Err() == nil {
			slog.Warn("failed to load container", "id", id, "error", err)
		}

		if _, ok := d.known[id]; ok {
			d.removeContainer(id)
		}
		return
	}

	d.known[id] = struct{}{}
	d.driver.Add(container)
}

func (d *Docker) removeContainer(id string) {
	delete(d.known, id)
	d.driver.Remove(&baker.Container{Id: id})
}

// syncContainers reconciles the driver with the containers currently running.
// It is executed on startup and after every event stream reconnect, so any
// start/die events missed while disconnected are recovered.
func (d *Docker) syncContainers(ctx context.Context) error {
	r, statusCode, err := d.getter(ctx, "/containers/json")
	if err != nil {
		return fmt.Errorf("failed to list containers: %w", err)
	}
	defer r.Close()

	if statusCode >= 400 {
		return fmt.Errorf("failed to list containers: docker returned status %d", statusCode)
	}

	containers := []struct {
		ID    string `json:"Id"`
		State string `json:"State"`
	}{}

	if err := json.NewDecoder(r).Decode(&containers); err != nil {
		return fmt.Errorf("failed to decode containers: %w", err)
	}

	running := make(map[string]struct{}, len(containers))
	for _, c := range containers {
		if c.State != "running" {
			continue
		}
		running[c.ID] = struct{}{}

		slog.Debug("docker driver found running container", "id", c.ID)
		d.refreshContainer(ctx, c.ID)
	}

	for id := range d.known {
		if _, ok := running[id]; !ok {
			slog.Debug("docker driver removing vanished container", "id", id)
			d.removeContainer(id)
		}
	}

	return nil
}

// dockerEvent understands both the current event schema (Type/Action/Actor)
// and the legacy one (status/id). The legacy fields were deprecated in Docker
// API v1.22 and are no longer sent at all from API v1.52 (Docker Engine 29),
// so relying on them alone means no future events are ever seen.
type dockerEvent struct {
	Type   string `json:"Type"`
	Action string `json:"Action"`
	Actor  struct {
		ID         string            `json:"ID"`
		Attributes map[string]string `json:"Attributes"`
	} `json:"Actor"`

	// Legacy fields
	Status string `json:"status"`
	ID     string `json:"id"`
}

// containerEvent normalizes an event into the affected container id and action.
func (e *dockerEvent) containerEvent() (id string, action string, ok bool) {
	action = e.Action
	if action == "" {
		action = e.Status
	}

	switch e.Type {
	case "network":
		// For network events the actor is the network; the container is an attribute.
		return e.Actor.Attributes["container"], action, e.Actor.Attributes["container"] != ""
	case "container", "":
		id = e.Actor.ID
		if id == "" {
			id = e.ID
		}
		return id, action, id != ""
	default:
		return "", "", false
	}
}

// watchEvents consumes the event stream until it fails or ctx is canceled.
func (d *Docker) watchEvents(ctx context.Context, r io.Reader) error {
	decoder := json.NewDecoder(r)

	for {
		var event dockerEvent
		if err := decoder.Decode(&event); err != nil {
			// A json.Decoder cannot recover after an error, so the stream has to
			// be re-established. That also covers io.EOF (daemon restarted, the
			// connection dropped, ...).
			return err
		}

		id, action, ok := event.containerEvent()
		if !ok {
			continue
		}

		slog.Debug("docker driver received event", "type", event.Type, "id", id, "action", action)

		switch action {
		case "die":
			if _, ok := d.known[id]; ok {
				d.removeContainer(id)
			}
		case "start", "connect", "disconnect":
			d.refreshContainer(ctx, id)
		}
	}
}

func (d *Docker) run() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-d.close
		cancel()
	}()

	delay := minReconnectDelay

	for ctx.Err() == nil {
		// Subscribe before listing so that nothing happening between the list
		// and the subscription is lost; events that race with the list are
		// applied afterwards and are idempotent.
		stream, statusCode, err := d.getter(ctx, eventsPath)
		if err == nil && statusCode >= 400 {
			stream.Close()
			err = fmt.Errorf("docker returned status %d", statusCode)
		}
		if err != nil && ctx.Err() == nil {
			slog.Error("failed to subscribe to docker events", "error", err)
		}

		if syncErr := d.syncContainers(ctx); syncErr != nil && ctx.Err() == nil {
			slog.Error("failed to sync docker containers", "error", syncErr)
		}

		if err == nil {
			started := time.Now()
			err = d.watchEvents(ctx, stream)
			stream.Close()

			if ctx.Err() != nil {
				return
			}
			slog.Warn("docker event stream ended, reconnecting", "error", err)

			// The stream was healthy for a while: reconnect quickly.
			if time.Since(started) > maxReconnectDelay {
				delay = minReconnectDelay
			}
		}

		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}

		delay = min(delay*2, maxReconnectDelay)
	}
}

func (d *Docker) Close() {
	close(d.close)
}

func (d *Docker) RegisterDriver(driver baker.Driver) {
	if d.driver != nil {
		panic("driver already registered")
	}

	d.driver = driver
	go d.run()
}

func NewDocker(getter httpclient.Getter) *Docker {
	return &Docker{
		getter: getter.Get,
		close:  make(chan struct{}),
		known:  make(map[string]struct{}),
	}
}
