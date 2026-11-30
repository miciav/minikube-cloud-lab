package cloud

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/miciav/minikube-cloud-lab/internal/infra"
)

// LoadBalancer is the cloud record of one Ingress HTTP load balancer.
type LoadBalancer struct {
	Name          string     `json:"name"`
	Cluster       string     `json:"cluster"`
	Ingress       string     `json:"ingress"`
	UID           string     `json:"uid"`
	Address       string     `json:"address"`
	LocalEndpoint string     `json:"localEndpoint"`
	Rules         int        `json:"rules"`
	Status        string     `json:"status"`
	Error         string     `json:"error,omitempty"`
	CreatedAt     time.Time  `json:"createdAt"`
	DeletedAt     *time.Time `json:"deletedAt,omitempty"`
}

const loadBalancerRequester = "cloud"

// The exposure worker reports load balancer transitions to the Service.
var _ infra.LoadBalancerReporter = (*Service)(nil)

func loadBalancerName(uid string) string {
	hex := strings.ReplaceAll(uid, "-", "")
	return "lb-" + hex[:min(8, len(hex))]
}

// openLoadBalancer returns the record of a load balancer that still exists.
func (st *snapshot) openLoadBalancer(uid string) *LoadBalancer {
	for i := range st.LoadBalancers {
		if st.LoadBalancers[i].UID == uid && st.LoadBalancers[i].DeletedAt == nil {
			return &st.LoadBalancers[i]
		}
	}
	return nil
}

func (st *snapshot) closeLoadBalancers(keep func(LoadBalancer) bool, now time.Time) bool {
	changed := false
	for i := range st.LoadBalancers {
		if lb := &st.LoadBalancers[i]; lb.DeletedAt == nil && !keep(*lb) {
			lb.DeletedAt = &now
			changed = true
		}
	}
	return changed
}

// observe copies the observed state into the record; problems make it ERROR.
func (lb *LoadBalancer) observe(o infra.LoadBalancer) {
	lb.Rules, lb.Error, lb.Status = o.Rules, o.Error, "ACTIVE"
	if o.IP != "" {
		lb.Address = o.IP
	}
	if o.HostPort > 0 {
		lb.LocalEndpoint = fmt.Sprintf("127.0.0.1:%d", o.HostPort)
	}
	if o.Error != "" {
		lb.Status = "ERROR"
	}
}

// LoadBalancers lists the load balancers that still exist, by cluster and name.
func (s *Service) LoadBalancers() []LoadBalancer {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []LoadBalancer
	for _, lb := range s.state.LoadBalancers {
		if lb.DeletedAt == nil {
			out = append(out, lb)
		}
	}
	slices.SortFunc(out, func(a, b LoadBalancer) int {
		return strings.Compare(a.Cluster+"/"+a.Name, b.Cluster+"/"+b.Name)
	})
	return out
}

// BeginLoadBalancer persists the record and, for a real transition, the operation before
// the exposure worker touches Docker. It takes only s.mu: the worker holds the library lock.
func (s *Service) BeginLoadBalancer(kind string, lb infra.LoadBalancer) func(infra.LoadBalancer, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.state.clone()
	opID := ""
	record := next.openLoadBalancer(lb.UID)
	switch {
	case kind == infra.LoadBalancerCreate && record == nil:
		created := LoadBalancer{Name: loadBalancerName(lb.UID), Cluster: lb.Cluster, Ingress: lb.Namespace + "/" + lb.Ingress, UID: lb.UID, CreatedAt: time.Now().UTC()}
		created.observe(lb)
		next.LoadBalancers = append(next.LoadBalancers, created)
		opID = next.newOperation(kind, created.Name, loadBalancerRequester).ID
	case kind == infra.LoadBalancerDelete && record != nil:
		opID = next.newOperation(kind, record.Name, loadBalancerRequester).ID
	}
	if opID != "" {
		if err := s.store(next); err != nil {
			s.logger.Error("persist load balancer operation", "error", err)
			opID = ""
		}
	}
	return func(done infra.LoadBalancer, err error) { s.finishLoadBalancer(kind, opID, done, err) }
}

func (s *Service) finishLoadBalancer(kind, opID string, done infra.LoadBalancer, failure error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.state.clone()
	now := time.Now().UTC()
	if record := next.openLoadBalancer(done.UID); record != nil {
		switch {
		case failure != nil:
			record.Status, record.Error = "ERROR", failure.Error()
		case kind == infra.LoadBalancerDelete:
			record.DeletedAt = &now
		default:
			record.observe(done)
		}
	}
	if opID != "" {
		op := next.operation(opID)
		op.EndedAt, op.Status = &now, "DONE"
		if failure != nil {
			op.Status, op.Error = "ERROR", failure.Error()
		}
	}
	if err := s.store(next); err != nil {
		s.logger.Error("persist load balancer outcome", "error", err)
	}
}

// ObserveLoadBalancer refreshes an existing record without recording an operation.
func (s *Service) ObserveLoadBalancer(lb infra.LoadBalancer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	current := s.state.openLoadBalancer(lb.UID)
	if current == nil {
		return
	}
	updated := *current
	updated.observe(lb)
	if updated == *current {
		return
	}
	next := s.state.clone()
	*next.openLoadBalancer(lb.UID) = updated
	if err := s.store(next); err != nil {
		s.logger.Error("persist load balancer observation", "error", err)
	}
}

// CloseMissingLoadBalancers closes the cluster's records whose Ingress has no load balancer.
func (s *Service) CloseMissingLoadBalancers(cluster string, keep []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.state.clone()
	if !next.closeLoadBalancers(func(lb LoadBalancer) bool { return lb.Cluster != cluster || slices.Contains(keep, lb.UID) }, time.Now().UTC()) {
		return
	}
	if err := s.store(next); err != nil {
		s.logger.Error("persist closed load balancers", "error", err)
	}
}
