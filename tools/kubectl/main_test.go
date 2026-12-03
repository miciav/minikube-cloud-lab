package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestMain(m *testing.M) {
	if os.Getenv("KUBECTL_TEST_RUN_MAIN") == "1" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// Without a kubeconfig, kubectl falls back to KUBERNETES_MASTER (default localhost:8080),
// which inside the lab container is the cloud API.
func TestNoClusterNeverReachesFallbackServer(t *testing.T) {
	var hits atomic.Int32
	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		http.NotFound(w, nil)
	}))
	defer fallback.Close()
	for _, tc := range []struct {
		name    string
		args    []string
		ok      bool
		reached bool
	}{
		{"server command", []string{"get", "pods"}, false, false},
		{"explicit server", []string{"--server", fallback.URL, "get", "pods"}, false, true},
		{"client only", []string{"create", "deployment", "web", "--image=nginx", "--dry-run=client", "-o", "name"}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hits.Store(0)
			run := exec.Command(os.Args[0], tc.args...)
			run.Env = append(os.Environ(), "KUBECTL_TEST_RUN_MAIN=1", "KUBERNETES_MASTER="+fallback.URL,
				"KUBECONFIG="+filepath.Join(t.TempDir(), "missing"), "HOME="+t.TempDir())
			out, err := run.CombinedOutput()
			if (err == nil) != tc.ok || (hits.Load() > 0) != tc.reached {
				t.Fatalf("err=%v hits=%d output:\n%s", err, hits.Load(), out)
			}
			if !tc.ok && !tc.reached && !strings.Contains(string(out), "cloud clusters create NAME") {
				t.Fatalf("missing hint:\n%s", out)
			}
		})
	}
}
