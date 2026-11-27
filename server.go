package baker

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math/rand/v2"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"ella.to/baker/internal/collection"
	"ella.to/baker/internal/httpclient"
	"ella.to/baker/internal/trie"
	"ella.to/baker/rule"
)

// maxPingFailures is the number of consecutive failed pings after which an
// unresponsive container is removed from the routing table.
const maxPingFailures = 3

// pingTimeout bounds each per-container config fetch during a ping cycle.
const pingTimeout = 2 * time.Second

type containerInfo struct {
	container *Container
	// routes holds every endpoint this container is currently serving, keyed
	// by Endpoint.getHashKey(). A container may serve several endpoints, and
	// the set is reconciled on every successful ping.
	routes    map[string]*Endpoint
	pingCount int64
}

// routingTable is an immutable snapshot of the domain -> path -> Service map.
// Readers load it atomically with zero lock contention across cores; mutations
// copy-on-write only the modified domain tries under Server.mu and publish a
// new snapshot.
type routingTable struct {
	domains map[string]*trie.Node[*Service]
}

type Server struct {
	bufferSize   int
	pingDuration time.Duration

	// mu serializes mutations to containersMap and domainsMap. The request hot
	// path reads the lock-free atomic snapshot in table without acquiring mu.
	mu            sync.Mutex
	containersMap map[string]*containerInfo       // containerID -> containerInfo
	domainsMap    map[string]*trie.Node[*Service] // mutable working copy; guarded by mu
	table         atomic.Pointer[routingTable]

	rules              map[string]rule.BuilderFunc
	middlewareCacheMap *collection.Map[rule.Middleware]
	proxies            *proxyFactory
	pingClient         httpclient.Getter
	runner             *ActionRunner
	close              chan struct{}
	isDebug            bool
}

var _ http.Handler = (*Server)(nil)

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	domain := r.Host
	path := r.URL.Path

	// Resolve the route lock-free via the atomic routing snapshot.
	container, service, handler := s.lookup(domain, path)
	if handler == nil {
		if slog.Default().Enabled(r.Context(), slog.LevelDebug) {
			slog.Debug("not found container", "domain", domain, "path", path)
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, "not found, domain: ")
		_, _ = io.WriteString(w, domain)
		_, _ = io.WriteString(w, ", path: ")
		_, _ = io.WriteString(w, path)
		return
	}

	if slog.Default().Enabled(r.Context(), slog.LevelDebug) {
		slog.Debug("found container", "container_id", container.Id, "domain", domain, "path", path)
	}

	// Surface the matched route pattern for any outer observability middleware
	// so metric cardinality stays bounded by registered routes, not raw URLs.
	ri := routeInfoFromContext(r.Context())
	if ri != nil {
		ri.Pattern = service.pattern
		ri.Container = container
	}

	// The handler is the endpoint's middleware chain wrapped around the
	// container's reverse proxy, prebuilt when the route was registered. It
	// handles plain HTTP and protocol upgrades (WebSocket) alike.
	if isUpgradeRequest(r) {
		w = upgradeResponseWriter{ResponseWriter: w}
	}
	handler.ServeHTTP(w, r)

	if ri != nil && !ri.upstreamStart.IsZero() {
		ri.upstreamTime = time.Since(ri.upstreamStart)
	}
}

func (s *Server) Close() {
	s.runner.Close()
	close(s.close)
}

func (s *Server) RegisterDriver(fn func(Driver)) {
	fn(s.runner)
}

// publishSnapshotLocked builds a new immutable routingTable sharing unchanged
// domain tries with the previous snapshot and cloning only domains in dirty.
func (s *Server) publishSnapshotLocked(dirty map[string]struct{}) {
	if len(dirty) == 0 {
		return
	}

	prev := s.table.Load()
	next := make(map[string]*trie.Node[*Service], len(s.domainsMap))
	for domain, tr := range s.domainsMap {
		if _, isDirty := dirty[domain]; !isDirty && prev != nil {
			if prevTr, ok := prev.domains[domain]; ok {
				next[domain] = prevTr
				continue
			}
		}
		next[domain] = tr.Clone()
	}

	s.table.Store(&routingTable{domains: next})
}

func (s *Server) publishSingleDomainLocked(domain string) {
	prev := s.table.Load()
	next := make(map[string]*trie.Node[*Service], len(s.domainsMap))
	for d, tr := range s.domainsMap {
		if d != domain && prev != nil {
			if prevTr, ok := prev.domains[d]; ok {
				next[d] = prevTr
				continue
			}
		}
		next[d] = tr.Clone()
	}

	s.table.Store(&routingTable{domains: next})
}

// buildHandler builds the request handler for one container on one endpoint:
// the endpoint's middlewares wrapped around the container's reverse proxy. It
// runs when a route is registered or its rules change, never per request.
func (s *Server) buildHandler(container *Container, endpoint *Endpoint) http.Handler {
	middlewares, err := s.getMiddlewares(endpoint)
	if err != nil {
		slog.Error("failed to build middlewares", "container_id", container.Id, "domain", endpoint.Domain, "path", endpoint.Path, "error", err)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "internal server error", http.StatusInternalServerError)
		})
	}

	return rule.Chain(s.proxies.forContainer(container), middlewares...)
}

func (s *Server) getMiddlewares(endpoint *Endpoint) ([]rule.Middleware, error) {
	if len(endpoint.Rules) == 0 {
		return rule.Empty, nil
	}

	middlewares := make([]rule.Middleware, 0, len(endpoint.Rules))

	for _, r := range endpoint.Rules {
		builder, ok := s.rules[r.Type]
		if !ok {
			return nil, fmt.Errorf("failed to find rule builder for %s", r.Type)
		}

		middleware, err := builder(r.Args)
		if err != nil {
			return nil, fmt.Errorf("failed to parse args for rule %s: %w", r.Type, err)
		}

		if middleware.IsCachable() {
			middleware = s.middlewareCacheMap.GetAndUpdate(endpoint.getHashKey(), func(old rule.Middleware, found bool) rule.Middleware {
				if found {
					return old.UpdateMiddleware(middleware)
				}

				return middleware.UpdateMiddleware(nil)
			})
		}

		middlewares = append(middlewares, middleware)
	}

	return middlewares, nil
}

// ruleTypes lists the rule names of an endpoint for logging.
func ruleTypes(rules []Rule) []string {
	types := make([]string, len(rules))
	for i := range rules {
		types[i] = rules[i].Type
	}
	return types
}

func (s *Server) pingContainers() {
	// Snapshot the containers under the lock, then release it before doing
	// any network I/O or further mutations.
	s.mu.Lock()
	dynamic := make([]*Container, 0, len(s.containersMap))
	static := make([]*Container, 0)
	for _, cInfo := range s.containersMap {
		// if a container has a static domain configuration, we don't need to ping it
		if cInfo.container.Meta.Static.Domain == "" {
			dynamic = append(dynamic, cInfo.container)
		} else {
			static = append(static, cInfo.container)
		}
	}
	s.mu.Unlock()

	// Re-assert static routes (idempotent).
	for _, c := range static {
		s.registerStaticContainer(c)
	}

	// ping all the dynamic containers concurrently
	for _, c := range dynamic {
		go s.pingContainer(c)
	}
}

// pingContainer fetches a container's config and reconciles its routes. Any
// failure counts towards maxPingFailures.
func (s *Server) pingContainer(c *Container) {
	url := fmt.Sprintf("http://%s%s", c.Addr, c.ConfigPath)

	ctx, cancel := context.WithTimeout(context.Background(), pingTimeout)
	defer cancel()

	rc, statusCode, err := s.pingClient.Get(ctx, url)
	if err != nil {
		s.recordPingFailure(c, url, fmt.Errorf("failed to call config endpoint: %w", err))
		return
	}
	defer rc.Close()

	if statusCode >= 400 {
		s.recordPingFailure(c, url, fmt.Errorf("config endpoint returned status %d", statusCode))
		return
	}

	config, err := s.parseConfig(rc)
	if err != nil {
		s.recordPingFailure(c, url, err)
		return
	}

	s.applyConfig(c, config.Endpoints)
}

func (s *Server) parseConfig(rc io.ReadCloser) (*Config, error) {
	config := &Config{}

	if s.isDebug {
		payload, err := io.ReadAll(rc)
		if err != nil {
			return nil, fmt.Errorf("failed to read config: %w", err)
		}

		slog.Debug("parsing config payload", "payload", string(payload))

		if err := json.Unmarshal(payload, config); err != nil {
			return nil, fmt.Errorf("failed to decode config: %w", err)
		}
	} else {
		if err := json.NewDecoder(rc).Decode(config); err != nil {
			return nil, fmt.Errorf("failed to decode config: %w", err)
		}
	}

	return config, nil
}

func (s *Server) addContainer(container *Container) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.addContainerLocked(container)
}

func (s *Server) addContainerLocked(container *Container) {
	if cInfo, ok := s.containersMap[container.Id]; ok {
		if sameContainer(cInfo.container, container) {
			// Duplicate add (for example a driver resync): nothing to do.
			return
		}

		// Same id but a different address or config (container restarted
		// with a new IP, labels changed, ...): replace it so no traffic is
		// sent to the stale address.
		slog.Info("container changed, re-registering", append(container.logAttrs(), "previous_addr", cInfo.container.Addr.String())...)
		s.removeContainerLocked(cInfo.container)
	}

	s.containersMap[container.Id] = &containerInfo{
		container: container,
		routes:    make(map[string]*Endpoint),
	}

	if container.Meta.Static.Domain != "" {
		slog.Info("container registered", append(container.logAttrs(), "mode", "static", "domain", container.Meta.Static.Domain, "path", container.Meta.Static.Path)...)
	} else {
		slog.Info("container registered", append(container.logAttrs(), "mode", "dynamic", "config_path", container.ConfigPath)...)
	}

	if container.Meta.Static.Domain != "" {
		s.registerStaticContainerLocked(container)
		return
	}

	// Don't wait a full ping interval to route a freshly started container.
	go s.pingContainer(container)
}

func sameContainer(a, b *Container) bool {
	return a.Addr == b.Addr &&
		a.ConfigPath == b.ConfigPath &&
		a.Meta.Static.Domain == b.Meta.Static.Domain &&
		a.Meta.Static.Path == b.Meta.Static.Path &&
		maps.Equal(a.Meta.Static.Headers, b.Meta.Static.Headers)
}

func (s *Server) registerStaticContainer(container *Container) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.registerStaticContainerLocked(container)
}

func (s *Server) registerStaticContainerLocked(container *Container) {
	if container.Meta.Static.Domain == "" {
		return
	}

	cInfo, ok := s.containersMap[container.Id]
	if !ok || cInfo.container != container {
		return
	}

	s.syncRoutesLocked(cInfo, []Endpoint{{
		Domain: container.Meta.Static.Domain,
		Path:   container.Meta.Static.Path,
		Rules:  []Rule{},
	}})
}

// updateContainer adds a single route for a container (additive; existing
// routes are kept).
func (s *Server) updateContainer(container *Container, endpoint *Endpoint) {
	s.mu.Lock()
	defer s.mu.Unlock()

	cInfo, ok := s.containersMap[container.Id]
	if !ok || cInfo.container != container {
		return
	}

	if s.addRouteLocked(cInfo, endpoint) {
		s.publishSingleDomainLocked(endpoint.Domain)
	}
}

// applyConfig records a successful ping and reconciles the container's routes
// with the endpoints it just reported.
func (s *Server) applyConfig(container *Container, endpoints []Endpoint) {
	s.mu.Lock()
	defer s.mu.Unlock()

	cInfo, ok := s.containersMap[container.Id]
	// The container may have been removed or replaced while the ping was in
	// flight; its result must not resurrect stale routes.
	if !ok || cInfo.container != container {
		return
	}

	if cInfo.pingCount > 0 {
		slog.Info("container config endpoint is responding again", append(container.logAttrs(), "failed_pings", cInfo.pingCount)...)
	}
	cInfo.pingCount = 0

	s.syncRoutesLocked(cInfo, endpoints)
}

// syncRoutesLocked makes the container serve exactly the given endpoints:
// routes that disappeared from the config are dropped, new ones are added and
// changed ones (e.g. different rules) are updated.
func (s *Server) syncRoutesLocked(cInfo *containerInfo, endpoints []Endpoint) {
	desired := make(map[string]struct{}, len(endpoints))
	for i := range endpoints {
		desired[endpoints[i].getHashKey()] = struct{}{}
	}

	var dirty map[string]struct{}
	markDirty := func(domain string) {
		if dirty == nil {
			dirty = make(map[string]struct{}, 2)
		}
		dirty[domain] = struct{}{}
	}

	for key, endpoint := range cInfo.routes {
		if _, ok := desired[key]; !ok {
			if s.removeRouteLocked(cInfo, key, endpoint) {
				markDirty(endpoint.Domain)
			}
		}
	}

	for i := range endpoints {
		endpoint := endpoints[i]
		if s.addRouteLocked(cInfo, &endpoint) {
			markDirty(endpoint.Domain)
		}
	}

	s.publishSnapshotLocked(dirty)
}

func (s *Server) addRouteLocked(cInfo *containerInfo, endpoint *Endpoint) bool {
	container := cInfo.container
	key := endpoint.getHashKey()

	paths, ok := s.domainsMap[endpoint.Domain]
	if !ok {
		paths = trie.New[*Service]()
		s.domainsMap[endpoint.Domain] = paths
	}

	existing := paths.GetString(endpoint.Path)
	if existing != nil && existing.Endpoint.Path != endpoint.Path {
		// Wildcard fallback matched a different pattern; no exact service at endpoint.Path yet.
		existing = nil
	}
	if existing != nil && existing.Endpoint.equal(endpoint) &&
		slices.ContainsFunc(existing.Containers, func(c *Container) bool { return c.Id == container.Id }) {
		// Unchanged route already registered for this container.
		cInfo.routes[key] = endpoint
		return false
	}

	// Build a fresh immutable Service so active readers never see partial
	// mutations to slices or fields.
	var next *Service
	if existing == nil {
		next = &Service{
			Endpoint:   endpoint,
			pattern:    endpoint.Domain + endpoint.Path,
			Containers: []*Container{container},
			handlers:   []http.Handler{s.buildHandler(container, endpoint)},
		}
		slog.Info("route added", append(container.logAttrs(), "domain", endpoint.Domain, "path", endpoint.Path, "rules", ruleTypes(endpoint.Rules), "replicas", 1)...)
	} else {
		rulesChanged := !existing.Endpoint.equal(endpoint)
		hasContainer := slices.ContainsFunc(existing.Containers, func(c *Container) bool { return c.Id == container.Id })

		targetEndpoint := existing.Endpoint
		if rulesChanged {
			slog.Info("route rules changed", "domain", endpoint.Domain, "path", endpoint.Path, "rules", ruleTypes(endpoint.Rules))
			targetEndpoint = endpoint
		}

		newLen := len(existing.Containers)
		if !hasContainer {
			newLen++
		}
		containers := make([]*Container, len(existing.Containers), newLen)
		copy(containers, existing.Containers)

		handlers := make([]http.Handler, len(existing.handlers), newLen)
		if rulesChanged {
			for i, c := range containers {
				handlers[i] = s.buildHandler(c, targetEndpoint)
			}
		} else {
			copy(handlers, existing.handlers)
		}

		if !hasContainer {
			containers = append(containers, container)
			handlers = append(handlers, s.buildHandler(container, targetEndpoint))
			slog.Info("route added", append(container.logAttrs(), "domain", endpoint.Domain, "path", endpoint.Path, "rules", ruleTypes(endpoint.Rules), "replicas", len(containers))...)
		}

		next = &Service{
			Endpoint:   targetEndpoint,
			pattern:    targetEndpoint.Domain + targetEndpoint.Path,
			Containers: containers,
			handlers:   handlers,
		}
	}

	paths.PutString(endpoint.Path, next)
	cInfo.routes[key] = endpoint
	return true
}

func (s *Server) removeRouteLocked(cInfo *containerInfo, key string, endpoint *Endpoint) bool {
	delete(cInfo.routes, key)

	paths, ok := s.domainsMap[endpoint.Domain]
	if !ok {
		return false
	}

	existing := paths.GetString(endpoint.Path)
	if existing == nil || existing.Endpoint.Path != endpoint.Path {
		return false
	}

	id := cInfo.container.Id
	idx := slices.IndexFunc(existing.Containers, func(c *Container) bool { return c.Id == id })
	if idx < 0 {
		return false
	}

	newLen := len(existing.Containers) - 1
	slog.Info("route removed", append(cInfo.container.logAttrs(), "domain", endpoint.Domain, "path", endpoint.Path, "replicas", newLen)...)
	if newLen > 0 {
		containers := make([]*Container, 0, newLen)
		containers = append(containers, existing.Containers[:idx]...)
		containers = append(containers, existing.Containers[idx+1:]...)

		handlers := make([]http.Handler, 0, newLen)
		handlers = append(handlers, existing.handlers[:idx]...)
		handlers = append(handlers, existing.handlers[idx+1:]...)

		paths.PutString(endpoint.Path, &Service{
			Endpoint:   existing.Endpoint,
			pattern:    existing.pattern,
			Containers: containers,
			handlers:   handlers,
		})
		return true
	}

	paths.DelString(endpoint.Path)
	s.middlewareCacheMap.Delete(key)
	// Drop the domain entirely once it has no remaining routes, so HasDomain
	// (used by ACME) does not report stale domains and the map does not retain
	// empty tries.
	if paths.Size() == 0 {
		delete(s.domainsMap, endpoint.Domain)
	}
	return true
}

func (s *Server) removeContainer(container *Container) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.removeContainerLocked(container)
}

// recordPingFailure increments the consecutive failure count for a container.
// Once it crosses maxPingFailures the container stops receiving traffic, but it
// is kept and pinged again: a backend that is slow to boot (common during a
// redeploy) or temporarily unhealthy is routed again as soon as it answers. Only
// the driver removes containers for good.
//
// Only state changes are logged: the first failure, and the moment routes are
// dropped. Repeated failures of an already failing container are debug-only,
// so a dead backend does not flood the log every ping interval.
func (s *Server) recordPingFailure(container *Container, url string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	cInfo, ok := s.containersMap[container.Id]
	if !ok || cInfo.container != container {
		return
	}

	cInfo.pingCount++
	if cInfo.pingCount == 1 {
		slog.Warn("container config ping failed", append(container.logAttrs(), "url", url, "error", err)...)
	} else {
		slog.Debug("container config ping failed", append(container.logAttrs(), "url", url, "error", err, "failed_pings", cInfo.pingCount)...)
	}

	if cInfo.pingCount > maxPingFailures && len(cInfo.routes) > 0 {
		slog.Error("container is not responding, removing its routes", append(container.logAttrs(), "failed_pings", cInfo.pingCount, "error", err)...)
		dirty := make(map[string]struct{}, len(cInfo.routes))
		for key, endpoint := range cInfo.routes {
			if s.removeRouteLocked(cInfo, key, endpoint) {
				dirty[endpoint.Domain] = struct{}{}
			}
		}
		s.publishSnapshotLocked(dirty)
	}
}

func (s *Server) removeContainerLocked(container *Container) {
	cInfo, ok := s.containersMap[container.Id]
	if !ok {
		return
	}

	var dirty map[string]struct{}
	for key, endpoint := range cInfo.routes {
		if s.removeRouteLocked(cInfo, key, endpoint) {
			if dirty == nil {
				dirty = make(map[string]struct{}, len(cInfo.routes))
			}
			dirty[endpoint.Domain] = struct{}{}
		}
	}

	delete(s.containersMap, container.Id)
	s.publishSnapshotLocked(dirty)

	slog.Info("container removed", cInfo.container.logAttrs()...)
}

func (s *Server) getContainer(domain, path string) (*Container, *Endpoint) {
	container, service, _ := s.lookup(domain, path)
	if service == nil {
		return nil, nil
	}
	return container, service.Endpoint
}

// lookup resolves a request to a container, its service and the prebuilt
// handler that proxies to it without taking any lock.
func (s *Server) lookup(domain, path string) (*Container, *Service, http.Handler) {
	table := s.table.Load()
	paths, ok := table.domains[domain]
	if !ok {
		return nil, nil, nil
	}

	service := paths.GetString(path)
	if service == nil || len(service.Containers) == 0 {
		return nil, nil, nil
	}

	// Pick a random container to spread load across replicas.
	pos := 0
	if len(service.Containers) > 1 {
		pos = rand.IntN(len(service.Containers))
	}

	return service.Containers[pos], service, service.handlers[pos]
}

// HasDomain checks if a domain is registered with the server.
// This can be used by ACME to validate domains before requesting certificates.
func (s *Server) HasDomain(ctx context.Context, domain string) bool {
	return s.hasDomain(domain)
}

func (s *Server) hasDomain(domain string) bool {
	_, ok := s.table.Load().domains[domain]
	return ok
}

type serverOpt interface {
	configureServer(*Server) error
}

type serverOptFunc func(*Server) error

func (f serverOptFunc) configureServer(s *Server) error {
	return f(s)
}

func WithBufferSize(size int) serverOptFunc {
	return func(s *Server) error {
		s.bufferSize = size
		return nil
	}
}

func WithPingDuration(d time.Duration) serverOptFunc {
	return func(s *Server) error {
		s.pingDuration = d
		return nil
	}
}

func WithRules(rules ...rule.RegisterFunc) serverOptFunc {
	return func(s *Server) error {
		s.rules = make(map[string]rule.BuilderFunc)

		for _, r := range rules {
			if err := r(s.rules); err != nil {
				return err
			}
		}

		return nil
	}
}

func NewServer(opts ...serverOpt) *Server {
	logLevel := strings.ToLower(os.Getenv("BAKER_LOG_LEVEL"))

	s := &Server{
		bufferSize:         100,
		pingDuration:       10 * time.Second,
		containersMap:      make(map[string]*containerInfo),
		domainsMap:         make(map[string]*trie.Node[*Service]),
		middlewareCacheMap: collection.NewMap[rule.Middleware](),
		proxies:            newProxyFactory(),
		close:              make(chan struct{}),
		isDebug:            logLevel == "debug",
	}
	s.table.Store(&routingTable{})

	// A single reused client for health pings; its idle connections are pooled
	// across ping cycles instead of being rebuilt each time.
	pingClient, err := httpclient.NewClient(httpclient.WithHttpClientTimeout(pingTimeout, ""))
	if err != nil {
		slog.Error("failed to create ping http client", "error", err)
		return nil
	}
	s.pingClient = pingClient

	for _, opt := range opts {
		if err := opt.configureServer(s); err != nil {
			slog.Error("failed to configure server", "error", err)
			return nil
		}
	}

	s.runner = NewActionRunner(
		s.bufferSize,
		WithPingerCallback(s.pingContainers),
		WithAddCallback(s.addContainer),
		WithUpdateCallback(s.updateContainer),
		WithRemoveCallback(s.removeContainer),
		WithGetCallback(s.getContainer),
		WithHasDomainCallback(s.hasDomain),
	)

	go func() {
		defer slog.Debug("Server: stopped")

		ticker := time.NewTicker(s.pingDuration)
		defer ticker.Stop()

		for {
			select {
			case <-s.close:
				return
			case <-ticker.C:
				s.runner.Pinger()
			}
		}
	}()

	return s
}
