package serviceexposure

import (
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
)

// The cloud's default IngressClass and its per-cluster load balancer cap.
const (
	IngressClassName        = "cloud"
	IngressControllerName   = "minikube-cloud-lab.io/load-balancer"
	MaxIngressLoadBalancers = 5
	legacyClassAnnotation   = "kubernetes.io/ingress.class"
)

// Handled reports whether the cloud class owns an Ingress: class cloud, or no class at all
// because cloud is the default (this also covers Ingresses older than the class).
func Handled(ing *networkingv1.Ingress) bool {
	if ing.Spec.IngressClassName != nil {
		return *ing.Spec.IngressClassName == IngressClassName
	}
	legacy, ok := ing.Annotations[legacyClassAnnotation]
	return !ok || legacy == IngressClassName
}

// IngressRoutes resolves backends to NodePort targets on the Ready node IPs.
// services is keyed by namespace/name; problems are texts for the exposure-error annotation.
func IngressRoutes(ing *networkingv1.Ingress, services map[string]*corev1.Service, readyNodeIPs []string) (Routes, []string) {
	var problems []string
	report := func(problem string) {
		if problem != "" && !slices.Contains(problems, problem) {
			problems = append(problems, problem)
		}
	}
	if len(ing.Spec.TLS) > 0 {
		report("spec.tls is not supported: the load balancer serves HTTP only")
	}
	resolve := func(b networkingv1.IngressBackend) Backend {
		backend := resolveBackend(ing.Namespace, b, services, readyNodeIPs)
		report(backend.Problem)
		return backend
	}
	var routes Routes
	if ing.Spec.DefaultBackend != nil {
		b := resolve(*ing.Spec.DefaultBackend)
		routes.Default = &b
	}
	// Rules that repeat a host are merged, as ingress-nginx and ALB do; otherwise the first
	// rule's paths would shadow the later ones.
	index := map[string]int{}
	for _, rule := range ing.Spec.Rules {
		if rule.HTTP == nil {
			continue
		}
		host := strings.ToLower(rule.Host)
		i, seen := index[host]
		if !seen {
			i = len(routes.Hosts)
			index[host] = i
			routes.Hosts = append(routes.Hosts, HostRule{Host: host})
		}
		for _, p := range rule.HTTP.Paths {
			path := p.Path
			if path == "" {
				path = "/"
			}
			exact := p.PathType != nil && *p.PathType == networkingv1.PathTypeExact
			routes.Hosts[i].Paths = append(routes.Hosts[i].Paths, PathRule{Path: path, Exact: exact, Backend: resolve(p.Backend)})
		}
	}
	return routes, problems
}

func resolveBackend(namespace string, b networkingv1.IngressBackend, services map[string]*corev1.Service, readyNodeIPs []string) Backend {
	if b.Service == nil {
		return Backend{Name: "resource", Problem: "resource backends are not supported"}
	}
	port := b.Service.Port.Name
	if port == "" {
		port = strconv.Itoa(int(b.Service.Port.Number))
	}
	name := fmt.Sprintf("%s/%s:%s", namespace, b.Service.Name, port)
	svc := services[namespace+"/"+b.Service.Name]
	switch {
	case svc == nil:
		return Backend{Name: name, Problem: "backend " + name + ": Service not found"}
	case svc.Spec.Type != corev1.ServiceTypeNodePort && svc.Spec.Type != corev1.ServiceTypeLoadBalancer:
		return Backend{Name: name, Problem: "backend " + name + " must be a NodePort or LoadBalancer Service"}
	}
	idx := slices.IndexFunc(svc.Spec.Ports, func(p corev1.ServicePort) bool {
		return b.Service.Port.Name != "" && p.Name == b.Service.Port.Name || b.Service.Port.Name == "" && p.Port == b.Service.Port.Number
	})
	if idx < 0 || svc.Spec.Ports[idx].NodePort == 0 {
		return Backend{Name: name, Problem: "backend " + name + ": Service port not found"}
	}
	if len(readyNodeIPs) == 0 {
		return Backend{Name: name, Problem: "backend " + name + ": no Ready nodes"}
	}
	nodePort := strconv.Itoa(int(svc.Spec.Ports[idx].NodePort))
	targets := make([]string, 0, len(readyNodeIPs))
	for _, ip := range readyNodeIPs {
		targets = append(targets, net.JoinHostPort(ip, nodePort))
	}
	return Backend{Name: name, Targets: targets}
}

// RuleCount counts host/path pairs, plus one for defaultBackend.
func RuleCount(ing *networkingv1.Ingress) int {
	n := 0
	if ing.Spec.DefaultBackend != nil {
		n++
	}
	for _, rule := range ing.Spec.Rules {
		if rule.HTTP != nil {
			n += len(rule.HTTP.Paths)
		}
	}
	return n
}
