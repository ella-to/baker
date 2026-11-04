package baker

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/netip"
	"strings"
)

type Meta struct {
	Static struct {
		Domain  string
		Path    string
		Headers map[string]string
	}
}

type Container struct {
	Id         string
	ConfigPath string
	Addr       netip.AddrPort
	Meta       Meta
}

type Endpoint struct {
	Domain string `json:"domain"`
	Path   string `json:"path"`
	Rules  []Rule `json:"rules"`
}

func (e *Endpoint) getHashKey() string {
	var sb strings.Builder

	sb.WriteString(e.Domain)
	sb.WriteString(e.Path)

	return sb.String()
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

	// handlers[i] serves requests routed to Containers[i]; see
	// Server.buildHandler.
	handlers []http.Handler
}

type Driver interface {
	Add(*Container)
	Remove(*Container)
}
