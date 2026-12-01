package minikube

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/clientcmd"
	clientapi "k8s.io/client-go/tools/clientcmd/api"

	"k8s.io/minikube/pkg/drivers/kic"
	"k8s.io/minikube/pkg/libmachine/host"
	"k8s.io/minikube/pkg/minikube/command"
	"k8s.io/minikube/pkg/minikube/config"
	"k8s.io/minikube/pkg/minikube/constants"
	"k8s.io/minikube/pkg/minikube/machine"
)

func TestDeleteFailureKeepsDaemonAlive(t *testing.T) {
	if os.Getenv("CLOUD_REVIEW_FATAL_CHILD") != "1" {
		binary, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), binary, "-test.run=^TestDeleteFailureKeepsDaemonAlive$") // #nosec G204 -- launches only this test binary to detect upstream os.Exit.
		cmd.Env = append(os.Environ(), "CLOUD_REVIEW_FATAL_CHILD=1")
		if err := cmd.Run(); err != nil {
			t.Fatalf("DeleteMachine terminated the caller instead of returning an operation error: %v", err)
		}
		return
	}
	b, _ := isolatedBackend(t)
	cc := &config.ClusterConfig{Name: "demo", Driver: "docker", Nodes: []config.Node{{ControlPlane: true}, {Name: "m02", Worker: true}}}
	if err := config.SaveProfile("demo", cc); err != nil {
		t.Fatal(err)
	}
	api, err := machine.NewAPIClient(options)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = api.Close() }()
	for _, name := range []string{"demo", "demo-m02"} {
		driver := kic.NewDriver(kic.Config{MachineName: name, ClusterName: "demo", OCIBinary: "docker"})
		if err := api.Save(&host.Host{Name: name, DriverName: "docker", Driver: driver}); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", t.TempDir())
	if err := b.DeleteMachine(context.Background(), "demo", "demo-m02"); err == nil {
		t.Fatal("missing infrastructure must return an error")
	}
}

type failedStartupRunner struct{ *command.FakeCommandRunner }

func (failedStartupRunner) RunCmd(*exec.Cmd) (*command.RunResult, error) {
	return &command.RunResult{}, errors.New("startup transport unavailable")
}

func TestStartupFailureReturnsError(t *testing.T) {
	_, err := configureRuntime(context.Background(), config.ClusterConfig{KubernetesConfig: config.KubernetesConfig{KubernetesVersion: "v1.37.3", ContainerRuntime: "docker", NetworkPlugin: "cni"}}, failedStartupRunner{command.NewFakeCommandRunner()})
	if err == nil || !strings.Contains(err.Error(), "startup transport unavailable") {
		t.Fatalf("startup failure not returned: %v", err)
	}
}

func TestClusterDNSUsesManagedContext(t *testing.T) {
	for _, existing := range []bool{false, true} {
		t.Run(fmt.Sprint(existing), func(t *testing.T) {
			core := ".:53 {\n errors\n forward . /etc/resolv.conf\n}"
			if existing {
				core = ".:53 {\n hosts {\n 10.0.0.7 existing.local\n fallthrough\n }\n forward . /etc/resolv.conf\n}"
			}
			updates := make(chan string, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/v1/namespaces/kube-system/configmaps/coredns" {
					http.NotFound(w, r)
					return
				}
				cm := &corev1.ConfigMap{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"}, ObjectMeta: metav1.ObjectMeta{Name: "coredns", Namespace: "kube-system", ResourceVersion: "1"}, Data: map[string]string{"Corefile": core}}
				if r.Method == http.MethodPut {
					body, err := io.ReadAll(r.Body)
					if err != nil {
						t.Error(err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					if _, _, err := scheme.Codecs.UniversalDeserializer().Decode(body, nil, cm); err != nil {
						t.Error(err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					updates <- cm.Data["Corefile"]
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(cm)
			}))
			defer server.Close()
			path := filepath.Join(t.TempDir(), "config")
			cfg := clientapi.NewConfig()
			cfg.Clusters["demo"] = &clientapi.Cluster{Server: server.URL}
			cfg.Contexts["demo"] = &clientapi.Context{Cluster: "demo"}
			if err := clientcmd.WriteToFile(*cfg, path); err != nil {
				t.Fatal(err)
			}
			t.Setenv("KUBECONFIG", path)
			if err := configureClusterDNS(context.Background(), "demo", "10.0.0.1"); err != nil {
				t.Fatal(err)
			}
			updated := <-updates
			if !strings.Contains(updated, "10.0.0.1 cloud.cloudlab.internal") || strings.Count(updated, "hosts {") != 1 || !strings.Contains(updated, "forward . /etc/resolv.conf") {
				t.Fatalf("invalid DNS update: %q", updated)
			}
			if existing && !strings.Contains(updated, "existing.local") {
				t.Fatal("existing DNS record lost")
			}
		})
	}
}

func TestLabelNodeUsesManagedContextAndPreservesOtherFields(t *testing.T) {
	for _, forbidden := range []bool{false, true} {
		t.Run(fmt.Sprint(forbidden), func(t *testing.T) {
			requests := make(chan map[string]any, 2)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPatch || r.URL.Path != "/api/v1/nodes/demo-m02" || r.Header.Get("Content-Type") != "application/merge-patch+json" {
					t.Errorf("unexpected node label request: %s %s (%s)", r.Method, r.URL, r.Header.Get("Content-Type"))
				}
				var patch map[string]any
				if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
					t.Error(err)
				}
				requests <- patch
				w.Header().Set("Content-Type", "application/json")
				if forbidden {
					w.WriteHeader(http.StatusForbidden)
					_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","reason":"Forbidden","code":403}`))
					return
				}
				_, _ = w.Write([]byte(`{"kind":"Node","apiVersion":"v1","metadata":{"name":"demo-m02"}}`))
			}))
			defer server.Close()
			yakdConfig(t, server.URL)
			for range 2 {
				err := labelNode(t.Context(), "demo", "demo-m02", true)
				if forbidden && !apierrors.IsForbidden(err) || !forbidden && err != nil {
					t.Fatalf("forbidden=%v: %v", forbidden, err)
				}
				select {
				case patch := <-requests:
					labels := map[string]any{"node-role.kubernetes.io/worker": "worker"}
					for _, key := range []string{"name", "primary", "version", "commit", "updated_at"} {
						labels["minikube.k8s.io/"+key] = nil // merge patch null removes the label
					}
					want := map[string]any{"metadata": map[string]any{"labels": labels}}
					if !reflect.DeepEqual(patch, want) {
						t.Fatalf("patch must set the worker role and remove minikube labels only: %#v", patch)
					}
				default:
					t.Fatal("worker role was not applied to the managed cluster")
				}
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if err := labelNode(ctx, "demo", "demo-m02", true); !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled labeling: %v", err)
			}
		})
	}
}

func TestNewClustersTrustLabSubnet(t *testing.T) {
	body, err := json.Marshal(labNetwork("172.30.0.0/23"))
	if err != nil {
		t.Fatal(err)
	}
	fakeDocker(t, map[string]string{"/networks/minikube-cloud-lab": string(body)})
	i := &Infra{network: "minikube-cloud-lab"}
	cc := &config.ClusterConfig{InsecureRegistry: []string{"10.0.0.0/8"}}
	if err := i.trustLabNetwork(context.Background(), cc); err != nil {
		t.Fatal(err)
	}
	if err := i.trustLabNetwork(context.Background(), cc); err != nil {
		t.Fatal(err)
	}
	if want := []string{"10.0.0.0/8", "172.30.0.0/23"}; !reflect.DeepEqual(cc.InsecureRegistry, want) {
		t.Fatalf("InsecureRegistry = %v, want %v", cc.InsecureRegistry, want)
	}
	if err := (&Infra{}).trustLabNetwork(context.Background(), cc); err != nil {
		t.Fatalf("no lab network: %v", err)
	}
	fakeDocker(t, map[string]string{"/networks/minikube-cloud-lab": `{"Driver":"bridge"}`})
	if err := i.trustLabNetwork(context.Background(), &config.ClusterConfig{}); err == nil {
		t.Fatal("unmanaged network accepted")
	}
	fakeDocker(t, map[string]string{})
	if err := i.trustLabNetwork(context.Background(), &config.ClusterConfig{}); err == nil {
		t.Fatal("inspect failure ignored")
	}
}

func TestNodeEngineTrustsServiceCIDRThenLabSubnet(t *testing.T) {
	got := engineInsecureRegistries(config.ClusterConfig{InsecureRegistry: []string{"172.30.0.0/23", constants.DefaultServiceCIDR, "172.30.0.0/23"}})
	if want := []string{constants.DefaultServiceCIDR, "172.30.0.0/23"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("engine insecure registries = %v, want %v", got, want)
	}
}

// insecureRegistryRunner accepts every command and stops at containerd's insecure-registry config.
type insecureRegistryRunner struct {
	*command.FakeCommandRunner
	rendered string
}

func (r *insecureRegistryRunner) RunCmd(cmd *exec.Cmd) (*command.RunResult, error) {
	if line := strings.Join(cmd.Args, " "); strings.Contains(line, "/etc/containerd/certs.d/") {
		r.rendered = line
		return &command.RunResult{}, errors.New("stop after insecure registry")
	}
	return &command.RunResult{}, nil
}

func TestNodeRuntimeTrustsLabSubnet(t *testing.T) {
	r := &insecureRegistryRunner{FakeCommandRunner: command.NewFakeCommandRunner()}
	cc := config.ClusterConfig{InsecureRegistry: []string{"172.30.0.0/23"}, KubernetesConfig: config.KubernetesConfig{KubernetesVersion: "v1.35.0", ContainerRuntime: "docker", NetworkPlugin: "cni"}}
	if _, err := configureRuntime(context.Background(), cc, r); err == nil || !strings.Contains(err.Error(), "stop after insecure registry") {
		t.Fatalf("containerd did not render insecure registries: %v", err)
	}
	if !strings.Contains(r.rendered, "/etc/containerd/certs.d/172.30.0.0/23") {
		t.Fatalf("rendered %q", r.rendered)
	}
}

func TestLabelControlPlaneOnlyRemovesMinikubeLabels(t *testing.T) {
	patches := make(chan map[string]any, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var patch map[string]any
		if r.URL.Path != "/api/v1/nodes/demo" || json.NewDecoder(r.Body).Decode(&patch) != nil {
			t.Errorf("unexpected request %s", r.URL)
		}
		patches <- patch
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"kind":"Node","apiVersion":"v1","metadata":{"name":"demo"}}`))
	}))
	defer server.Close()
	yakdConfig(t, server.URL)
	if err := labelNode(t.Context(), "demo", "demo", false); err != nil {
		t.Fatal(err)
	}
	labels := (<-patches)["metadata"].(map[string]any)["labels"].(map[string]any)
	if _, ok := labels["node-role.kubernetes.io/worker"]; ok || len(labels) != 5 || labels["minikube.k8s.io/primary"] != nil {
		t.Fatalf("control-plane patch %#v", labels)
	}
}
