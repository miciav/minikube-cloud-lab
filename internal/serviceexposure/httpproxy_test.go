package serviceexposure

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// echoBackend answers with its name and the Host and forwarding headers it received.
func echoBackend(t *testing.T, name string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// #nosec G705 -- plain-text test echo, never rendered as HTML
		_, _ = fmt.Fprintf(w, "%s host=%s xff=%t xfh=%s", name, r.Host, r.Header.Get("X-Forwarded-For") != "", r.Header.Get("X-Forwarded-Host"))
	}))
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://")
}

func closedAddress(t *testing.T) string {
	t.Helper()
	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	return addr
}

func serve(t *testing.T, routes Routes, host, path string) (int, string) {
	t.Helper()
	handler := newIngressHandler(func() *Routes { return &routes })
	front := httptest.NewServer(handler)
	t.Cleanup(front.Close)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, front.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = host
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

func TestIngressHandlerRoutesByHostAndPath(t *testing.T) {
	web, web2 := echoBackend(t, "web"), echoBackend(t, "web2")
	routes := Routes{Hosts: []HostRule{{Host: "hello-world.info", Paths: []PathRule{
		{Path: "/", Backend: Backend{Name: "default/web:8080", Targets: []string{web}}},
		{Path: "/v2", Backend: Backend{Name: "default/web2:8080", Targets: []string{web2}}},
	}}}}
	code, body := serve(t, routes, "hello-world.info:31000", "/")
	if code != http.StatusOK || body != "web host=hello-world.info:31000 xff=true xfh=hello-world.info:31000" {
		t.Fatalf("root = %d %q", code, body)
	}
	if code, body := serve(t, routes, "hello-world.info", "/v2/page"); code != http.StatusOK || !strings.HasPrefix(body, "web2 ") {
		t.Fatalf("/v2 = %d %q", code, body)
	}
}

func TestIngressHandlerNoMatchIs404(t *testing.T) {
	routes := Routes{Hosts: []HostRule{{Host: "hello-world.info", Paths: []PathRule{{Path: "/", Backend: Backend{Targets: []string{echoBackend(t, "web")}}}}}}}
	if code, _ := serve(t, routes, "127.0.0.1:31000", "/"); code != http.StatusNotFound {
		t.Fatalf("unmatched host = %d", code)
	}
}

func TestIngressHandlerProblemBackendIs503(t *testing.T) {
	problem := "backend default/web:8080 must be a NodePort or LoadBalancer Service"
	routes := Routes{Hosts: []HostRule{{Host: "", Paths: []PathRule{{Path: "/", Backend: Backend{Name: "default/web:8080", Problem: problem}}}}}}
	if code, body := serve(t, routes, "any", "/"); code != http.StatusServiceUnavailable || !strings.Contains(body, problem) {
		t.Fatalf("problem backend = %d %q", code, body)
	}
}

func TestIngressHandlerFailsOverToNextTarget(t *testing.T) {
	live := echoBackend(t, "live")
	routes := Routes{Default: &Backend{Name: "default/web:8080", Targets: []string{closedAddress(t), live}}}
	for i := 0; i < 4; i++ {
		if code, body := serve(t, routes, "any", "/"); code != http.StatusOK || !strings.HasPrefix(body, "live ") {
			t.Fatalf("request %d = %d %q", i, code, body)
		}
	}
	routes.Default.Targets = []string{closedAddress(t), closedAddress(t)}
	if code, _ := serve(t, routes, "any", "/"); code != http.StatusBadGateway {
		t.Fatalf("all targets closed = %d", code)
	}
}

func writeRules(t *testing.T, path string, data []byte) {
	t.Helper()
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

func TestRunIngressProxyReloadsRules(t *testing.T) {
	rules := filepath.Join(t.TempDir(), "rules.json")
	defaultRoute := func(target string) []byte {
		data, _ := json.Marshal(Routes{Default: &Backend{Targets: []string{target}}})
		return data
	}
	writeRules(t, rules, defaultRoute(echoBackend(t, "first")))
	listen := closedAddress(t)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- RunIngressProxy(ctx, rules, listen, 10*time.Millisecond) }()
	waitBody := func(prefix string) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for {
			req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+listen+"/", nil)
			resp, err := http.DefaultClient.Do(req)
			if err == nil {
				body, _ := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if strings.HasPrefix(string(body), prefix) {
					return
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("proxy never answered %q (last error %v)", prefix, err)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	waitBody("first ")
	writeRules(t, rules, defaultRoute(echoBackend(t, "second")))
	waitBody("second ")
	writeRules(t, rules, []byte("{not json"))
	time.Sleep(50 * time.Millisecond)
	waitBody("second ")
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("cancellation returned %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("proxy did not stop")
	}
}

func TestRunIngressProxyRejectsMissingRulesAndBadListen(t *testing.T) {
	if err := RunIngressProxy(t.Context(), filepath.Join(t.TempDir(), "missing.json"), closedAddress(t), time.Millisecond); err == nil {
		t.Fatal("missing rules file must fail at start")
	}
	rules := filepath.Join(t.TempDir(), "rules.json")
	writeRules(t, rules, []byte(`{"hosts":[]}`))
	busy, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = busy.Close() }()
	if err := RunIngressProxy(t.Context(), rules, busy.Addr().String(), time.Millisecond); err == nil {
		t.Fatal("busy listen address must fail")
	}
}
