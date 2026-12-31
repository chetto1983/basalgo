#!/usr/bin/env bash
# Replaces the database with the one in object storage, up to the last minute archived or up to
# a moment in UTC:
#   scripts/restore.sh production
#   scripts/restore.sh production 2027-01-31T14:05:00Z
# The product is down meanwhile. The present data stays on the disk beside the new, so there must
# be room for both. On a new cluster run scripts/deploy.sh first.
set -euo pipefail
cd "$(dirname "$0")/.."
[ $# = 1 ] || [ $# = 2 ] || { sed -n '2,5p' "$0" >&2; exit 2; }
target=deploy/$1 moment=${2:-}
[[ -z $moment || $moment =~ ^[0-9]{4}(-[0-9]{2}){2}T[0-9]{2}(:[0-9]{2}){2}Z$ ]] || { echo "write the moment as 2027-01-31T14:05:00Z" >&2; exit 2; }
ns=$(sed -n 's/^namespace: //p' "$target/kustomization.yaml")
k() { kubectl -n "$ns" "$@"; }

k delete hpa api --ignore-not-found # it would start the API again
k scale deployment/api deployment/worker --replicas 0
k scale statefulset/postgres --replicas 0
k wait --for=delete pod/postgres-0 --timeout 3m

field() { k get statefulset postgres -o jsonpath="{.spec.template.spec.containers[0].$1}"; }
k delete job restore --ignore-not-found
k apply -f - <<EOF
apiVersion: batch/v1
kind: Job
metadata: {name: restore}
spec:
  backoffLimit: 0
  template:
    metadata: {labels: {app: restore}}
    spec:
      restartPolicy: Never
      automountServiceAccountToken: false
      securityContext: {runAsNonRoot: true, runAsUser: 70, runAsGroup: 70, fsGroup: 70, seccompProfile: {type: RuntimeDefault}}
      containers:
        - name: restore
          image: $(field image)
          command: [restore]
          env: [{name: MOMENT, value: "$moment"}]
          envFrom: [{secretRef: {name: $(field 'envFrom[1].secretRef.name')}}]
          securityContext: {allowPrivilegeEscalation: false, readOnlyRootFilesystem: true, capabilities: {drop: [ALL]}}
          volumeMounts: [{name: data, mountPath: /var/lib/postgresql}, {name: tmp, mountPath: /tmp}]
      volumes: [{name: data, persistentVolumeClaim: {claimName: data-postgres-0}}, {name: tmp, emptyDir: {}}]
EOF
until k get job restore -o jsonpath='{.status.conditions[*].type}' | grep -qE 'Complete|Failed'; do sleep 2; done
k logs job/restore --tail 20
k wait --for=condition=complete job/restore --timeout 1s # on failure the old data is still in place

k scale statefulset/postgres --replicas 1
k rollout status statefulset/postgres --timeout 60m # ready when the archived changes are applied
kubectl apply -k "$target" >/dev/null # brings the autoscaler back
k scale deployment/api --replicas 2
k scale deployment/worker --replicas 1
k rollout status deployment/api deployment/worker --timeout 5m
echo "restored"
