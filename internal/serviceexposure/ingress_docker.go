package serviceexposure

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"strconv"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/go-connections/nat"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/types"
)

// IngressRelayType is the typeLabel value of Ingress relays; Service paths skip them.
const IngressRelayType = "Ingress"

// IngressStatus is the observed address and localhost port of one Ingress load balancer.
type IngressStatus struct {
	IP       string
	HostPort int32
}

var ingressPort = nat.Port(strconv.Itoa(IngressListenPort) + "/tcp")

// errUnusableRelay marks a relay that must be replaced; other errors are transient and keep it.
var errUnusableRelay = errors.New("unusable ingress relay")

// IngressRelay is one Ingress relay container and its managed address.
type IngressRelay struct{ ID, IP string }

// IngressRelays maps Ingress UID to its relay for one cluster.
func (m *Manager) IngressRelays(ctx context.Context, cluster string) (map[types.UID]IngressRelay, error) {
	if cluster == "" {
		return nil, fmt.Errorf("cluster ownership is required")
	}
	rows, err := m.relays(ctx)
	if err != nil {
		return nil, err
	}
	out := map[types.UID]IngressRelay{}
	for _, c := range rows {
		if c.Labels[clusterLabel] == cluster && c.Labels[typeLabel] == IngressRelayType {
			out[types.UID(c.Labels[uidLabel])] = IngressRelay{ID: c.ID, IP: c.Labels[ipLabel]}
		}
	}
	return out, nil
}

// RemoveIngress deletes one Ingress relay container.
func (m *Manager) RemoveIngress(ctx context.Context, containerID string) error {
	return m.remove(ctx, containerID)
}

// EnsureIngress keeps one relay per Ingress UID. Rule changes are copied into the running
// relay, so its address and localhost port survive edits; only an unusable relay is recreated.
func (m *Manager) EnsureIngress(ctx context.Context, cluster string, ing *networkingv1.Ingress, routes Routes, controlPlaneIP string) (IngressStatus, error) {
	if cluster == "" || m.network == "" || m.image == "" || ing == nil || ing.UID == "" {
		return IngressStatus{}, fmt.Errorf("ingress relay requires cluster, network, image and Ingress UID")
	}
	rules, err := json.Marshal(routes)
	if err != nil {
		return IngressStatus{}, err
	}
	n, err := m.client.NetworkInspect(ctx, m.network, network.InspectOptions{})
	if err != nil {
		return IngressStatus{}, err
	}
	prefix, err := relayPrefix(n, controlPlaneIP)
	if err != nil {
		return IngressStatus{}, err
	}
	relays, err := m.relays(ctx)
	if err != nil {
		return IngressStatus{}, err
	}
	reserved := map[string]bool{}
	var own []string
	for _, c := range relays {
		if c.Labels[clusterLabel] != cluster || c.Labels[uidLabel] != string(ing.UID) || c.Labels[typeLabel] != IngressRelayType {
			reserved[c.Labels[ipLabel]] = true
			continue
		}
		own = append(own, c.ID)
	}
	status, adopted, previousPort, err := m.adoptIngress(ctx, own, rules, n)
	if adopted || err != nil {
		return status, err
	}
	ip, err := freeRelayIP(n, prefix, reserved)
	if err != nil {
		return IngressStatus{}, err
	}
	status, err = m.createIngress(ctx, cluster, ing.UID, ip.String(), previousPort, rules)
	if err != nil && previousPort != "" {
		// The previous localhost port may have been taken meanwhile; accept a new one.
		status, err = m.createIngress(ctx, cluster, ing.UID, ip.String(), "", rules)
	}
	return status, err
}

// adoptIngress keeps a usable relay of the Ingress and removes unusable ones, remembering
// their host port; transient Docker errors keep the relay and are returned.
func (m *Manager) adoptIngress(ctx context.Context, ids []string, rules []byte, n network.Inspect) (IngressStatus, bool, string, error) {
	previousPort := ""
	for _, id := range ids {
		status, port, err := m.observeIngress(ctx, id)
		if err == nil {
			return status, true, "", m.syncRules(ctx, id, rules)
		}
		if !errors.Is(err, errUnusableRelay) {
			return IngressStatus{}, false, "", err
		}
		if port != "" {
			previousPort = port
		}
		if err := m.remove(ctx, id); err != nil {
			return IngressStatus{}, false, "", err
		}
		delete(n.Containers, id)
	}
	return IngressStatus{}, false, previousPort, nil
}

func (m *Manager) createIngress(ctx context.Context, cluster string, uid types.UID, ip, hostPort string, rules []byte) (IngressStatus, error) {
	nameHash := sha256.Sum256([]byte(m.network + "/" + cluster + "/" + string(uid)))
	created, err := m.client.ContainerCreate(ctx, &container.Config{
		Image: m.image, Entrypoint: []string{"cloud"}, Cmd: []string{"ingress-proxy", "--rules", IngressRulesPath},
		ExposedPorts: nat.PortSet{ingressPort: struct{}{}},
		Labels:       map[string]string{ownerLabel: "true", networkLabel: m.network, clusterLabel: cluster, uidLabel: string(uid), ipLabel: ip, typeLabel: IngressRelayType},
	}, &container.HostConfig{
		PortBindings:  nat.PortMap{ingressPort: {{HostIP: "127.0.0.1", HostPort: hostPort}}},
		RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyUnlessStopped},
		Sysctls:       map[string]string{"net.ipv4.ip_unprivileged_port_start": "0"},
	}, &network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{m.network: {IPAMConfig: &network.EndpointIPAMConfig{IPv4Address: ip}}}}, nil, fmt.Sprintf("cloudlab-ing-%x", nameHash[:10]))
	if err != nil {
		return IngressStatus{}, err
	}
	// The proxy refuses to start without rules, so they are copied before the first start.
	if err := m.copyRules(ctx, created.ID, rules); err != nil {
		return IngressStatus{}, errors.Join(err, m.remove(ctx, created.ID))
	}
	status, _, err := m.observeIngress(ctx, created.ID)
	if err != nil {
		return IngressStatus{}, errors.Join(err, m.remove(ctx, created.ID))
	}
	return status, nil
}

// observeIngress starts a stopped relay and validates it; the returned host port is set
// whenever the binding is readable, so a replacement can try to keep it.
func (m *Manager) observeIngress(ctx context.Context, id string) (IngressStatus, string, error) {
	observed, err := m.client.ContainerInspect(ctx, id)
	if cerrdefs.IsNotFound(err) {
		return IngressStatus{}, "", fmt.Errorf("%w: %w", errUnusableRelay, err)
	}
	if err != nil {
		return IngressStatus{}, "", err
	}
	port := ""
	if observed.NetworkSettings != nil {
		if b := observed.NetworkSettings.Ports[ingressPort]; len(b) == 1 {
			port = b[0].HostPort
		}
	}
	// The resolved image ID, not the echoed reference, which Podman may spell differently.
	if observed.ContainerJSONBase == nil || observed.Image != m.image || observed.Config == nil {
		return IngressStatus{}, port, fmt.Errorf("%w: it runs an outdated image", errUnusableRelay)
	}
	if observed.State == nil || !observed.State.Running {
		if err := m.client.ContainerStart(ctx, id, container.StartOptions{}); err != nil {
			return IngressStatus{}, port, fmt.Errorf("%w: start: %w", errUnusableRelay, err)
		}
		if observed, err = m.client.ContainerInspect(ctx, id); err != nil {
			return IngressStatus{}, port, err
		}
	}
	status, err := m.ingressEndpoint(observed)
	return status, port, err
}

// ingressEndpoint validates the relay's managed address and exclusive localhost binding.
func (m *Manager) ingressEndpoint(observed container.InspectResponse) (IngressStatus, error) {
	if observed.NetworkSettings == nil || observed.NetworkSettings.Networks[m.network] == nil {
		return IngressStatus{}, fmt.Errorf("%w: it is missing its managed network", errUnusableRelay)
	}
	ip := observed.NetworkSettings.Networks[m.network].IPAddress
	if ip == "" || observed.Config.Labels[ipLabel] != ip {
		return IngressStatus{}, fmt.Errorf("%w: its address differs from its managed allocation", errUnusableRelay)
	}
	b := observed.NetworkSettings.Ports[ingressPort]
	if len(b) != 1 || b[0].HostIP != "127.0.0.1" {
		return IngressStatus{}, fmt.Errorf("%w: it has no exclusive localhost binding", errUnusableRelay)
	}
	hostPort, err := strconv.ParseInt(b[0].HostPort, 10, 32)
	if err != nil || hostPort < 1 || hostPort > 65535 {
		return IngressStatus{}, fmt.Errorf("%w: it has an invalid host binding", errUnusableRelay)
	}
	return IngressStatus{IP: ip, HostPort: int32(hostPort)}, nil
}

// syncRules copies the rules only when they differ from the file inside the relay.
func (m *Manager) syncRules(ctx context.Context, id string, rules []byte) error {
	if current, err := m.readRules(ctx, id); err == nil && bytes.Equal(current, rules) {
		return nil
	}
	return m.copyRules(ctx, id, rules)
}

func (m *Manager) readRules(ctx context.Context, id string) ([]byte, error) {
	rc, _, err := m.client.CopyFromContainer(ctx, id, IngressRulesPath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()
	tr := tar.NewReader(rc)
	if _, err := tr.Next(); err != nil {
		return nil, err
	}
	return io.ReadAll(io.LimitReader(tr, 1<<20))
}

func (m *Manager) copyRules(ctx context.Context, id string, rules []byte) error {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{Name: path.Base(IngressRulesPath), Mode: 0o644, Size: int64(len(rules))}); err != nil {
		return err
	}
	if _, err := tw.Write(rules); err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return m.client.CopyToContainer(ctx, id, path.Dir(IngressRulesPath), &buf, container.CopyToContainerOptions{})
}
