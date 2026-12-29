package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"ella.to/baker"
	"ella.to/baker/driver"
	"ella.to/baker/internal/acme"
	"ella.to/baker/internal/httpclient"
	bakerotel "ella.to/baker/internal/otel"
	"ella.to/baker/rule"
)

var (
	Version   = "master"
	GitCommit = "development"
)

func main() {
	fmt.Fprintf(os.Stdout, `

██████╗░░█████╗░██╗░░██╗███████╗██████╗░
██╔══██╗██╔══██╗██║░██╔╝██╔════╝██╔══██╗
██████╦╝███████║█████═╝░█████╗░░██████╔╝
██╔══██╗██╔══██║██╔═██╗░██╔══╝░░██╔══██╗
██████╦╝██║░░██║██║░╚██╗███████╗██║░░██║
╚═════╝░╚═╝░░╚═╝╚═╝░░╚═╝╚══════╝╚═╝░░╚═╝
                           
Version: %s
Git Hash: %s 
https://ella.to/baker
`, Version, GitCommit)

	ctx := context.Background()

	acmePath := os.Getenv("BAKER_ACME_PATH")
	acmeEnable := strings.ToLower(os.Getenv("BAKER_ACME")) == "yes"
	logLevel := strings.ToLower(os.Getenv("BAKER_LOG_LEVEL"))
	bufferSize := parseInt(os.Getenv("BAKER_BUFFER_SIZE"), 100)
	pingDuration := parseDuration(os.Getenv("BAKER_PING_DURATION"), 2*time.Second)
	accessLogTarget := os.Getenv("BAKER_ACCESS_LOG")

	slog.SetLogLoggerLevel(parseLogLevel(logLevel))

	defer bakerotel.Init(ctx, Version+"-"+GitCommit)()

	dockerGetter, err := httpclient.NewClient(
		httpclient.WithUnixSock("/var/run/docker.sock", "http://localhost"),
	)
	if err != nil {
		slog.ErrorContext(ctx, "failed to create http client", "error", err)
		os.Exit(1)
	}

	docker := driver.NewDocker(dockerGetter)

	srv := baker.NewServer(
		baker.WithBufferSize(bufferSize),
		baker.WithPingDuration(pingDuration),
		baker.WithRules(
			rule.RegisterAppendPath(),
			rule.RegisterReplacePath(),
			rule.RegisterRateLimiter(),
		),
	)
	srv.RegisterDriver(docker.RegisterDriver)

	accessLog, err := openAccessLog(accessLogTarget)
	if err != nil {
		slog.ErrorContext(ctx, "failed to open access log", "target", accessLogTarget, "error", err)
		os.Exit(1)
	}

	// The access log is the outermost layer so it records every request,
	// including unmatched ones, with the final status and byte counts.
	instrument := func(h http.Handler) http.Handler { return bakerotel.NewHandler(h) }
	if bakerotel.Disabled() {
		instrument = bakerotel.NewDisabledHandler
	}
	handler := accessLog(instrument(srv))

	if acmeEnable {
		slog.InfoContext(
			ctx,
			"starting tls server",
			"acme_cache_path", acmePath,
			"localhost_ca_cert_path", acme.LocalhostCAPath(acmePath),
		)
		err := acme.Start(handler, acmePath, func(ctx context.Context, host string) error {
			if srv.HasDomain(ctx, host) {
				return nil
			}
			slog.WarnContext(ctx, "acme: rejecting certificate request for unregistered domain", "host", host)
			return acme.ErrHostNotAllowed
		}, accessLog)
		if err != nil {
			slog.ErrorContext(ctx, "failed to start acme", "error", err)
			os.Exit(1)
		}
	} else {
		slog.InfoContext(ctx, "starting server", "addr", ":80")
		server := &http.Server{
			Addr:    ":80",
			Handler: handler,
			// ReadHeaderTimeout bounds how long a client may take to send
			// request headers, which is the primary Slowloris defense. We
			// deliberately leave ReadTimeout/WriteTimeout unset: as a reverse
			// proxy, baker must support large uploads, large/slow downloads and
			// long-lived streaming (SSE, chunked) responses, which a blanket
			// write deadline would sever.
			ReadHeaderTimeout: 10 * time.Second,
			IdleTimeout:       120 * time.Second,
		}
		err := server.ListenAndServe()
		if err != nil {
			slog.ErrorContext(ctx, "failed to start server", "error", err)
		}
	}
}

// openAccessLog builds the access log middleware from BAKER_ACCESS_LOG:
// "stdout" (default), "stderr", "off", or a file path. A file is opened in
// append mode and reopened on SIGHUP so it can be rotated with logrotate.
func openAccessLog(target string) (func(http.Handler) http.Handler, error) {
	var out io.Writer

	switch strings.ToLower(target) {
	case "", "stdout":
		out = os.Stdout
	case "stderr":
		out = os.Stderr
	case "off", "none", "false", "no":
		return func(h http.Handler) http.Handler { return h }, nil
	default:
		f, err := newReopenableFile(target)
		if err != nil {
			return nil, err
		}
		out = f
	}

	slog.Info("access log enabled", "target", orDefault(target, "stdout"))
	return baker.AccessLog(out), nil
}

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

type reopenableFile struct {
	path string
	mu   sync.RWMutex
	f    *os.File
}

func newReopenableFile(path string) (*reopenableFile, error) {
	r := &reopenableFile{path: path}
	if err := r.reopen(); err != nil {
		return nil, err
	}

	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	go func() {
		for range hup {
			if err := r.reopen(); err != nil {
				slog.Error("failed to reopen access log", "path", path, "error", err)
			} else {
				slog.Info("access log reopened", "path", path)
			}
		}
	}()

	return r, nil
}

func (r *reopenableFile) reopen() error {
	f, err := os.OpenFile(r.path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}

	r.mu.Lock()
	old := r.f
	r.f = f
	r.mu.Unlock()

	if old != nil {
		_ = old.Close()
	}
	return nil
}

func (r *reopenableFile) Write(p []byte) (int, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.f.Write(p)
}

func parseDuration(s string, defaultValue time.Duration) time.Duration {
	d, err := time.ParseDuration(s)
	if err != nil {
		return defaultValue
	}

	return d
}

func parseInt(s string, defaultValue int) int {
	i, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return defaultValue
	}

	return int(i)
}

func parseLogLevel(logLevel string) slog.Level {
	switch logLevel {
	case "debug":
		return slog.LevelDebug
	case "info":
		return slog.LevelInfo
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}
