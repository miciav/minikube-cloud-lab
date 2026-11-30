package labcmd

import (
	"encoding/json"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/miciav/minikube-cloud-lab/internal/serviceexposure"
)

func servicesCommand(factory connector, path, context *string) *cobra.Command {
	return &cobra.Command{Use: "services", Short: "Show localhost and node endpoints of Services and Ingress load balancers", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		client, _, err := factory(*path, *context)
		if err != nil {
			return err
		}
		services, err := client.Resource(schema.GroupVersionResource{Version: "v1", Resource: "services"}).List(cmd.Context(), metav1.ListOptions{})
		if err != nil {
			return err
		}
		nodes, err := client.Resource(schema.GroupVersionResource{Version: "v1", Resource: "nodes"}).List(cmd.Context(), metav1.ListOptions{})
		if err != nil {
			return fmt.Errorf("list nodes: %w", err)
		}
		ingresses, err := client.Resource(ingressResource).List(cmd.Context(), metav1.ListOptions{})
		if err != nil && !apierrors.IsForbidden(err) && !apierrors.IsNotFound(err) {
			return fmt.Errorf("list ingresses: %w", err)
		}
		ips := nodeInternalIPs(nodes.Items)
		var rows [][6]string
		for _, svc := range services.Items {
			kind, _, _ := unstructured.NestedString(svc.Object, "spec", "type")
			endpoints, problem := serviceEndpoints(svc.GetAnnotations())
			rows = append(rows, [6]string{svc.GetNamespace(), svc.GetName(), kind, endpoints, serviceNodeEndpoints(svc, ips), problem})
		}
		if ingresses != nil {
			for _, ing := range ingresses.Items {
				// An Ingress load balancer keeps serving healthy paths while it reports a problem.
				endpoints, problem := ingressEndpoints(ing.GetAnnotations())
				rows = append(rows, [6]string{ing.GetNamespace(), ing.GetName(), "Ingress", endpoints, "-", problem})
			}
		}
		sort.Slice(rows, func(i, j int) bool { return rows[i][0]+"/"+rows[i][1] < rows[j][0]+"/"+rows[j][1] })
		table := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(table, "NAMESPACE\tNAME\tTYPE\tLOCAL_ENDPOINT\tNODE_ENDPOINTS\tERROR")
		for _, r := range rows {
			_, _ = fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\t%s\n", r[0], r[1], r[2], r[3], r[4], r[5])
		}
		return table.Flush()
	}}
}

var ingressResource = schema.GroupVersionResource{Group: "networking.k8s.io", Version: "v1", Resource: "ingresses"}

func ingressEndpoints(annotations map[string]string) (string, string) {
	problem := annotations[serviceexposure.ExposureErrorAnnotation]
	if annotations[serviceexposure.HostEndpointsAnnotation] == "" {
		return "-", problem
	}
	endpoints, invalid := hostEndpoints(annotations[serviceexposure.HostEndpointsAnnotation])
	if invalid != "" {
		return "-", invalid
	}
	return endpoints, problem
}

func serviceEndpoints(annotations map[string]string) (string, string) {
	problem := annotations[serviceexposure.ExposureErrorAnnotation]
	raw := annotations[serviceexposure.HostEndpointsAnnotation]
	if raw == "" || problem != "" {
		return "-", problem
	}
	return hostEndpoints(raw)
}

func hostEndpoints(raw string) (string, string) {
	var ports []serviceexposure.HostPort
	if err := json.Unmarshal([]byte(raw), &ports); err != nil || len(ports) == 0 {
		return "-", "invalid host-endpoints annotation"
	}
	endpoints := make([]string, 0, len(ports))
	for _, port := range ports {
		if port.HostPort < 1 || port.HostPort > 65535 {
			return "-", "invalid host-endpoints port"
		}
		endpoints = append(endpoints, fmt.Sprintf("127.0.0.1:%d", port.HostPort))
	}
	return strings.Join(endpoints, ","), ""
}

func nodeInternalIPs(nodes []unstructured.Unstructured) []string {
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].GetName() < nodes[j].GetName() })
	var ips []string
	for _, node := range nodes {
		addresses, _, _ := unstructured.NestedSlice(node.Object, "status", "addresses")
		for _, raw := range addresses {
			address, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			kind, _, _ := unstructured.NestedString(address, "type")
			ip, _, _ := unstructured.NestedString(address, "address")
			if kind == "InternalIP" && ip != "" {
				ips = append(ips, ip)
			}
		}
	}
	return ips
}

func serviceNodeEndpoints(svc unstructured.Unstructured, ips []string) string {
	ports, _, _ := unstructured.NestedSlice(svc.Object, "spec", "ports")
	var endpoints []string
	for _, raw := range ports {
		port, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		nodePort, _, _ := unstructured.NestedInt64(port, "nodePort")
		if nodePort < 1 || nodePort > 65535 {
			continue
		}
		for _, ip := range ips {
			endpoints = append(endpoints, net.JoinHostPort(ip, strconv.FormatInt(nodePort, 10)))
		}
	}
	if len(endpoints) == 0 {
		return "-"
	}
	return strings.Join(endpoints, ",")
}
