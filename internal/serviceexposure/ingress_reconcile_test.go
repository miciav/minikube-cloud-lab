package serviceexposure

import (
	"errors"
	"fmt"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"

	"github.com/miciav/minikube-cloud-lab/internal/infra"
)

type lbCall struct {
	kind string // Begin kind, "finish", "observe" or "close"
	lb   infra.LoadBalancer
	err  error
	keep []string
}

// recordingReporter records calls; containersAtBegin captures relays existing when Begin runs.
type recordingReporter struct {
	calls             []lbCall
	containersAtBegin []int
	f                 *dockerFixture
}

func (r *recordingReporter) BeginLoadBalancer(kind string, lb infra.LoadBalancer) func(infra.LoadBalancer, error) {
	r.calls = append(r.calls, lbCall{kind: kind, lb: lb})
	if r.f != nil {
		r.containersAtBegin = append(r.containersAtBegin, len(r.f.objects))
	}
	return func(done infra.LoadBalancer, err error) {
		r.calls = append(r.calls, lbCall{kind: "finish", lb: done, err: err})
	}
}

func (r *recordingReporter) ObserveLoadBalancer(lb infra.LoadBalancer) {
	r.calls = append(r.calls, lbCall{kind: "observe", lb: lb})
}

func (r *recordingReporter) CloseMissingLoadBalancers(cluster string, keep []string) {
	r.calls = append(r.calls, lbCall{kind: "close", lb: infra.LoadBalancer{Cluster: cluster}, keep: keep})
}

func (r *recordingReporter) kinds() []string {
	out := make([]string, 0, len(r.calls))
	for _, c := range r.calls {
		out = append(out, c.kind)
	}
	return out
}

func readyNode() *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "demo"}, Status: corev1.NodeStatus{
		Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
		Addresses:  []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "172.30.0.2"}},
	}}
}

func webService(kind corev1.ServiceType) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "web"},
		Spec:       corev1.ServiceSpec{Type: kind, Ports: []corev1.ServicePort{{Port: 8080, NodePort: 30080}}},
	}
}

func deckIngress(name, uid string, created time.Time) *networkingv1.Ingress {
	ing := ingressFor(networkingv1.HTTPIngressPath{Path: "/", PathType: pathType(networkingv1.PathTypePrefix), Backend: serviceBackend("web", networkingv1.ServiceBackendPort{Number: 8080})})
	ing.Name, ing.UID, ing.CreationTimestamp = name, types.UID(uid), metav1.NewTime(created)
	return ing
}

func reconcileOnce(t *testing.T, kube *fake.Clientset, m *Manager, r *recordingReporter) error {
	t.Helper()
	return ReconcileIngresses(t.Context(), kube, m, "demo", "172.30.0.2", r)
}

func getIngress(t *testing.T, kube *fake.Clientset, name string) *networkingv1.Ingress {
	t.Helper()
	ing, err := kube.NetworkingV1().Ingresses("default").Get(t.Context(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return ing
}

func TestReconcileIngressesEnsuresDefaultClass(t *testing.T) {
	_, m := newDockerFixture(t)
	kube := fake.NewSimpleClientset(readyNode())
	r := &recordingReporter{}
	if err := reconcileOnce(t, kube, m, r); err != nil {
		t.Fatal(err)
	}
	class, err := kube.NetworkingV1().IngressClasses().Get(t.Context(), IngressClassName, metav1.GetOptions{})
	if err != nil || class.Spec.Controller != IngressControllerName || class.Annotations["ingressclass.kubernetes.io/is-default-class"] != "true" {
		t.Fatalf("class %+v %v", class, err)
	}
	class.Annotations["teacher"] = "edited"
	if _, err := kube.NetworkingV1().IngressClasses().Update(t.Context(), class, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := reconcileOnce(t, kube, m, r); err != nil {
		t.Fatal(err)
	}
	if got, _ := kube.NetworkingV1().IngressClasses().Get(t.Context(), IngressClassName, metav1.GetOptions{}); got.Annotations["teacher"] != "edited" {
		t.Fatal("the reconciler overwrote an edited class")
	}
	if err := kube.NetworkingV1().IngressClasses().Delete(t.Context(), IngressClassName, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := reconcileOnce(t, kube, m, r); err != nil {
		t.Fatal(err)
	}
	if _, err := kube.NetworkingV1().IngressClasses().Get(t.Context(), IngressClassName, metav1.GetOptions{}); err != nil {
		t.Fatalf("deleted class not recreated: %v", err)
	}
}

func TestReconcileIngressesCreatesAndPublishes(t *testing.T) {
	f, m := newDockerFixture(t)
	kube := fake.NewSimpleClientset(readyNode(), webService(corev1.ServiceTypeNodePort), deckIngress("example-ingress", "ing-1", time.Now()))
	r := &recordingReporter{f: f}
	if err := reconcileOnce(t, kube, m, r); err != nil {
		t.Fatal(err)
	}
	if got := r.kinds(); fmt.Sprint(got) != "[CREATE_LOAD_BALANCER finish close]" || r.containersAtBegin[0] != 0 {
		t.Fatalf("calls %v, containers at Begin %v", got, r.containersAtBegin)
	}
	done := r.calls[1]
	if done.err != nil || done.lb.IP != "172.30.1.1" || done.lb.HostPort != 40080 || done.lb.Namespace != "default" || done.lb.Ingress != "example-ingress" || done.lb.Rules != 1 {
		t.Fatalf("finish %+v", done)
	}
	if keep := r.calls[2].keep; len(keep) != 1 || keep[0] != "ing-1" {
		t.Fatalf("close keep %v", keep)
	}
	ing := getIngress(t, kube, "example-ingress")
	if len(ing.Status.LoadBalancer.Ingress) != 1 || ing.Status.LoadBalancer.Ingress[0].IP != "172.30.1.1" {
		t.Fatalf("status %+v", ing.Status)
	}
	if got := ing.Annotations[HostEndpointsAnnotation]; got != `[{"name":"http","servicePort":80,"nodePort":0,"hostPort":40080}]` {
		t.Fatalf("host endpoints %q", got)
	}
	if _, ok := ing.Annotations[ExposureErrorAnnotation]; ok {
		t.Fatal("healthy Ingress carries an error annotation")
	}
}

func TestReconcileIngressesAdoptsExistingRelayWithoutBegin(t *testing.T) {
	f, m := newDockerFixture(t)
	kube := fake.NewSimpleClientset(readyNode(), webService(corev1.ServiceTypeNodePort), deckIngress("example-ingress", "ing-1", time.Now()))
	if err := reconcileOnce(t, kube, m, &recordingReporter{}); err != nil {
		t.Fatal(err)
	}
	r := &recordingReporter{}
	if err := reconcileOnce(t, kube, m, r); err != nil {
		t.Fatal(err)
	}
	if got := r.kinds(); fmt.Sprint(got) != "[observe close]" || r.calls[0].lb.HostPort != 40080 || f.created != 1 {
		t.Fatalf("second pass %v created=%d", got, f.created)
	}
}

func TestReconcileIngressesReportsProblems(t *testing.T) {
	f, m := newDockerFixture(t)
	kube := fake.NewSimpleClientset(readyNode(), webService(corev1.ServiceTypeClusterIP), deckIngress("example-ingress", "ing-1", time.Now()))
	r := &recordingReporter{}
	if err := reconcileOnce(t, kube, m, r); err != nil {
		t.Fatal(err)
	}
	want := "backend default/web:8080 must be a NodePort or LoadBalancer Service"
	if got := getIngress(t, kube, "example-ingress").Annotations[ExposureErrorAnnotation]; got != want || f.created != 1 || r.calls[1].lb.Error != want {
		t.Fatalf("error annotation %q created=%d lb=%+v", got, f.created, r.calls[1].lb)
	}
	if _, err := kube.CoreV1().Services("default").Update(t.Context(), webService(corev1.ServiceTypeNodePort), metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := reconcileOnce(t, kube, m, r); err != nil {
		t.Fatal(err)
	}
	if _, ok := getIngress(t, kube, "example-ingress").Annotations[ExposureErrorAnnotation]; ok {
		t.Fatal("fixed backend kept its error annotation")
	}
}

func TestReconcileIngressesCapsAtFive(t *testing.T) {
	f, m := newDockerFixture(t)
	objects := []runtime.Object{readyNode(), webService(corev1.ServiceTypeNodePort)}
	start := time.Now()
	for i := 0; i < 6; i++ {
		objects = append(objects, deckIngress(fmt.Sprintf("ing-%d", i), fmt.Sprintf("uid-%d", i), start.Add(time.Duration(i)*time.Minute)))
	}
	kube := fake.NewSimpleClientset(objects...)
	r := &recordingReporter{}
	if err := reconcileOnce(t, kube, m, r); err != nil {
		t.Fatal(err)
	}
	begins := 0
	for _, c := range r.calls {
		if c.kind == infra.LoadBalancerCreate {
			begins++
		}
	}
	newest := getIngress(t, kube, "ing-5")
	if f.created != 5 || begins != 5 || newest.Annotations[ExposureErrorAnnotation] != "load balancer limit reached: at most 5 per cluster" || len(newest.Status.LoadBalancer.Ingress) != 0 {
		t.Fatalf("created=%d begins=%d newest=%+v", f.created, begins, newest)
	}
}

func TestReconcileIngressesRemovesRelayWhenClassChanges(t *testing.T) {
	f, m := newDockerFixture(t)
	kube := fake.NewSimpleClientset(readyNode(), webService(corev1.ServiceTypeNodePort), deckIngress("example-ingress", "ing-1", time.Now()))
	if err := reconcileOnce(t, kube, m, &recordingReporter{}); err != nil {
		t.Fatal(err)
	}
	ing := getIngress(t, kube, "example-ingress")
	nginx := "nginx"
	ing.Spec.IngressClassName = &nginx
	if _, err := kube.NetworkingV1().Ingresses("default").Update(t.Context(), ing, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	r := &recordingReporter{f: f}
	if err := reconcileOnce(t, kube, m, r); err != nil {
		t.Fatal(err)
	}
	if got := r.kinds(); fmt.Sprint(got) != "[DELETE_LOAD_BALANCER finish close]" || r.containersAtBegin[0] != 1 || len(f.objects) != 0 || r.calls[0].lb.UID != "ing-1" {
		t.Fatalf("calls %v containers at Begin %v left %d", got, r.containersAtBegin, len(f.objects))
	}
	ing = getIngress(t, kube, "example-ingress")
	if len(ing.Status.LoadBalancer.Ingress) != 0 || ing.Annotations[HostEndpointsAnnotation] != "" {
		t.Fatalf("stale status after class change: %+v", ing)
	}
	if err := kube.NetworkingV1().Ingresses("default").Delete(t.Context(), "example-ingress", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := reconcileOnce(t, kube, m, &recordingReporter{}); err != nil {
		t.Fatal(err)
	}
}

func TestReconcileIngressesDeletedIngressRemovesRelay(t *testing.T) {
	f, m := newDockerFixture(t)
	kube := fake.NewSimpleClientset(readyNode(), webService(corev1.ServiceTypeNodePort), deckIngress("example-ingress", "ing-1", time.Now()))
	if err := reconcileOnce(t, kube, m, &recordingReporter{}); err != nil {
		t.Fatal(err)
	}
	if err := kube.NetworkingV1().Ingresses("default").Delete(t.Context(), "example-ingress", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	r := &recordingReporter{}
	if err := reconcileOnce(t, kube, m, r); err != nil {
		t.Fatal(err)
	}
	if got := r.kinds(); fmt.Sprint(got) != "[DELETE_LOAD_BALANCER finish close]" || len(f.objects) != 0 || r.calls[1].err != nil {
		t.Fatalf("calls %v left %d", got, len(f.objects))
	}
}

func TestReconcileIngressesListFailureKeepsRelays(t *testing.T) {
	f, m := newDockerFixture(t)
	kube := fake.NewSimpleClientset(readyNode(), webService(corev1.ServiceTypeNodePort), deckIngress("example-ingress", "ing-1", time.Now()))
	if err := reconcileOnce(t, kube, m, &recordingReporter{}); err != nil {
		t.Fatal(err)
	}
	kube.PrependReactor("list", "ingresses", func(ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("apiserver unavailable")
	})
	r := &recordingReporter{}
	if err := reconcileOnce(t, kube, m, r); err == nil || len(r.calls) != 0 || len(f.objects) != 1 {
		t.Fatalf("list failure: err=%v calls=%v objects=%d", err, r.kinds(), len(f.objects))
	}
}

func TestReconcileIngressesFailedCreateFinishesWithError(t *testing.T) {
	f, m := newDockerFixture(t)
	kube := fake.NewSimpleClientset(readyNode(), webService(corev1.ServiceTypeNodePort), deckIngress("example-ingress", "ing-1", time.Now()))
	f.failPath = "/containers/create"
	r := &recordingReporter{}
	if err := reconcileOnce(t, kube, m, r); err == nil {
		t.Fatal("create failure must be returned")
	}
	if got := r.kinds(); fmt.Sprint(got) != "[CREATE_LOAD_BALANCER finish close]" || r.calls[1].err == nil {
		t.Fatalf("calls %v finish err %v", got, r.calls[1].err)
	}
	if getIngress(t, kube, "example-ingress").Annotations[ExposureErrorAnnotation] == "" {
		t.Fatal("create failure is not visible on the Ingress")
	}
	f.failPath = ""
	r = &recordingReporter{}
	if err := reconcileOnce(t, kube, m, r); err != nil || fmt.Sprint(r.kinds()) != "[CREATE_LOAD_BALANCER finish close]" {
		t.Fatalf("retry: %v %v", err, r.kinds())
	}
}
