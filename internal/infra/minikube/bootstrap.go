package minikube

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/docker/docker/api/types/network"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/minikube/pkg/drivers/kic"
	"k8s.io/minikube/pkg/kapi"
	"k8s.io/minikube/pkg/libmachine"
	"k8s.io/minikube/pkg/libmachine/host"
	"k8s.io/minikube/pkg/minikube/bootstrapper"
	"k8s.io/minikube/pkg/minikube/bootstrapper/bsutil/kverify"
	"k8s.io/minikube/pkg/minikube/cluster"
	"k8s.io/minikube/pkg/minikube/cni"
	"k8s.io/minikube/pkg/minikube/command"
	"k8s.io/minikube/pkg/minikube/config"
	"k8s.io/minikube/pkg/minikube/constants"
	"k8s.io/minikube/pkg/minikube/cruntime"
	"k8s.io/minikube/pkg/minikube/detect"
	"k8s.io/minikube/pkg/minikube/download"
	"k8s.io/minikube/pkg/minikube/driver"
	"k8s.io/minikube/pkg/minikube/kubeconfig"
	"k8s.io/minikube/pkg/minikube/localpath"
	"k8s.io/minikube/pkg/minikube/machine"
	"k8s.io/minikube/pkg/minikube/registry"
	"k8s.io/minikube/pkg/minikube/sysinit"
	"k8s.io/minikube/pkg/util"

	"github.com/miciav/minikube-cloud-lab/internal/serviceexposure"
)

// An explicit finite limit avoids ambiguous zero/unlimited PID handling in compatible engines.
func nodeDriverConfig(cc config.ClusterConfig, n config.Node) (*kic.Driver, error) {
	definition, err := registry.Driver("docker").Config(cc, n)
	if err != nil {
		return nil, err
	}
	d, ok := definition.(*kic.Driver)
	if !ok {
		return nil, fmt.Errorf("unexpected Docker driver configuration %T", definition)
	}
	if rootless(cc.KubernetesConfig) {
		d.NodeConfig.ExtraArgs = append(d.NodeConfig.ExtraArgs, "--pids-limit=4096")
	}
	return d, nil
}

// The node package wraps these primitives with CLI fatal exits, unsuitable for a daemon.
func provisionNode(ctx context.Context, cc *config.ClusterConfig, n *config.Node) (libmachine.API, *host.Host, command.Runner, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, err
	}
	if cc.Driver != "docker" || cc.StaticIP != "" {
		return nil, nil, nil, fmt.Errorf("only Docker with automatic node addresses is supported")
	}
	if err := checkBridgeNetwork(cc.Network); err != nil {
		return nil, nil, nil, err
	}
	if err := prepareBaseImage(ctx, cc); err != nil {
		return nil, nil, nil, err
	}
	if err := config.SaveNode(cc, n); err != nil {
		return nil, nil, nil, err
	}
	api, err := machine.NewAPIClient(options)
	if err != nil {
		return nil, nil, nil, err
	}
	definition, err := nodeDriverConfig(*cc, *n)
	if err != nil {
		return api, nil, nil, err
	}
	data, err := json.Marshal(definition)
	if err != nil {
		return api, nil, nil, err
	}
	h, err := api.NewHost("docker", data)
	if err != nil {
		return api, nil, nil, err
	}
	h.HostOptions.AuthOptions.CertDir = localpath.MiniPath()
	h.HostOptions.AuthOptions.StorePath = localpath.MiniPath()
	h.HostOptions.EngineOptions.InsecureRegistry = engineInsecureRegistries(*cc)
	if cc.Network != "" {
		h.Driver = privateSSHDriver{h.Driver}
	}
	if err := api.Create(h); err != nil {
		return api, h, nil, err
	}
	if rootless(cc.KubernetesConfig) && cc.Network != "" {
		if err := restoreRootlessMAC(ctx, config.MachineName(*cc, *n), cc.Network); err != nil {
			return api, h, nil, fmt.Errorf("preserve rootless node MAC: %w", err)
		}
	}
	r, err := machine.CommandRunner(h)
	if err != nil {
		return api, h, nil, err
	}
	n.IP, err = h.Driver.GetIP()
	if err != nil {
		return api, h, r, err
	}
	return api, h, r, config.SaveNode(cc, n)
}

// engineInsecureRegistries mirrors upstream engineOptions: the service CIDR first, then the profile's
// registries, which the provisioner renders as dockerd --insecure-registry flags.
func engineInsecureRegistries(cc config.ClusterConfig) []string {
	out := []string{constants.DefaultServiceCIDR}
	for _, r := range cc.InsecureRegistry {
		if !slices.Contains(out, r) {
			out = append(out, r)
		}
	}
	return out
}

// trustLabNetwork lets node runtimes pull over HTTP from registries on the lab network.
func (i *Infra) trustLabNetwork(ctx context.Context, cc *config.ClusterConfig) error {
	if i.network == "" {
		return nil
	}
	client, err := dockerClient()
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()
	n, err := client.NetworkInspect(ctx, i.network, network.InspectOptions{})
	if err != nil {
		return fmt.Errorf("inspect lab network: %w", err)
	}
	subnet, err := serviceexposure.ManagedSubnet(n)
	if err != nil {
		return err
	}
	if !slices.Contains(cc.InsecureRegistry, subnet.String()) {
		cc.InsecureRegistry = append(cc.InsecureRegistry, subnet.String())
	}
	return nil
}

func prepareBaseImage(ctx context.Context, cc *config.ClusterConfig) error {
	img, err := resolveBaseImage(ctx, cc.KicBaseImage)
	if err != nil {
		return err
	}
	cc.KicBaseImage = img
	return nil
}

// resolveBaseImage returns preferred, or a fallback kicbase, present in the daemon. Hold libraryMu.
func resolveBaseImage(ctx context.Context, preferred string) (string, error) {
	var failures []error
	for _, img := range append([]string{preferred}, kic.FallbackImages...) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if download.ImageExistsInDaemon(img) {
			return img, nil
		}
		if err := download.ImageToCache(img); err != nil {
			failures = append(failures, err)
			continue
		}
		loaded, err := download.CacheToDaemon(img)
		if err == nil {
			return loaded, nil
		}
		failures = append(failures, err)
	}
	return "", fmt.Errorf("prepare node image: %w", errors.Join(failures...))
}

func configureRuntime(ctx context.Context, cc config.ClusterConfig, r cruntime.CommandRunner) (cruntime.Manager, error) {
	version, err := util.ParseKubernetesVersion(cc.KubernetesConfig.KubernetesVersion)
	if err != nil {
		return nil, err
	}
	if err := cni.ConfigureLoopbackCNI(r, false); err != nil {
		return nil, err
	}
	if err := cni.ConfigureDefaultBridgeCNIs(r, cc.KubernetesConfig.NetworkPlugin); err != nil {
		return nil, err
	}
	cfg := cruntime.Config{Type: "containerd", Runner: r, ImageRepository: cc.KubernetesConfig.ImageRepository, KubernetesVersion: version, InsecureRegistry: cc.InsecureRegistry}
	containerd, err := cruntime.New(cfg)
	if err != nil {
		return nil, err
	}
	if err := containerd.Enable(false, detect.CgroupDriver(), rootless(cc.KubernetesConfig)); err != nil {
		return nil, err
	}
	if cc.KubernetesConfig.ContainerRuntime == "containerd" {
		if err := containerd.Enable(true, detect.CgroupDriver(), rootless(cc.KubernetesConfig)); err != nil {
			return nil, err
		}
		err := wait.PollUntilContextTimeout(ctx, time.Second, time.Minute, true, func(context.Context) (bool, error) { _, err := containerd.Version(); return err == nil, nil })
		return containerd, err
	}
	cfg.Type = "docker"
	cfg.NetworkPlugin = cc.KubernetesConfig.NetworkPlugin
	mirror := &dockerMirrorRunner{CommandRunner: r}
	cfg.Runner = mirror
	cr, err := cruntime.New(cfg)
	if err != nil {
		return nil, err
	}
	if err := cr.Enable(true, detect.CgroupDriver(), false); err != nil {
		return nil, err
	}
	if !mirror.applied {
		return nil, fmt.Errorf("minikube did not configure the Docker Hub mirror")
	}
	err = wait.PollUntilContextTimeout(ctx, time.Second, time.Minute, true, func(context.Context) (bool, error) { _, err := cr.Version(); return err == nil, nil })
	return cr, err
}

func startNode(ctx context.Context, cc *config.ClusterConfig, n *config.Node, api libmachine.API, h *host.Host, r command.Runner, providerIP string) (*kubeconfig.Settings, error) {
	cr, err := configureRuntime(ctx, *cc, r)
	if err != nil {
		return nil, err
	}
	ip, err := providerAddress(h, cc.Name, providerIP)
	if err != nil {
		return nil, err
	}
	if err := machine.AddHostAlias(r, cloudHostAlias, ip); err != nil {
		return nil, err
	}
	bs, err := cluster.Bootstrapper(api, "kubeadm", *cc, r)
	if err != nil {
		return nil, err
	}
	if !n.ControlPlane {
		if err := joinWorker(cc, n, api, bs, cr); err != nil {
			return nil, err
		}
		if err := labelNode(ctx, cc.Name, config.MachineName(*cc, *n), true); err != nil {
			return nil, err
		}
		return nil, verifyNodes(ctx, cc.Name, r)
	}
	settings, err := clusterSettings(cc, n, h, providerIP != "")
	if err != nil {
		return nil, err
	}
	if err := bs.UpdateCluster(*cc); err != nil {
		return nil, err
	}
	if err := bs.SetupCerts(*cc, *n, r); err != nil {
		return nil, err
	}
	if err := bs.StartCluster(*cc, options); err != nil {
		return nil, err
	}
	if err := kubeconfig.Update(settings); err != nil {
		return nil, err
	}
	if err := verifyNodes(ctx, cc.Name, r); err != nil {
		return nil, err
	}
	if err := configureClusterDNS(ctx, cc.Name, ip.String()); err != nil {
		return nil, err
	}
	if err := labelNode(ctx, cc.Name, config.MachineName(*cc, *n), false); err != nil {
		return nil, err
	}
	return settings, nil
}

func providerAddress(h *host.Host, name, providerIP string) (net.IP, error) {
	if providerIP != "" {
		return net.ParseIP(providerIP), nil
	}
	return cluster.HostIP(h, name)
}

// Keep minikube's default pressure check without its host-endpoint override.
func verifyNodes(ctx context.Context, name string, r command.Runner) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := sysinit.New(r).Start("kubelet"); err != nil {
		slog.Warn("ensure kubelet is started", "error", err)
	}
	client, err := kapi.Client(name)
	if err != nil {
		return err
	}
	return kverify.NodePressure(client)
}

func joinWorker(cc *config.ClusterConfig, n *config.Node, api libmachine.API, bs bootstrapper.Bootstrapper, cr cruntime.Manager) error {
	cp, err := config.ControlPlane(*cc)
	if err != nil {
		return err
	}
	cpHost, err := machine.LoadHost(api, config.MachineName(*cc, cp))
	if err != nil {
		return err
	}
	if cc.Network != "" {
		cpHost.Driver = privateSSHDriver{cpHost.Driver}
	}
	cpRunner, err := machine.CommandRunner(cpHost)
	if err != nil {
		return err
	}
	if err := bs.SetupCerts(*cc, *n, cpRunner); err != nil {
		return err
	}
	if err := bs.UpdateNode(*cc, *n, cr); err != nil {
		return err
	}
	cpBootstrapper, err := cluster.Bootstrapper(api, "kubeadm", *cc, cpRunner)
	if err != nil {
		return err
	}
	token, err := cpBootstrapper.GenerateToken(*cc)
	if err != nil {
		return err
	}
	if err := bs.JoinCluster(*cc, *n, token); err != nil {
		return err
	}
	if err := cpBootstrapper.LabelAndUntaintNode(*cc, *n); err != nil {
		return err
	}
	return nil
}

func clusterSettings(cc *config.ClusterConfig, n *config.Node, h *host.Host, internal bool) (*kubeconfig.Settings, error) {
	ip, port := n.IP, n.Port
	if !internal {
		var err error
		ip, _, port, err = driver.ControlPlaneEndpoint(cc, n, h.DriverName)
		if err != nil {
			return nil, err
		}
	}
	s := &kubeconfig.Settings{ClusterName: cc.Name, Namespace: "default", ClusterServerAddress: "https://" + net.JoinHostPort(ip, strconv.Itoa(port)), ClientCertificate: localpath.ClientCert(cc.Name), ClientKey: localpath.ClientKey(cc.Name), CertificateAuthority: localpath.CACert(), KeepContext: false, EmbedCerts: true}
	s.SetPath(kubeconfig.PathFromEnv())
	return s, nil
}

func configureClusterDNS(ctx context.Context, name, ip string) error {
	c, err := managedClient(name)
	if err != nil {
		return err
	}
	cm, err := c.CoreV1().ConfigMaps("kube-system").Get(ctx, "coredns", metav1.GetOptions{})
	if err != nil {
		return err
	}
	core := cm.Data["Corefile"]
	if !strings.Contains(core, cloudHostAlias) {
		switch {
		case strings.Contains(core, "hosts {"):
			cm.Data["Corefile"] = strings.Replace(core, "hosts {", fmt.Sprintf("hosts {\n %s %s", ip, cloudHostAlias), 1)
		case strings.Contains(core, "forward ."):
			cm.Data["Corefile"] = strings.Replace(core, "forward .", fmt.Sprintf("hosts {\n %s %s\n fallthrough\n }\n forward .", ip, cloudHostAlias), 1)
		default:
			return fmt.Errorf("cluster %s: unsupported CoreDNS configuration", name)
		}
		if _, err := c.CoreV1().ConfigMaps("kube-system").Update(ctx, cm, metav1.UpdateOptions{}); err != nil {
			return err
		}
	}
	return nil
}

// cloudHostAlias is the name nodes and Pods use to reach the cloud API on the lab network.
const cloudHostAlias = "cloud.cloudlab.internal"

// minikubeNodeLabels are set by the minikube bootstrapper; the lab shows only cloud labels.
var minikubeNodeLabels = []string{"name", "primary", "version", "commit", "updated_at"}

// labelNode removes the minikube bootstrapper labels and, on workers, adds the worker role.
func labelNode(ctx context.Context, cluster, name string, worker bool) error {
	client, err := kapi.Client(cluster)
	if err != nil {
		return err
	}
	labels := map[string]any{}
	for _, key := range minikubeNodeLabels {
		labels["minikube.k8s.io/"+key] = nil // a merge-patch null deletes the label
	}
	if worker {
		labels["node-role.kubernetes.io/worker"] = "worker"
	}
	patch, _ := json.Marshal(map[string]any{"metadata": map[string]any{"labels": labels}})
	if _, err := client.CoreV1().Nodes().Patch(ctx, name, types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
		return fmt.Errorf("label node %s: %w", name, err)
	}
	return nil
}
