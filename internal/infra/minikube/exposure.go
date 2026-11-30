package minikube

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"time"

	dockerclient "github.com/docker/docker/client"
	"k8s.io/client-go/kubernetes"
	"k8s.io/minikube/pkg/minikube/config"

	"github.com/miciav/minikube-cloud-lab/internal/infra"
	"github.com/miciav/minikube-cloud-lab/internal/serviceexposure"
)

func (i *Infra) exposureClient(name string) (kubernetes.Interface, error) {
	cfg, err := managedConfig(name)
	if err != nil {
		return nil, err
	}
	cfg.Timeout = 5 * time.Second
	return kubernetes.NewForConfig(cfg)
}

// RunServiceExposure owns the polling worker until the daemon cancels it.
func (i *Infra) RunServiceExposure(ctx context.Context, lbs infra.LoadBalancerReporter) error {
	if i.network == "" {
		<-ctx.Done()
		return nil
	}
	client, err := dockerClient()
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()
	i.cleanupImageHelpersLogged(ctx, client)
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		if ctx.Err() != nil {
			return nil
		}
		// Capacity operations hold the same lock; exposure catches up after they finish.
		if libraryMu.TryLock() {
			tick, cancel := context.WithTimeout(ctx, 10*time.Second)
			err := i.reconcileServices(tick, client, lbs)
			cancel()
			libraryMu.Unlock()
			if err != nil && ctx.Err() == nil {
				slog.Warn("service exposure will retry", "error", err)
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

func (i *Infra) reconcileServices(ctx context.Context, client *dockerclient.Client, lbs infra.LoadBalancerReporter) error {
	if err := i.selectCluster(""); err != nil {
		return err
	}
	entries, err := os.ReadDir(config.ProfileFolderPath(""))
	if err != nil {
		return err
	}
	var failures []error
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if err := i.selectCluster(entry.Name()); err != nil {
			return err
		}
		profile, err := config.LoadProfile(entry.Name())
		if err != nil {
			failures = append(failures, err)
			continue
		}
		for _, node := range profile.Config.Nodes {
			if !node.ControlPlane || node.IP == "" {
				continue
			}
			kube, err := i.exposureClient(entry.Name())
			if err != nil {
				failures = append(failures, err)
				break
			}
			if i.relayImage == "" {
				hostname, err := os.Hostname()
				if err != nil {
					return err
				}
				cloud, err := client.ContainerInspect(ctx, hostname)
				if err != nil {
					failures = append(failures, err)
					break
				}
				// The cloud container's own image never changes while this process runs.
				i.relayImage = cloud.Image
			}
			manager := serviceexposure.NewManager(client, i.network, i.relayImage)
			failures = append(failures, serviceexposure.Reconcile(ctx, kube, manager, entry.Name(), node.IP))
			failures = append(failures, serviceexposure.ReconcileIngresses(ctx, kube, manager, entry.Name(), node.IP, lbs))
			break
		}
	}
	return errors.Join(failures...)
}

func (i *Infra) deleteServiceExposure(ctx context.Context, name string) error {
	if i.network == "" {
		return nil
	}
	client, err := dockerClient()
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()
	return serviceexposure.NewManager(client, i.network, "").DeleteCluster(ctx, name)
}
