package cli

import (
	"regexp"
	"testing"

	"github.com/miciav/minikube-cloud-lab/internal/infra"
	"github.com/miciav/minikube-cloud-lab/internal/infra/fake"
)

func TestLoadBalancersListCommand(t *testing.T) {
	s, url := setup(t, fake.New())
	healthy := infra.LoadBalancer{Cluster: "demo", Namespace: "default", Ingress: "example-ingress", UID: "aaaaaaaa-0000", IP: "172.30.1.1", HostPort: 40080, Rules: 2}
	s.BeginLoadBalancer(infra.LoadBalancerCreate, healthy)(healthy, nil)
	broken := infra.LoadBalancer{Cluster: "demo", Namespace: "default", Ingress: "fruit-ingress", UID: "bbbbbbbb-0000", Rules: 1}
	s.BeginLoadBalancer(infra.LoadBalancerCreate, broken)(broken, errTest("no free address"))
	out, err := execute(t, url, "load-balancers", "list")
	want := `NAME\s+CLUSTER\s+INGRESS\s+ADDRESS\s+LOCAL_ENDPOINT\s+RULES\s+STATUS\n` +
		`lb-aaaaaaaa\s+demo\s+default/example-ingress\s+172\.30\.1\.1\s+127\.0\.0\.1:40080\s+2\s+ACTIVE\n` +
		`lb-bbbbbbbb\s+demo\s+default/fruit-ingress\s+-\s+-\s+1\s+ERROR: no free address\n`
	if err != nil || !regexp.MustCompile(want).MatchString(out) {
		t.Fatalf("list: %q %v", out, err)
	}
}

type errTest string

func (e errTest) Error() string { return string(e) }
