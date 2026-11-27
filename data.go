package baker

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/netip"
)

type Meta struct {
	Static struct {
		Domain  string
		Path    string
		Headers map[string]string
	}
}

type Container struct {
	Id string
	// Name is a human readable name (e.g. the docker container name). It is
	// only used for logging.
	Name       string
	ConfigPath string
	Addr       netip.AddrPort
	Meta       Meta
}

// shortID truncates a container id the way `docker ps` displays it.
func shortID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// logAttrs identifies a container in log lines.
func (c *Container) logAttrs() []any {
	return []any{"container", c.Name, "container_id", shortID(c.Id), "addr", c.Addr.String()}
}

type Endpoint struct {
	Domain string `json:"domain"`
	Path   string `json:"path"`
	Rules  []Rule `json:"rules"`
}

func (e *Endpoint) getHashKey() string {
	return e.Domain + e.Path
}

// equal reports whether two endpoints describe the same route and rules.
func (e *Endpoint) equal(o *Endpoint) bool {
	if e.Domain != o.Domain || e.Path != o.Path || len(e.Rules) != len(o.Rules) {
		return false
	}
	for i := range e.Rules {
		if e.Rules[i].Type != o.Rules[i].Type || !bytes.Equal(e.Rules[i].Args, o.Rules[i].Args) {
			return false
		}
	}
	return true
}

type Rule struct {
	Type string          `json:"type"`
	Args json.RawMessage `json:"args"`
}

type Config struct {
	Endpoints []Endpoint `json:"endpoints"`
}

type Service struct {
	Containers []*Container
	Endpoint   *Endpoint

	// pattern is the precomputed "domain+path" label for RouteInfo so the
	// request hot path never allocates a concatenated string.
	pattern string

	// handlers[i] serves requests routed to Containers[i]; see
	// Server.buildHandler.
	handlers []http.Handler
}

type Driver interface {
	Add(*Container)
	Remove(*Container)
}
