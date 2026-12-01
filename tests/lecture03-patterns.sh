#!/usr/bin/env bash
# Run the lecture03 container-pattern and blue/green exercises with their checkpoints.
# Needs host kubectl pointing at a cluster created by the cloud.
set -euo pipefail
: "${KUBECONFIG:?use an isolated lab kubeconfig}"
cd "$(dirname -- "${BASH_SOURCE[0]}")/../kubernetes/lecture03"
probe() { kubectl run "probe-$RANDOM" --rm -i --restart=Never --image=busybox:1.37.0 -- sh -c "$1"; }
retry() { for _ in {1..30}; do if "$@"; then return 0; fi; sleep 4; done; return 1; }
logs_say() { kubectl logs "deployment/$1" -c main --tail=1 | grep -qx "$2"; }

# Initializer: the init container writes the page that nginx serves.
kubectl apply -f init-container.yaml
kubectl rollout status deployment/welcome --timeout=5m
kubectl exec deployment/welcome -c nginx -- cat /usr/share/nginx/html/index.html | grep -F 'Prepared by the init container'
kubectl delete -f init-container.yaml

# Sidecar: three replicas serve the site that git-sync keeps in the shared volume.
kubectl apply -f sidecar.yaml
kubectl rollout status deployment/site --timeout=5m
retry kubectl exec deployment/site -c nginx -- test -f /usr/share/nginx/html/index.html
probe 'wget -qO- http://site/' | grep -F '<title>My test page</title>'
kubectl delete -f sidecar.yaml

# Ambassador: the main container keeps calling localhost; the ambassador picks the backend.
kubectl apply -f apple-pod-svc.yaml -f banana-pod-svc.yaml -f ambassador.yaml
kubectl rollout status deployment/ambassador-demo --timeout=5m
retry logs_say ambassador-demo apple
kubectl patch configmap ambassador-config --type merge \
    -p '{"data":{"default.conf":"server {\n  listen 8080;\n  location / {\n    proxy_pass http://banana-service:5678;\n  }\n}\n"}}'
kubectl rollout restart deployment/ambassador-demo
kubectl rollout status deployment/ambassador-demo --timeout=5m
retry logs_say ambassador-demo banana
kubectl delete -f ambassador.yaml -f apple-pod-svc.yaml -f banana-pod-svc.yaml

# Adapter: the exporter turns nginx's stub_status into Prometheus metrics.
kubectl apply -f adapter.yaml
kubectl rollout status deployment/web-metrics --timeout=5m
pod=$(kubectl get pod -l app=web-metrics -o jsonpath='{.items[0].status.podIP}')
retry sh -c "kubectl run probe-metrics --rm -i --restart=Never --image=busybox:1.37.0 -- wget -qO- http://$pod:9113/metrics | grep -q '^nginx_up 1'"
kubectl delete -f adapter.yaml

# Blue/green: the Service selector moves all traffic to green, then back to blue.
kubectl apply -f foo-v1.yaml -f foo-v2.yaml -f foo-service.yaml
kubectl rollout status deployment/foo-v1 --timeout=5m
kubectl rollout status deployment/foo-v2 --timeout=5m
probe 'wget -S -qO /dev/null http://foo 2>&1' | grep -F 'nginx/1.18'
kubectl patch service foo -p '{"spec":{"selector":{"app":"foo","version":"2"}}}'
retry sh -c "kubectl run probe-green --rm -i --restart=Never --image=busybox:1.37.0 -- sh -c 'wget -S -qO /dev/null http://foo 2>&1' | grep -qF nginx/1.19"
kubectl patch service foo -p '{"spec":{"selector":{"app":"foo","version":"1"}}}'
retry sh -c "kubectl run probe-blue --rm -i --restart=Never --image=busybox:1.37.0 -- sh -c 'wget -S -qO /dev/null http://foo 2>&1' | grep -qF nginx/1.18"
kubectl delete -f foo-service.yaml -f foo-v1.yaml -f foo-v2.yaml
echo 'Container patterns and blue/green PASS'
