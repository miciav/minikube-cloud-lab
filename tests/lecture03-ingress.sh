#!/usr/bin/env bash
# Run the lecture03 Ingress exercises 1-4 on cloud load balancers. Needs a running rootful cloud
# started with `docker compose` from this checkout and host kubectl pointing at a cluster created by it.
set -euo pipefail
: "${KUBECONFIG:?use an isolated lab kubeconfig}"
root=$(cd "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
cd "$root/kubernetes/lecture03"
# Compose reads .env from the working directory, so it runs from the repository root.
cloud() { (cd "$root" && docker compose exec -T cloud cloud "$@"); }
body=$(mktemp)
cleanup() {
    kubectl delete ingress example-ingress hosts-ingress fruit-ingress --ignore-not-found >/dev/null 2>&1 || true
    kubectl delete deployment web web2 --ignore-not-found >/dev/null 2>&1 || true
    kubectl delete service web web2 --ignore-not-found >/dev/null 2>&1 || true
    kubectl delete -f apple-pod-svc.yaml -f banana-pod-svc.yaml --ignore-not-found >/dev/null 2>&1 || true
    rm -f "$body"
}
trap cleanup EXIT

# endpoint INGRESS: wait for the load balancer and print ADDRESS PORT.
endpoint() {
    local address port
    for _ in {1..90}; do
        address=$(kubectl get ingress "$1" -o jsonpath='{.status.loadBalancer.ingress[0].ip}')
        port=$(kubectl get ingress "$1" -o jsonpath='{.metadata.annotations.minikube-cloud-lab\.io/host-endpoints}' | jq -r '.[0].hostPort // empty' 2>/dev/null || true)
        if [[ -n $address && -n $port ]]; then echo "$address $port"; return; fi
        sleep 2
    done
    kubectl get ingress "$1" -o yaml >&2
    return 1
}
# expect HOST PORT PATH CODE TEXT: retry until the load balancer answers HOST+PATH with CODE and TEXT.
expect() {
    local code=
    for _ in {1..60}; do
        code=$(curl --max-time 10 -sS -o "$body" -w '%{http_code}' --resolve "$1:$2:127.0.0.1" "http://$1:$2$3" || true)
        if [[ $code == "$4" ]] && { [[ -z $5 ]] || grep -qF -- "$5" "$body"; }; then return 0; fi
        sleep 2
    done
    echo "Expected $4 with '$5' from http://$1$3, got $code: $(cat "$body")" >&2
    return 1
}
route() { # route NAME HOST PATH SERVICE PORT [HOST PATH SERVICE PORT]...: one Prefix rule per host/path
    local name=$1 rules=""
    shift
    while (($#)); do
        rules+="    - host: $1
      http:
        paths:
          - path: $2
            pathType: Prefix
            backend:
              service:
                name: $3
                port:
                  number: $4
"
        shift 4
    done
    kubectl apply -f - <<EOF
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: $name
spec:
  rules:
$rules
EOF
}

# Exercise 1: the deck's Ingress, with no class and an nginx annotation the cloud ignores.
kubectl create deployment web --image=gcr.io/google-samples/hello-app:1.0
kubectl expose deployment web --type=NodePort --port=8080
kubectl rollout status deployment/web --timeout=5m
kubectl apply -f example-ingress.yaml
ep=$(endpoint example-ingress)
read -r address port <<<"$ep"
[[ $(kubectl get ingress example-ingress -o jsonpath='{.spec.ingressClassName}') == cloud ]]
expect hello-world.info "$port" / 200 'Version: 1.0.0'
expect 127.0.0.1 "$port" / 404 ''

# Exercise 2: a second path; the edit keeps the address and the local port.
kubectl create deployment web2 --image=gcr.io/google-samples/hello-app:2.0
kubectl expose deployment web2 --type=NodePort --port=8080
kubectl rollout status deployment/web2 --timeout=5m
route example-ingress hello-world.info / web 8080 hello-world.info /v2 web2 8080
expect hello-world.info "$port" /v2 200 'Version: 2.0.0'
expect hello-world.info "$port" / 200 'Version: 1.0.0'
[[ $(endpoint example-ingress) == "$address $port" ]]

# Exercise 3: one host per application on its own load balancer.
kubectl delete ingress example-ingress
route hosts-ingress web.hello-world.info / web 8080 web2.hello-world.info / web2 8080
ep=$(endpoint hosts-ingress)
read -r _ hosts_port <<<"$ep"
expect web.hello-world.info "$hosts_port" / 200 'Version: 1.0.0'
expect web2.hello-world.info "$hosts_port" / 200 'Version: 2.0.0'
kubectl delete ingress hosts-ingress
kubectl delete deployment web web2
kubectl delete service web web2

# Exercise 4: the supplied fruit backends behind one host.
kubectl apply -f apple-pod-svc.yaml -f banana-pod-svc.yaml
kubectl rollout status deployment/apple --timeout=5m
kubectl rollout status deployment/banana --timeout=5m
route fruit-ingress fruit.info /apple apple-service 5678 fruit.info /banana banana-service 5678
ep=$(endpoint fruit-ingress)
read -r _ fruit_port <<<"$ep"
expect fruit.info "$fruit_port" /apple 200 apple
expect fruit.info "$fruit_port" /banana 200 banana

# The cloud view: one ACTIVE load balancer now, and the operations of the earlier ones.
cloud load-balancers list </dev/null | awk '$3 == "default/fruit-ingress" && $7 == "ACTIVE" {f = 1} END {exit !f}'
ops=$(curl -fsS http://127.0.0.1:8080/v1/operations)
for kind in CREATE_LOAD_BALANCER DELETE_LOAD_BALANCER; do
    jq -e --arg k "$kind" 'any(.[]; .type == $k and .requester == "cloud" and .status == "DONE")' <<<"$ops" >/dev/null
done

cleanup
trap - EXIT
for _ in {1..60}; do
    if [[ -z $(docker ps -aq --filter label=minikube-cloud-lab.service-type=Ingress) ]] &&
        [[ $(cloud load-balancers list </dev/null | wc -l) -eq 1 ]]; then
        exit 0
    fi
    sleep 2
done
echo "Ingress load balancers left after cleanup" >&2
docker ps -a --filter label=minikube-cloud-lab.service-type=Ingress >&2
cloud load-balancers list </dev/null >&2
exit 1
