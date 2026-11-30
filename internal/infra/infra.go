// Package infra defines the cloud's infrastructure boundary.
package infra

import (
	"context"
	"errors"
	"time"
)

type (
	// MachineShape specifies the resources of each machine.
	MachineShape struct{ CPUs, MemoryMiB int }
	// ClusterSpec describes a cluster requested from the backend.
	ClusterSpec struct {
		Name, KubernetesVersion string
		Shape                   MachineShape
		NodeLabels              map[string]string
	}
)

// Machine is the observed state of an infrastructure instance.
type Machine struct {
	Name                  string
	ControlPlane, Running bool
}

// InstanceSpec describes a standalone instance requested from the backend.
type InstanceSpec struct {
	Name, Image   string // Image is a catalog name such as "debian-12".
	Shape         MachineShape
	GroupID       string
	Bootstrap     string
	SSHUser       string
	UserData      string
	Custom        bool   // Image names a personal image.
	AuthorizedKey string // One authorized_keys line.
}

// Instance is the observed state of a standalone instance.
type Instance struct {
	Name, IP, HostKey, GroupID string
	Running                    bool
}

// ErrDiskBusy indicates a data disk is still held open in a guest.
var ErrDiskBusy = errors.New("disk is busy")

// Instances manages standalone instances, separately from clusters.
type Instances interface {
	CreateInstance(context.Context, InstanceSpec) (Instance, error)
	StartInstance(context.Context, string) (Instance, error)
	StopInstance(context.Context, string) error
	DeleteInstance(context.Context, string) error // An absent instance is success.
	Instances(context.Context) ([]Instance, error)
	DeleteOwnedInstance(context.Context, string, string) error
	InstanceLoadBalancerRunning(context.Context) (bool, error)
}

// ImageSpec describes a personal image captured from a stopped standalone instance.
type ImageSpec struct {
	Name, Instance string
	SSHUser        string
	SourceKey      string // authorized_keys line the cloud installed on the source instance
}

// CapturedImage is what a capture observed.
type CapturedImage struct {
	Bytes     int64
	CloudInit bool
}

// Images manages personal images captured from standalone instances.
type Images interface {
	CaptureImage(context.Context, ImageSpec) (CapturedImage, error)
	DeleteImage(context.Context, string) error         // An absent image is success.
	ImageExists(context.Context, string) (bool, error) // Both the image and its /var volume.
}

// RegistrySpec describes a container registry and its two accounts.
type RegistrySpec struct {
	Name                   string
	PushUser, PushPassword string // read/write
	PullUser, PullPassword string // read-only
}

// RegistryInfo is the observed state of a registry container.
type RegistryInfo struct {
	Name, IP string
	Running  bool
}

// RegistryImage is one tag stored in a registry.
type RegistryImage struct {
	Repository string    `json:"repository"`
	Tag        string    `json:"tag"`
	Bytes      int64     `json:"bytes"`
	Pushed     time.Time `json:"pushed"`
}

// Registries manages container registries whose data outlives their containers.
type Registries interface {
	CreateRegistry(context.Context, RegistrySpec) (RegistryInfo, error) // Creates or replaces the container on existing data.
	DeleteRegistry(context.Context, string) error                       // Removes container and data; an absent registry is success.
	StopRegistries(context.Context) error                               // Removes every registry container and keeps the data.
	RegistryImages(context.Context, RegistrySpec) ([]RegistryImage, error)
	RegistryBytes(context.Context, string) (int64, error)
}

// Operation types of Ingress load balancers, recorded with requester cloud.
const (
	LoadBalancerCreate = "CREATE_LOAD_BALANCER"
	LoadBalancerDelete = "DELETE_LOAD_BALANCER"
)

// LoadBalancer is the observed state of one Ingress load balancer.
type LoadBalancer struct {
	Cluster, Namespace, Ingress, UID, IP string
	HostPort                             int32
	Rules                                int
	Error                                string // joined problems; empty when healthy
}

// LoadBalancerReporter receives load balancer transitions from the exposure worker.
// Implementations must not block on student operations: the worker holds the library lock.
type LoadBalancerReporter interface {
	// BeginLoadBalancer persists what must exist before the Docker mutation and returns its completion.
	BeginLoadBalancer(kind string, lb LoadBalancer) (finish func(LoadBalancer, error))
	// ObserveLoadBalancer refreshes the record of an existing relay without recording an operation.
	ObserveLoadBalancer(lb LoadBalancer)
	// CloseMissingLoadBalancers closes records of the cluster whose UID is not kept, after a complete Ingress list.
	CloseMissingLoadBalancers(cluster string, keep []string)
}

// Infra manages cluster and machine lifecycles.
type Infra interface {
	RunServiceExposure(context.Context, LoadBalancerReporter) error
	CreateCluster(context.Context, ClusterSpec) error
	DeleteCluster(context.Context, string) error
	AddMachine(context.Context, string) (Machine, error)
	DeleteMachine(context.Context, string, string) error
	Machines(context.Context, string) ([]Machine, error)
	Kubeconfig(context.Context, string) ([]byte, error)
}
