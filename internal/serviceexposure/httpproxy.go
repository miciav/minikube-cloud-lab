package serviceexposure

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"sync/atomic"
	"time"
)

// IngressRulesPath is where the reconciler copies the routing table inside an Ingress relay.
const IngressRulesPath = "/tmp/ingress-rules.json"

// IngressListenPort is the HTTP port of an Ingress relay inside its container.
const IngressListenPort = 80

type backendKey struct{}

// RunIngressProxy serves HTTP on listen, routing by the rules file and reloading it every poll.
// The rules must exist at start: the reconciler copies them before starting the container.
func RunIngressProxy(ctx context.Context, rulesFile, listen string, poll time.Duration) error {
	data, err := os.ReadFile(rulesFile) // #nosec G304 -- the path is fixed by the reconciler
	if err != nil {
		return fmt.Errorf("read ingress rules: %w", err)
	}
	var current atomic.Pointer[Routes]
	routes, err := decodeRoutes(data)
	if err != nil {
		return err
	}
	current.Store(routes)
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp4", listen)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", listen, err)
	}
	server := &http.Server{Handler: newIngressHandler(current.Load), ReadHeaderTimeout: 10 * time.Second}
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			_ = server.Shutdown(shutdown)
			return nil
		case err := <-served:
			if errors.Is(err, http.ErrServerClosed) {
				return nil
			}
			return err
		case <-ticker.C:
			next, err := os.ReadFile(rulesFile) // #nosec G304 -- the path is fixed by the reconciler
			if err != nil || bytes.Equal(next, data) {
				continue
			}
			routes, err := decodeRoutes(next)
			if err != nil {
				slog.Warn("ingress rules ignored; keeping the previous table", "error", err)
				data = next
				continue
			}
			data = next
			current.Store(routes)
		}
	}
}

func decodeRoutes(data []byte) (*Routes, error) {
	var routes Routes
	if err := json.Unmarshal(data, &routes); err != nil {
		return nil, fmt.Errorf("decode ingress rules: %w", err)
	}
	return &routes, nil
}

func newIngressHandler(current func() *Routes) http.Handler {
	var next atomic.Uint64
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	transport := &http.Transport{
		DisableKeepAlives: true,
		// Each request carries its backend; a refused target is retried once on the next node.
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			b, _ := ctx.Value(backendKey{}).(Backend)
			start := int(next.Add(1) % uint64(len(b.Targets))) // #nosec G115 -- the modulo of a slice length fits int
			var err error
			for attempt := 0; attempt < min(2, len(b.Targets)); attempt++ {
				var conn net.Conn
				if conn, err = dialer.DialContext(ctx, network, b.Targets[(start+attempt)%len(b.Targets)]); err == nil {
					return conn, nil
				}
			}
			return nil, err
		},
	}
	proxy := &httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(pr *httputil.ProxyRequest) {
			b, _ := pr.In.Context().Value(backendKey{}).(Backend)
			pr.SetURL(&url.URL{Scheme: "http", Host: b.Targets[0]})
			pr.Out.Host = pr.In.Host
			pr.SetXForwarded()
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			http.Error(w, "bad gateway: "+err.Error(), http.StatusBadGateway)
		},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, ok := current().Match(r.Host, r.URL.Path)
		switch {
		case !ok:
			http.NotFound(w, r)
		case b.Problem != "":
			http.Error(w, b.Problem, http.StatusServiceUnavailable)
		case len(b.Targets) == 0:
			http.Error(w, "backend "+b.Name+" has no targets", http.StatusServiceUnavailable)
		default:
			proxy.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), backendKey{}, b)))
		}
	})
}
