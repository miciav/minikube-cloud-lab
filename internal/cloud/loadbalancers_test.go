package cloud_test

import (
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/miciav/minikube-cloud-lab/internal/cloud"
	"github.com/miciav/minikube-cloud-lab/internal/infra"
)

func lbFor(uid string) infra.LoadBalancer {
	return infra.LoadBalancer{Cluster: "demo", Namespace: "default", Ingress: "example-ingress", UID: uid, Rules: 1}
}

func activeLB(uid string) infra.LoadBalancer {
	lb := lbFor(uid)
	lb.IP, lb.HostPort = "172.30.1.1", 40080
	return lb
}

func lbOperations(s *cloud.Service) []cloud.Operation {
	var out []cloud.Operation
	for _, op := range s.Operations() {
		if strings.HasSuffix(op.Type, "_LOAD_BALANCER") {
			out = append(out, op)
		}
	}
	return out
}

const uid1 = "0a1b2c3d-4e5f-6789-abcd-ef0123456789"

func TestBeginLoadBalancerCreatesRecordAndOperation(t *testing.T) {
	s, _, dir := newService(t)
	finish := s.BeginLoadBalancer(infra.LoadBalancerCreate, lbFor(uid1))
	persisted, err := os.ReadFile(filepath.Join(dir, "state.json")) // #nosec G304 -- test temp dir
	if err != nil || !strings.Contains(string(persisted), `"type":"CREATE_LOAD_BALANCER"`) || !strings.Contains(string(persisted), `"status":"RUNNING"`) {
		t.Fatalf("operation not persisted before the mutation: %v %s", err, persisted)
	}
	ops := lbOperations(s)
	if len(ops) != 1 || ops[0].Target != "lb-0a1b2c3d" || ops[0].Requester != "cloud" || ops[0].Status != "RUNNING" {
		t.Fatalf("operation %+v", ops)
	}
	finish(activeLB(uid1), nil)
	ops = lbOperations(s)
	lbs := s.LoadBalancers()
	if ops[0].Status != "DONE" || len(lbs) != 1 {
		t.Fatalf("after finish: ops=%+v lbs=%+v", ops, lbs)
	}
	got := lbs[0]
	if got.Name != "lb-0a1b2c3d" || got.Cluster != "demo" || got.Ingress != "default/example-ingress" || got.Address != "172.30.1.1" ||
		got.LocalEndpoint != "127.0.0.1:40080" || got.Rules != 1 || got.Status != "ACTIVE" || got.CreatedAt.IsZero() {
		t.Fatalf("record %+v", got)
	}
}

func TestBeginLoadBalancerFailureRecordsOneError(t *testing.T) {
	s, _, _ := newService(t)
	s.BeginLoadBalancer(infra.LoadBalancerCreate, lbFor(uid1))(lbFor(uid1), errors.New("port is already allocated"))
	ops := lbOperations(s)
	if len(ops) != 1 || ops[0].Status != "ERROR" || !strings.Contains(ops[0].Error, "port is already allocated") {
		t.Fatalf("failed create: %+v", ops)
	}
	if lbs := s.LoadBalancers(); len(lbs) != 1 || lbs[0].Status != "ERROR" || !strings.Contains(lbs[0].Error, "port is already allocated") {
		t.Fatalf("record after failure: %+v", lbs)
	}
	s.BeginLoadBalancer(infra.LoadBalancerCreate, lbFor(uid1))(activeLB(uid1), nil)
	if ops := lbOperations(s); len(ops) != 1 {
		t.Fatalf("retry recorded another operation: %+v", ops)
	}
	if lbs := s.LoadBalancers(); lbs[0].Status != "ACTIVE" || lbs[0].Error != "" || lbs[0].LocalEndpoint != "127.0.0.1:40080" {
		t.Fatalf("record after retry: %+v", lbs)
	}
}

func TestBeginLoadBalancerExistingRecordRecordsNoOperation(t *testing.T) {
	s, _, _ := newService(t)
	s.BeginLoadBalancer(infra.LoadBalancerCreate, lbFor(uid1))(activeLB(uid1), nil)
	recreated := activeLB(uid1)
	recreated.HostPort = 40081
	s.BeginLoadBalancer(infra.LoadBalancerCreate, lbFor(uid1))(recreated, nil)
	if ops := lbOperations(s); len(ops) != 1 {
		t.Fatalf("re-adoption recorded an operation: %+v", ops)
	}
	if lbs := s.LoadBalancers(); len(lbs) != 1 || lbs[0].LocalEndpoint != "127.0.0.1:40081" {
		t.Fatalf("record %+v", lbs)
	}
}

func TestBeginLoadBalancerDelete(t *testing.T) {
	s, _, _ := newService(t)
	s.BeginLoadBalancer(infra.LoadBalancerCreate, lbFor(uid1))(activeLB(uid1), nil)
	s.BeginLoadBalancer(infra.LoadBalancerDelete, lbFor(uid1))(lbFor(uid1), nil)
	ops := lbOperations(s)
	if len(ops) != 2 || ops[0].Type != infra.LoadBalancerDelete || ops[0].Status != "DONE" || len(s.LoadBalancers()) != 0 {
		t.Fatalf("delete: ops=%+v lbs=%+v", ops, s.LoadBalancers())
	}
	s.BeginLoadBalancer(infra.LoadBalancerDelete, lbFor("unknown-uid"))(lbFor("unknown-uid"), nil)
	if ops := lbOperations(s); len(ops) != 2 {
		t.Fatalf("delete of an unknown load balancer recorded %+v", ops)
	}
}

func TestObserveLoadBalancerUpdatesWithoutOperation(t *testing.T) {
	s, _, dir := newService(t)
	s.BeginLoadBalancer(infra.LoadBalancerCreate, lbFor(uid1))(activeLB(uid1), nil)
	before, err := os.Stat(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	s.ObserveLoadBalancer(activeLB(uid1))
	after, _ := os.Stat(filepath.Join(dir, "state.json"))
	if !after.ModTime().Equal(before.ModTime()) {
		t.Fatal("an unchanged observation rewrote the state")
	}
	broken := activeLB(uid1)
	broken.Error, broken.Rules = "backend default/web:8080: Service not found", 2
	s.ObserveLoadBalancer(broken)
	lbs := s.LoadBalancers()
	if len(lbOperations(s)) != 1 || lbs[0].Status != "ERROR" || lbs[0].Error != broken.Error || lbs[0].Rules != 2 {
		t.Fatalf("observe: ops=%+v lbs=%+v", lbOperations(s), lbs)
	}
	s.ObserveLoadBalancer(activeLB("never-created"))
	if len(s.LoadBalancers()) != 1 {
		t.Fatal("observing an unknown load balancer created a record")
	}
}

func TestCloseMissingLoadBalancers(t *testing.T) {
	s, _, _ := newService(t)
	s.BeginLoadBalancer(infra.LoadBalancerCreate, lbFor(uid1))(activeLB(uid1), nil)
	other := activeLB("ffffffff-0000-0000-0000-000000000000")
	other.Cluster = "other"
	s.BeginLoadBalancer(infra.LoadBalancerCreate, other)(other, nil)
	s.CloseMissingLoadBalancers("demo", []string{})
	lbs := s.LoadBalancers()
	if len(lbs) != 1 || lbs[0].Cluster != "other" || len(lbOperations(s)) != 2 {
		t.Fatalf("close missing: %+v ops=%d", lbs, len(lbOperations(s)))
	}
}

func TestDeleteClusterClosesLoadBalancers(t *testing.T) {
	s, _, _ := newService(t)
	create(t, s, 1)
	s.BeginLoadBalancer(infra.LoadBalancerCreate, lbFor(uid1))(activeLB(uid1), nil)
	op, err := s.DeleteCluster("demo", "student")
	if err != nil {
		t.Fatal(err)
	}
	if op = wait(t, s, op); op.Status != "DONE" || len(s.LoadBalancers()) != 0 {
		t.Fatalf("delete cluster: %+v lbs=%+v", op, s.LoadBalancers())
	}
}

func TestLoadBalancersListsOpenRecordsOnly(t *testing.T) {
	s, _, _ := newService(t)
	second := activeLB("11111111-0000-0000-0000-000000000000")
	s.BeginLoadBalancer(infra.LoadBalancerCreate, activeLB(uid1))(activeLB(uid1), nil)
	s.BeginLoadBalancer(infra.LoadBalancerCreate, second)(second, nil)
	s.BeginLoadBalancer(infra.LoadBalancerDelete, second)(second, nil)
	lbs := s.LoadBalancers()
	if len(lbs) != 1 || lbs[0].Name != "lb-0a1b2c3d" {
		t.Fatalf("list %+v", lbs)
	}
}

func TestLoadBalancersSurviveRestart(t *testing.T) {
	s, f, dir := newService(t)
	s.BeginLoadBalancer(infra.LoadBalancerCreate, lbFor(uid1))(activeLB(uid1), nil)
	reloaded, err := cloud.NewService(f, dir, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if lbs := reloaded.LoadBalancers(); len(lbs) != 1 || lbs[0].LocalEndpoint != "127.0.0.1:40080" {
		t.Fatalf("records after restart: %+v", lbs)
	}
}
