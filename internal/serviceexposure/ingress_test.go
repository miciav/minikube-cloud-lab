package serviceexposure

import (
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

var nodes = []string{"192.168.49.2", "192.168.49.3"}

func pathType(t networkingv1.PathType) *networkingv1.PathType { return &t }

func serviceBackend(name string, port networkingv1.ServiceBackendPort) networkingv1.IngressBackend {
	return networkingv1.IngressBackend{Service: &networkingv1.IngressServiceBackend{Name: name, Port: port}}
}

func ingressFor(paths ...networkingv1.HTTPIngressPath) *networkingv1.Ingress {
	return &networkingv1.Ingress{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default", Name: "example-ingress", UID: "11111111-2222-3333-4444-555555555555",
			Annotations: map[string]string{"nginx.ingress.kubernetes.io/rewrite-target": "/$1"},
		},
		Spec: networkingv1.IngressSpec{Rules: []networkingv1.IngressRule{{
			Host:             "hello-world.info",
			IngressRuleValue: networkingv1.IngressRuleValue{HTTP: &networkingv1.HTTPIngressRuleValue{Paths: paths}},
		}}},
	}
}

func nodePortService(name string, kind corev1.ServiceType) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name},
		Spec:       corev1.ServiceSpec{Type: kind, Ports: []corev1.ServicePort{{Name: "http", Port: 8080, TargetPort: intstr.FromInt32(8080), NodePort: 30080}}},
	}
}

func TestHandledFollowsClassRules(t *testing.T) {
	class := func(name string) *string { return &name }
	cases := []struct {
		name   string
		class  *string
		legacy string
		want   bool
	}{
		{"no class", nil, "", true},
		{"cloud class", class("cloud"), "", true},
		{"nginx class", class("nginx"), "", false},
		{"legacy nginx", nil, "nginx", false},
		{"legacy cloud", nil, "cloud", true},
	}
	for _, c := range cases {
		ing := &networkingv1.Ingress{Spec: networkingv1.IngressSpec{IngressClassName: c.class}}
		if c.legacy != "" {
			ing.Annotations = map[string]string{"kubernetes.io/ingress.class": c.legacy}
		}
		if got := Handled(ing); got != c.want {
			t.Errorf("%s: Handled = %v", c.name, got)
		}
	}
}

func TestIngressRoutesTranslatesDeckExample(t *testing.T) {
	ing := ingressFor(
		networkingv1.HTTPIngressPath{Path: "/", PathType: pathType(networkingv1.PathTypePrefix), Backend: serviceBackend("web", networkingv1.ServiceBackendPort{Number: 8080})},
		networkingv1.HTTPIngressPath{Path: "/named", PathType: pathType(networkingv1.PathTypeImplementationSpecific), Backend: serviceBackend("web", networkingv1.ServiceBackendPort{Name: "http"})},
		networkingv1.HTTPIngressPath{Path: "/exact", PathType: pathType(networkingv1.PathTypeExact), Backend: serviceBackend("web", networkingv1.ServiceBackendPort{Number: 8080})},
	)
	routes, problems := IngressRoutes(ing, map[string]*corev1.Service{"default/web": nodePortService("web", corev1.ServiceTypeNodePort)}, nodes)
	if len(problems) != 0 {
		t.Fatalf("problems = %v", problems)
	}
	targets := []string{"192.168.49.2:30080", "192.168.49.3:30080"}
	want := Routes{Hosts: []HostRule{{Host: "hello-world.info", Paths: []PathRule{
		{Path: "/", Backend: Backend{Name: "default/web:8080", Targets: targets}},
		{Path: "/named", Backend: Backend{Name: "default/web:http", Targets: targets}},
		{Path: "/exact", Exact: true, Backend: Backend{Name: "default/web:8080", Targets: targets}},
	}}}}
	if !reflect.DeepEqual(routes, want) {
		t.Fatalf("routes = %+v", routes)
	}
	if n := RuleCount(ing); n != 3 {
		t.Fatalf("RuleCount = %d", n)
	}
}

func TestIngressRoutesReportsUnreachableBackends(t *testing.T) {
	good := networkingv1.HTTPIngressPath{Path: "/ok", PathType: pathType(networkingv1.PathTypePrefix), Backend: serviceBackend("ok", networkingv1.ServiceBackendPort{Number: 8080})}
	resource := networkingv1.IngressBackend{Resource: &corev1.TypedLocalObjectReference{Kind: "Bucket", Name: "b"}}
	cases := []struct {
		name     string
		backend  networkingv1.IngressBackend
		services map[string]*corev1.Service
		nodes    []string
		want     string
	}{
		{
			"cluster ip", serviceBackend("web", networkingv1.ServiceBackendPort{Number: 8080}),
			map[string]*corev1.Service{"default/web": nodePortService("web", corev1.ServiceTypeClusterIP)},
			nodes,
			"backend default/web:8080 must be a NodePort or LoadBalancer Service",
		},
		{"missing", serviceBackend("web", networkingv1.ServiceBackendPort{Number: 8080}), map[string]*corev1.Service{}, nodes, "backend default/web:8080: Service not found"},
		{
			"unknown port", serviceBackend("web", networkingv1.ServiceBackendPort{Number: 9999}),
			map[string]*corev1.Service{"default/web": nodePortService("web", corev1.ServiceTypeNodePort)},
			nodes,
			"backend default/web:9999: Service port not found",
		},
		{
			"no nodes", serviceBackend("web", networkingv1.ServiceBackendPort{Number: 8080}),
			map[string]*corev1.Service{"default/web": nodePortService("web", corev1.ServiceTypeNodePort)},
			nil,
			"backend default/web:8080: no Ready nodes",
		},
		{"resource", resource, map[string]*corev1.Service{}, nodes, "resource backends are not supported"},
	}
	for _, c := range cases {
		services := map[string]*corev1.Service{"default/ok": nodePortService("ok", corev1.ServiceTypeNodePort)}
		for k, v := range c.services {
			services[k] = v
		}
		ing := ingressFor(networkingv1.HTTPIngressPath{Path: "/", PathType: pathType(networkingv1.PathTypePrefix), Backend: c.backend}, good)
		routes, problems := IngressRoutes(ing, services, c.nodes)
		// Without Ready nodes the healthy backend is unreachable too.
		if len(problems) == 0 || problems[0] != c.want || c.nodes != nil && len(problems) != 1 {
			t.Errorf("%s: problems = %q", c.name, problems)
			continue
		}
		bad, ok := routes.Match("hello-world.info", "/")
		if !ok || bad.Problem != c.want {
			t.Errorf("%s: bad path backend = %+v", c.name, bad)
		}
		if ok, _ := routes.Match("hello-world.info", "/ok"); c.nodes != nil && (ok.Problem != "" || len(ok.Targets) != 2) {
			t.Errorf("%s: healthy path lost its targets: %+v", c.name, ok)
		}
	}
}

func TestIngressRoutesReportsTLSUnsupported(t *testing.T) {
	ing := ingressFor(networkingv1.HTTPIngressPath{Path: "/", PathType: pathType(networkingv1.PathTypePrefix), Backend: serviceBackend("web", networkingv1.ServiceBackendPort{Number: 8080})})
	ing.Spec.TLS = []networkingv1.IngressTLS{{Hosts: []string{"hello-world.info"}, SecretName: "tls"}}
	defaultBackend := serviceBackend("web", networkingv1.ServiceBackendPort{Number: 8080})
	ing.Spec.DefaultBackend = &defaultBackend
	ing.Spec.Rules = append(ing.Spec.Rules, networkingv1.IngressRule{Host: "no-http.info"})
	routes, problems := IngressRoutes(ing, map[string]*corev1.Service{"default/web": nodePortService("web", corev1.ServiceTypeNodePort)}, nodes)
	if !reflect.DeepEqual(problems, []string{"spec.tls is not supported: the load balancer serves HTTP only"}) {
		t.Fatalf("problems = %q", problems)
	}
	if len(routes.Hosts) != 1 || routes.Default == nil || len(routes.Default.Targets) != 2 {
		t.Fatalf("routes = %+v", routes)
	}
	if n := RuleCount(ing); n != 2 {
		t.Fatalf("RuleCount with defaultBackend = %d", n)
	}
}

func TestIngressRoutesMergesRulesWithSameHost(t *testing.T) {
	prefix := func(path, svc string) networkingv1.HTTPIngressPath {
		return networkingv1.HTTPIngressPath{Path: path, PathType: pathType(networkingv1.PathTypePrefix), Backend: serviceBackend(svc, networkingv1.ServiceBackendPort{Number: 8080})}
	}
	rule := func(host string, p networkingv1.HTTPIngressPath) networkingv1.IngressRule {
		return networkingv1.IngressRule{Host: host, IngressRuleValue: networkingv1.IngressRuleValue{HTTP: &networkingv1.HTTPIngressRuleValue{Paths: []networkingv1.HTTPIngressPath{p}}}}
	}
	ing := ingressFor(prefix("/", "web"))
	ing.Spec.Rules = append(ing.Spec.Rules, rule("hello-world.info", prefix("/v2", "web2")), rule("", prefix("/a", "web")), rule("", prefix("/b", "web2")))
	services := map[string]*corev1.Service{"default/web": nodePortService("web", corev1.ServiceTypeNodePort), "default/web2": nodePortService("web2", corev1.ServiceTypeNodePort)}
	routes, problems := IngressRoutes(ing, services, nodes)
	if len(problems) != 0 || len(routes.Hosts) != 2 {
		t.Fatalf("routes %+v problems %v", routes, problems)
	}
	for _, c := range []struct{ host, path, want string }{
		{"hello-world.info", "/", "default/web:8080"},
		{"hello-world.info", "/v2", "default/web2:8080"},
		{"other", "/a", "default/web:8080"},
		{"other", "/b", "default/web2:8080"},
	} {
		if got, ok := routes.Match(c.host, c.path); !ok || got.Name != c.want {
			t.Errorf("Match(%s, %s) = %q, %v", c.host, c.path, got.Name, ok)
		}
	}
}
