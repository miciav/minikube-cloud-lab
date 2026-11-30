#!/usr/bin/env bash
# Live check of the lecture03 Gateway API exercises, following the README "Gateway API" section.
set -euo pipefail
: "${KUBECONFIG:?use an isolated lab kubeconfig}"
cd "$(dirname "$0")/../kubernetes/lecture03"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
manifest=$work/envoy-gateway.yaml body=$work/body

# The README digest is the one students check, so the test uses it too.
digest=$(sed -n 's/^echo "\([0-9a-f]\{64\}\)  .*/\1/p' README.md)
curl -fsSLo "$manifest" https://github.com/envoyproxy/gateway/releases/download/v1.10.0/install.yaml
echo "$digest  $manifest" | sha256sum -c -
kubectl apply --server-side -f "$manifest"
kubectl -n envoy-gateway-system wait --for=condition=Available deployment/envoy-gateway --timeout=5m
kubectl apply -f gateway/gateway.yaml
kubectl wait --for=condition=Programmed gateway/lab-gateway --timeout=5m

# `lab services` shows this annotation as LOCAL_ENDPOINT.
envoy_service() { kubectl -n envoy-gateway-system get service -l gateway.envoyproxy.io/owning-gateway-name=lab-gateway -o json; }
for _ in {1..90}; do
    port=$(envoy_service | jq -r '.items[0].metadata.annotations["minikube-cloud-lab.io/host-endpoints"] // "[]" | fromjson | .[0].hostPort // empty')
    [[ -n $port ]] && break
    sleep 2
done
if [[ -z $port ]]; then envoy_service; exit 1; fi
uid=$(envoy_service | jq -r '.items[0].metadata.uid')

# expect HOST PATH CODE TEXT: retry until the Gateway answers HOST+PATH with CODE and a body containing TEXT.
expect() {
    local code=
    for _ in {1..60}; do
        code=$(curl --max-time 10 -sS -o "$body" -w '%{http_code}' --resolve "$1:$port:127.0.0.1" "http://$1:$port$2" || true)
        if [[ $code == "$3" ]] && { [[ -z $4 ]] || grep -qF -- "$4" "$body"; }; then return 0; fi
        sleep 2
    done
    echo "Expected $3 with '$4' from http://$1$2, got $code: $(cat "$body")" >&2
    return 1
}
route() {
    kubectl apply -f -
    kubectl wait --for=jsonpath='{.status.parents[0].conditions[?(@.type=="Accepted")].status}'=True "httproute/$1" --timeout=2m
}

# Exercise 1: one host, one path.
kubectl create deployment web --image=gcr.io/google-samples/hello-app:1.0
kubectl expose deployment web --type=NodePort --port=8080
kubectl rollout status deployment/web --timeout=5m
kubectl apply -f example-route.yaml
kubectl wait --for=jsonpath='{.status.parents[0].conditions[?(@.type=="Accepted")].status}'=True httproute/example-route --timeout=2m
expect hello-world.info / 200 'Version: 1.0.0'
expect 127.0.0.1 / 404 ''

# Exercise 2: a second path with the README URLRewrite rule.
kubectl create deployment web2 --image=gcr.io/google-samples/hello-app:2.0
kubectl expose deployment web2 --type=NodePort --port=8080
kubectl rollout status deployment/web2 --timeout=5m
route example-route <<'EOF'
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: example-route
spec:
  parentRefs:
    - name: lab-gateway
  hostnames:
    - hello-world.info
  rules:
    - matches:
        - path:
            type: PathPrefix
            value: /
      backendRefs:
        - name: web
          port: 8080
    - matches:
        - path:
            type: PathPrefix
            value: /v2
      filters:
        - type: URLRewrite
          urlRewrite:
            path:
              type: ReplacePrefixMatch
              replacePrefixMatch: /
      backendRefs:
        - name: web2
          port: 8080
EOF
expect hello-world.info /v2 200 'Version: 2.0.0'
expect hello-world.info / 200 'Version: 1.0.0'

# Exercise 3: one HTTPRoute per host.
kubectl delete httproute example-route
for app in web web2; do
    route "$app-route" <<EOF
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: $app-route
spec:
  parentRefs:
    - name: lab-gateway
  hostnames:
    - $app.hello-world.info
  rules:
    - backendRefs:
        - name: $app
          port: 8080
EOF
done
expect web.hello-world.info / 200 'Version: 1.0.0'
expect web2.hello-world.info / 200 'Version: 2.0.0'
expect hello-world.info / 404 ''

# Exercise 4: the supplied fruit backends behind one host.
kubectl apply -f apple-pod-svc.yaml -f banana-pod-svc.yaml
kubectl rollout status deployment/apple --timeout=5m
kubectl rollout status deployment/banana --timeout=5m
route fruit-route <<'EOF'
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: fruit-route
spec:
  parentRefs:
    - name: lab-gateway
  hostnames:
    - fruit.info
  rules:
    - matches:
        - path:
            type: PathPrefix
            value: /apple
      backendRefs:
        - name: apple-service
          port: 5678
    - matches:
        - path:
            type: PathPrefix
            value: /banana
      backendRefs:
        - name: banana-service
          port: 5678
EOF
expect fruit.info /apple 200 apple
expect fruit.info /banana 200 banana

# Cleanup as in the README; the Envoy relay must disappear with the Gateway.
kubectl delete httproute web-route web2-route fruit-route
kubectl delete deployment web web2
kubectl delete service web web2
kubectl delete -f apple-pod-svc.yaml -f banana-pod-svc.yaml
kubectl delete -f gateway/gateway.yaml
kubectl delete -f "$manifest" --ignore-not-found
for _ in {1..60}; do
    [[ -z $(docker ps -aq --filter "label=minikube-cloud-lab.service-uid=$uid") ]] && exit 0
    sleep 2
done
echo "Envoy relay still present" >&2
exit 1
