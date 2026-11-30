package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/miciav/minikube-cloud-lab/internal/cloud"
	"github.com/miciav/minikube-cloud-lab/internal/infra"
)

func seedLoadBalancers(s *cloud.Service) {
	for _, uid := range []string{"bbbbbbbb-0000", "aaaaaaaa-0000"} {
		lb := infra.LoadBalancer{Cluster: "demo", Namespace: "default", Ingress: "ing-" + uid[:1], UID: uid, IP: "172.30.1.1", HostPort: 40080, Rules: 1}
		s.BeginLoadBalancer(infra.LoadBalancerCreate, lb)(lb, nil)
	}
}

func TestLoadBalancersRoute(t *testing.T) {
	_, s, _, url := setup(t)
	seedLoadBalancers(s)
	resp, data := call(t, "GET", url+"/v1/load-balancers", "")
	var got []cloud.LoadBalancer
	if resp.StatusCode != http.StatusOK || json.Unmarshal(data, &got) != nil || len(got) != 2 || got[0].Name != "lb-aaaaaaaa" || got[1].Ingress != "default/ing-b" {
		t.Fatalf("list: %d %s", resp.StatusCode, data)
	}
}

func TestClientLoadBalancers(t *testing.T) {
	c, s, _, _ := setup(t)
	seedLoadBalancers(s)
	got, err := c.LoadBalancers(context.Background())
	if err != nil || len(got) != 2 || got[0].LocalEndpoint != "127.0.0.1:40080" {
		t.Fatalf("client: %+v %v", got, err)
	}
}
