package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"
	"google.golang.org/grpc"

	"github.com/miciav/minikube-cloud-lab/internal/api"
	"github.com/miciav/minikube-cloud-lab/internal/cloud"
	"github.com/miciav/minikube-cloud-lab/internal/externalgrpc"
	"github.com/miciav/minikube-cloud-lab/internal/infra"
	"github.com/miciav/minikube-cloud-lab/internal/storage"
	protos "github.com/miciav/minikube-cloud-lab/proto"
)

func serveCommand(factory func(string) (infra.Infra, error)) *cobra.Command {
	var dataDir, apiAddr, grpcAddr string
	command := &cobra.Command{Use: "serve", Short: "Run the cloud service", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		storageIP := configuredStorageServer()
		if storageIP != "" && net.ParseIP(storageIP) == nil {
			return fmt.Errorf("invalid storage server address")
		}
		httpListener, err := (&net.ListenConfig{}).Listen(cmd.Context(), "tcp", apiAddr)
		if err != nil {
			return err
		}
		defer func() { _ = httpListener.Close() }()
		grpcListener, err := (&net.ListenConfig{}).Listen(cmd.Context(), "tcp", grpcAddr)
		if err != nil {
			return err
		}
		defer func() { _ = grpcListener.Close() }()
		logger := slog.New(slog.NewTextHandler(cmd.ErrOrStderr(), nil))
		slog.SetDefault(logger)
		inf, err := factory(dataDir)
		if err != nil {
			return err
		}
		svc, err := cloud.NewService(inf, dataDir, logger)
		if err != nil {
			return err
		}
		if err := configureStorage(svc, dataDir, storageIP); err != nil {
			return err
		}
		logRegistries(logger, "started", svc.StartRegistries(cmd.Context()))

		svc.ConfigureInstanceGroupRouting(os.Getenv("CLOUD_INSTANCE_LB_URL"), os.Getenv("CLOUD_INSTANCE_METRICS_URL"), os.Getenv("CLOUD_INSTANCE_AUTOSCALER_URL"))

		workerCtx, stopWorker := context.WithCancel(cmd.Context())
		workerDone := make(chan struct{})
		go func() {
			defer close(workerDone)
			if err := inf.RunServiceExposure(workerCtx, noLoadBalancerRecords{}); err != nil && workerCtx.Err() == nil {
				logger.Error("service exposure stopped", "error", err)
			}
		}()
		storageDone := make(chan struct{})
		if storageIP == "" {
			close(storageDone)
		} else {
			go func() {
				defer close(storageDone)
				if err := svc.RunStorage(workerCtx, storageIP); err != nil && workerCtx.Err() == nil {
					logger.Error("storage worker stopped", "error", err)
				}
			}()
		}
		groupDone := make(chan struct{})
		go func() {
			defer close(groupDone)
			svc.RunInstanceGroups(workerCtx)
		}()
		defer func() { stopWorker(); <-workerDone; <-storageDone; <-groupDone }()
		management := &http.Server{Handler: api.NewServer(svc), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: time.Minute}
		rpc := grpc.NewServer()
		protos.RegisterCloudProviderServer(rpc, externalgrpc.New(svc, logger))
		failures := make(chan error, 2)
		go func() { failures <- management.Serve(httpListener) }()
		go func() { failures <- rpc.Serve(grpcListener) }()
		logger.Info("cloud ready", "api", httpListener.Addr(), "externalgrpc", grpcListener.Addr())
		var serveErr error
		select {
		case <-cmd.Context().Done():
		case serveErr = <-failures:
		}
		stopRegistries(svc, logger) // before the API closes, inside the Compose grace period
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		shutdownErr := management.Shutdown(shutdown)
		rpc.Stop()
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) && !errors.Is(serveErr, grpc.ErrServerStopped) {
			return serveErr
		}
		return shutdownErr
	}}
	command.Flags().StringVar(&dataDir, "data-dir", filepath.Join(os.Getenv("HOME"), ".minikube-cloud-lab"), "Cloud state directory")
	command.Flags().StringVar(&apiAddr, "api", "127.0.0.1:8080", "Management HTTP listen address")
	command.Flags().StringVar(&grpcAddr, "grpc", "0.0.0.0:9090", "Cluster Autoscaler gRPC listen address")
	return command
}

// stopRegistries removes registry containers with a fresh context, since the command's is already cancelled.
func stopRegistries(svc *cloud.Service, logger *slog.Logger) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	logRegistries(logger, "stopped", svc.StopRegistries(ctx))
}

// logRegistries reports a registry lifetime failure without stopping the cloud.
func logRegistries(logger *slog.Logger, action string, err error) {
	if err != nil {
		logger.Error("registries not fully "+action, "error", err)
	}
}

func configureStorage(svc *cloud.Service, dataDir, server string) error {
	if server == "" {
		return nil
	}
	total := os.Getenv("CLOUD_STORAGE_CAPACITY")
	if total == "" {
		total = "20Gi"
	}
	if os.Getenv("CLOUD_STORAGE_VOLUME") != "" {
		return svc.ConfigureDirectoryStorage(filepath.Join(dataDir, "storage", "volumes"), total)
	}
	return svc.ConfigureStorage(storage.NewClient(filepath.Join(dataDir, "storage", "control.sock")), total, server)
}

func configuredStorageServer() string {
	if os.Getenv("CLOUD_STORAGE_VOLUME") != "" {
		return "127.0.0.1"
	}
	return os.Getenv("CLOUD_NFS_IP")
}

// noLoadBalancerRecords stands in until the cloud Service records load balancers.
type noLoadBalancerRecords struct{}

func (noLoadBalancerRecords) BeginLoadBalancer(string, infra.LoadBalancer) func(infra.LoadBalancer, error) {
	return func(infra.LoadBalancer, error) {}
}
func (noLoadBalancerRecords) ObserveLoadBalancer(infra.LoadBalancer)     {}
func (noLoadBalancerRecords) CloseMissingLoadBalancers(string, []string) {}
