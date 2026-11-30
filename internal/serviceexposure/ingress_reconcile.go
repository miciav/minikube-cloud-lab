package serviceexposure

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"

	"github.com/miciav/minikube-cloud-lab/internal/infra"
)

const (
	defaultClassAnnotation = "ingressclass.kubernetes.io/is-default-class"
	ingressFieldManager    = "cloud-ingress"
)

var capProblem = fmt.Sprintf("load balancer limit reached: at most %d per cluster", MaxIngressLoadBalancers)

// ReconcileIngresses gives every handled Ingress of one cluster its load balancer relay.
// Nothing is removed unless the Ingress, Service and Node lists all succeeded.
func ReconcileIngresses(ctx context.Context, kube kubernetes.Interface, m *Manager, cluster, controlPlaneIP string, lbs infra.LoadBalancerReporter) error {
	if err := ensureIngressClass(ctx, kube); err != nil {
		return err
	}
	ingresses, err := kube.NetworkingV1().Ingresses("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	services, err := kube.CoreV1().Services("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	nodes, err := kube.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	relays, err := m.IngressRelays(ctx, cluster)
	if err != nil {
		return err
	}
	byName := map[string]*corev1.Service{}
	for i := range services.Items {
		byName[services.Items[i].Namespace+"/"+services.Items[i].Name] = &services.Items[i]
	}
	ready := readyNodeIPs(nodes.Items)
	handled, existing := handledIngresses(ingresses.Items)
	var failures []error
	kept := []string{}
	for i := range handled {
		ing := &handled[i]
		previousIP := relays[ing.UID].IP
		if i >= MaxIngressLoadBalancers {
			failures = append(failures, publishIngress(ctx, kube, ing, IngressStatus{}, []string{capProblem}, previousIP))
			continue
		}
		kept = append(kept, string(ing.UID))
		failures = append(failures, ensureIngressLB(ctx, kube, m, cluster, controlPlaneIP, lbs, ing, byName, ready, previousIP))
	}
	for uid, relay := range relays {
		if containsUID(kept, uid) {
			continue
		}
		lb := infra.LoadBalancer{Cluster: cluster, UID: string(uid), IP: relay.IP}
		ing := existing[uid]
		if ing != nil {
			lb.Namespace, lb.Ingress = ing.Namespace, ing.Name
		}
		finish := lbs.BeginLoadBalancer(infra.LoadBalancerDelete, lb)
		err := m.RemoveIngress(ctx, relay.ID)
		finish(lb, err)
		failures = append(failures, err)
		if err == nil && ing != nil {
			failures = append(failures, publishIngress(ctx, kube, ing, IngressStatus{}, nil, relay.IP))
		}
	}
	lbs.CloseMissingLoadBalancers(cluster, kept)
	return errors.Join(failures...)
}

func ensureIngressLB(ctx context.Context, kube kubernetes.Interface, m *Manager, cluster, controlPlaneIP string, lbs infra.LoadBalancerReporter, ing *networkingv1.Ingress, services map[string]*corev1.Service, ready []string, previousIP string) error {
	routes, problems := IngressRoutes(ing, services, ready)
	lb := infra.LoadBalancer{Cluster: cluster, Namespace: ing.Namespace, Ingress: ing.Name, UID: string(ing.UID), Rules: RuleCount(ing), Error: strings.Join(problems, "; ")}
	var status IngressStatus
	var err error
	if previousIP != "" {
		status, err = m.EnsureIngress(ctx, cluster, ing, routes, controlPlaneIP)
		if err == nil {
			lb.IP, lb.HostPort = status.IP, status.HostPort
			lbs.ObserveLoadBalancer(lb)
		}
	} else {
		finish := lbs.BeginLoadBalancer(infra.LoadBalancerCreate, lb)
		status, err = m.EnsureIngress(ctx, cluster, ing, routes, controlPlaneIP)
		lb.IP, lb.HostPort = status.IP, status.HostPort
		finish(lb, err)
	}
	if err != nil {
		problems = append(problems, "load balancer unavailable: "+err.Error())
		return errors.Join(fmt.Errorf("%s/%s: %w", ing.Namespace, ing.Name, err), publishIngress(ctx, kube, ing, IngressStatus{}, problems, previousIP))
	}
	return publishIngress(ctx, kube, ing, status, problems, previousIP)
}

// handledIngresses returns the cloud-class Ingresses, oldest first, and every Ingress by UID.
func handledIngresses(items []networkingv1.Ingress) ([]networkingv1.Ingress, map[types.UID]*networkingv1.Ingress) {
	existing := map[types.UID]*networkingv1.Ingress{}
	var handled []networkingv1.Ingress
	for i := range items {
		existing[items[i].UID] = &items[i]
		if Handled(&items[i]) {
			handled = append(handled, items[i])
		}
	}
	sort.SliceStable(handled, func(i, j int) bool {
		a, b := handled[i], handled[j]
		if !a.CreationTimestamp.Equal(&b.CreationTimestamp) {
			return a.CreationTimestamp.Before(&b.CreationTimestamp)
		}
		return a.Namespace+"/"+a.Name < b.Namespace+"/"+b.Name
	})
	return handled, existing
}

func containsUID(kept []string, uid types.UID) bool {
	for _, k := range kept {
		if k == string(uid) {
			return true
		}
	}
	return false
}

// ensureIngressClass creates the default class only when it is missing, leaving edits alone.
func ensureIngressClass(ctx context.Context, kube kubernetes.Interface) error {
	classes := kube.NetworkingV1().IngressClasses()
	if _, err := classes.Get(ctx, IngressClassName, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		return err
	}
	class := &networkingv1.IngressClass{
		ObjectMeta: metav1.ObjectMeta{Name: IngressClassName, Annotations: map[string]string{defaultClassAnnotation: "true"}},
		Spec:       networkingv1.IngressClassSpec{Controller: IngressControllerName},
	}
	_, err := classes.Create(ctx, class, metav1.CreateOptions{FieldManager: ingressFieldManager})
	if apierrors.IsAlreadyExists(err) {
		return nil
	}
	return err
}

func readyNodeIPs(nodes []corev1.Node) []string {
	var ips []string
	for _, n := range nodes {
		ready := false
		for _, c := range n.Status.Conditions {
			ready = ready || c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue
		}
		if !ready {
			continue
		}
		for _, a := range n.Status.Addresses {
			if a.Type == corev1.NodeInternalIP {
				ips = append(ips, a.Address)
				break
			}
		}
	}
	return ips
}

// publishIngress writes the controller-owned annotations and the load balancer address,
// replacing only the address this cloud previously published.
func publishIngress(ctx context.Context, kube kubernetes.Interface, ing *networkingv1.Ingress, status IngressStatus, problems []string, previousIP string) error {
	annotations := map[string]any{HostEndpointsAnnotation: nil, ExposureErrorAnnotation: nil}
	desiredEndpoints, desiredError := "", strings.Join(problems, "; ")
	if desiredError != "" {
		annotations[ExposureErrorAnnotation] = desiredError
	}
	if status.HostPort > 0 {
		payload, _ := json.Marshal([]HostPort{{Name: "http", ServicePort: IngressListenPort, HostPort: status.HostPort}})
		desiredEndpoints = string(payload)
		annotations[HostEndpointsAnnotation] = desiredEndpoints
	}
	client := kube.NetworkingV1().Ingresses(ing.Namespace)
	if ing.Annotations[HostEndpointsAnnotation] != desiredEndpoints || ing.Annotations[ExposureErrorAnnotation] != desiredError {
		payload, _ := json.Marshal(map[string]any{"metadata": map[string]any{"uid": ing.UID, "resourceVersion": ing.ResourceVersion, "annotations": annotations}})
		updated, err := client.Patch(ctx, ing.Name, types.MergePatchType, payload, metav1.PatchOptions{})
		if err != nil {
			return err
		}
		*ing = *updated
	}
	entries := []networkingv1.IngressLoadBalancerIngress{}
	for _, e := range ing.Status.LoadBalancer.Ingress {
		if e.IP != previousIP && e.IP != status.IP {
			entries = append(entries, e)
		}
	}
	if status.IP != "" {
		entries = append(entries, networkingv1.IngressLoadBalancerIngress{IP: status.IP})
	}
	if len(entries) == len(ing.Status.LoadBalancer.Ingress) && (len(entries) == 0 || reflect.DeepEqual(entries, ing.Status.LoadBalancer.Ingress)) {
		return nil
	}
	payload, _ := json.Marshal(map[string]any{"metadata": map[string]any{"uid": ing.UID, "resourceVersion": ing.ResourceVersion}, "status": map[string]any{"loadBalancer": map[string]any{"ingress": entries}}})
	updated, err := client.Patch(ctx, ing.Name, types.MergePatchType, payload, metav1.PatchOptions{}, "status")
	if err == nil {
		*ing = *updated
	}
	return err
}
