package serviceexposure

import (
	"encoding/json"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func testIngress() *networkingv1.Ingress {
	return &networkingv1.Ingress{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "example-ingress", UID: "ing"}}
}

func webRoutes(target string) Routes {
	return Routes{Hosts: []HostRule{{Host: "hello-world.info", Paths: []PathRule{{Path: "/", Backend: Backend{Name: "default/web:8080", Targets: []string{target}}}}}}}
}

func rulesIn(t *testing.T, f *dockerFixture, id string) Routes {
	t.Helper()
	var routes Routes
	if err := json.Unmarshal(f.objects[id].files[IngressRulesPath], &routes); err != nil {
		t.Fatalf("rules in %s: %v", id, err)
	}
	return routes
}

func TestServiceReconcileIgnoresIngressRelays(t *testing.T) {
	f, m := newDockerFixture(t)
	if _, err := m.Ensure(t.Context(), "demo", testService("svc", corev1.ServiceTypeLoadBalancer), "172.30.0.2"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.EnsureIngress(t.Context(), "demo", testIngress(), webRoutes("172.30.0.2:30080"), "172.30.0.2"); err != nil {
		t.Fatal(err)
	}
	if err := m.Prune(t.Context(), "demo", nil); err != nil {
		t.Fatal(err)
	}
	relays, err := m.IngressRelays(t.Context(), "demo")
	if err != nil || len(relays) != 1 || f.deleted != 1 {
		t.Fatalf("Service pruning touched Ingress relays: %v %v deleted=%d", relays, err, f.deleted)
	}
	if err := m.DeleteCluster(t.Context(), "demo"); err != nil {
		t.Fatal(err)
	}
	if len(f.objects) != 0 {
		t.Fatalf("DeleteCluster left %d relays", len(f.objects))
	}
}

func TestEnsureIngressCreatesRelay(t *testing.T) {
	f, m := newDockerFixture(t)
	status, err := m.EnsureIngress(t.Context(), "demo", testIngress(), webRoutes("172.30.0.2:30080"), "172.30.0.2")
	if err != nil || status.IP != "172.30.1.1" || status.HostPort != 40080 {
		t.Fatalf("status %+v %v", status, err)
	}
	v := f.objects["proxy-1"]
	if v.Image != "sha256:relay-image" || len(v.Entrypoint) != 1 || v.Entrypoint[0] != "cloud" {
		t.Fatalf("relay image/entrypoint: %s %v", v.Image, v.Entrypoint)
	}
	if want := []string{"ingress-proxy", "--rules", IngressRulesPath}; len(v.Cmd) != 3 || v.Cmd[0] != want[0] || v.Cmd[1] != want[1] || v.Cmd[2] != want[2] {
		t.Fatalf("relay command: %v", v.Cmd)
	}
	if v.HostConfig.Sysctls["net.ipv4.ip_unprivileged_port_start"] != "0" {
		t.Fatalf("missing low-port sysctl: %v", v.HostConfig.Sysctls)
	}
	for label, want := range map[string]string{ownerLabel: "true", networkLabel: "lab-net", clusterLabel: "demo", uidLabel: "ing", ipLabel: "172.30.1.1", typeLabel: IngressRelayType} {
		if v.Labels[label] != want {
			t.Fatalf("label %s = %q", label, v.Labels[label])
		}
	}
	b := v.HostConfig.PortBindings["80/tcp"]
	if len(b) != 1 || b[0].HostIP != "127.0.0.1" || b[0].HostPort != "" {
		t.Fatalf("binding %+v", b)
	}
	if got := rulesIn(t, f, "proxy-1"); got.Hosts[0].Host != "hello-world.info" {
		t.Fatalf("rules %+v", got)
	}
}

func TestEnsureIngressKeepsPortWhenRulesChange(t *testing.T) {
	f, m := newDockerFixture(t)
	first, err := m.EnsureIngress(t.Context(), "demo", testIngress(), webRoutes("172.30.0.2:30080"), "172.30.0.2")
	if err != nil {
		t.Fatal(err)
	}
	second, err := m.EnsureIngress(t.Context(), "demo", testIngress(), webRoutes("172.30.0.2:30081"), "172.30.0.2")
	if err != nil || second != first || f.created != 1 || f.copies != 2 {
		t.Fatalf("rule change: %+v vs %+v, created=%d copies=%d err=%v", second, first, f.created, f.copies, err)
	}
	if got := rulesIn(t, f, "proxy-1"); got.Hosts[0].Paths[0].Backend.Targets[0] != "172.30.0.2:30081" {
		t.Fatalf("rules not updated: %+v", got)
	}
	if _, err := m.EnsureIngress(t.Context(), "demo", testIngress(), webRoutes("172.30.0.2:30081"), "172.30.0.2"); err != nil || f.copies != 2 {
		t.Fatalf("unchanged rules were copied again: copies=%d err=%v", f.copies, err)
	}
}

func TestEnsureIngressRecreatesWithPreviousHostPort(t *testing.T) {
	f, m := newDockerFixture(t)
	first, err := m.EnsureIngress(t.Context(), "demo", testIngress(), webRoutes("172.30.0.2:30080"), "172.30.0.2")
	if err != nil {
		t.Fatal(err)
	}
	f.objects["proxy-1"].resolved = "sha256:old-cloud-image"
	again, err := m.EnsureIngress(t.Context(), "demo", testIngress(), webRoutes("172.30.0.2:30080"), "172.30.0.2")
	if err != nil || again.HostPort != first.HostPort || f.created != 2 || f.objects["proxy-1"] != nil {
		t.Fatalf("recreation: %+v vs %+v created=%d err=%v", again, first, f.created, err)
	}
	if b := f.objects["proxy-2"].HostConfig.PortBindings["80/tcp"]; b[0].HostPort != "40080" {
		t.Fatalf("previous host port not requested: %+v", b)
	}
	if rulesIn(t, f, "proxy-2").Hosts == nil {
		t.Fatal("rules not copied into the recreated relay")
	}
	f.objects["proxy-2"].resolved = "sha256:old-cloud-image"
	f.takenPorts = map[string]bool{"40080": true}
	moved, err := m.EnsureIngress(t.Context(), "demo", testIngress(), webRoutes("172.30.0.2:30080"), "172.30.0.2")
	if err != nil || moved.HostPort == 40080 || moved.HostPort == 0 || len(f.objects) != 1 {
		t.Fatalf("fallback to a new port: %+v objects=%d err=%v", moved, len(f.objects), err)
	}
}

func TestIngressRelaysAndRemove(t *testing.T) {
	f, m := newDockerFixture(t)
	if _, err := m.EnsureIngress(t.Context(), "demo", testIngress(), webRoutes("172.30.0.2:30080"), "172.30.0.2"); err != nil {
		t.Fatal(err)
	}
	relays, err := m.IngressRelays(t.Context(), "demo")
	if err != nil || relays["ing"] != (IngressRelay{ID: "proxy-1", IP: "172.30.1.1"}) {
		t.Fatalf("relays %v %v", relays, err)
	}
	if other, _ := m.IngressRelays(t.Context(), "other"); len(other) != 0 {
		t.Fatalf("relays of another cluster: %v", other)
	}
	if err := m.RemoveIngress(t.Context(), "proxy-1"); err != nil || len(f.objects) != 0 {
		t.Fatalf("remove: %v objects=%d", err, len(f.objects))
	}
	if _, err := m.EnsureIngress(t.Context(), "", testIngress(), Routes{}, "172.30.0.2"); err == nil {
		t.Fatal("missing cluster must fail")
	}
}

func TestEnsureIngressComparesResolvedImage(t *testing.T) {
	f, m := newDockerFixture(t)
	if _, err := m.EnsureIngress(t.Context(), "demo", testIngress(), webRoutes("172.30.0.2:30080"), "172.30.0.2"); err != nil {
		t.Fatal(err)
	}
	// Podman may echo the requested reference in another form; only the resolved ID matters.
	f.objects["proxy-1"].Image = "minikube-cloud-lab/cloud:dev"
	if _, err := m.EnsureIngress(t.Context(), "demo", testIngress(), webRoutes("172.30.0.2:30080"), "172.30.0.2"); err != nil || f.created != 1 {
		t.Fatalf("relay recreated for a reference spelling: created=%d err=%v", f.created, err)
	}
}

func TestEnsureIngressKeepsRelayOnTransientInspectError(t *testing.T) {
	f, m := newDockerFixture(t)
	if _, err := m.EnsureIngress(t.Context(), "demo", testIngress(), webRoutes("172.30.0.2:30080"), "172.30.0.2"); err != nil {
		t.Fatal(err)
	}
	f.failPath = "/containers/proxy-1/json"
	if _, err := m.EnsureIngress(t.Context(), "demo", testIngress(), webRoutes("172.30.0.2:30080"), "172.30.0.2"); err == nil || f.objects["proxy-1"] == nil || f.created != 1 {
		t.Fatalf("transient inspect error: err=%v kept=%v created=%d", err, f.objects["proxy-1"] != nil, f.created)
	}
	f.failPath = ""
	if status, err := m.EnsureIngress(t.Context(), "demo", testIngress(), webRoutes("172.30.0.2:30080"), "172.30.0.2"); err != nil || status.HostPort != 40080 {
		t.Fatalf("after recovery: %+v %v", status, err)
	}
}
