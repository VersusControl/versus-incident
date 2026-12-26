#!/usr/bin/env bash
# Structural checks of the learning-worker Deployment that line-based .assert
# scenarios cannot express: the worker pod and the main pod share their image,
# environment, config files and checksums; data sources and their Secret
# references reach the worker with the agent on or off; turning the worker on or off leaves
# the main workload as it was; the ServiceAccount, reader binding and
# NetworkPolicy options render what they promise. Needs helm, yq (v4)
# and jq.
#
# Usage: ./helm/versus-incident/tests/learning-worker.sh

set -uo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
CHART_DIR="$(cd "$SCRIPT_DIR/.." && pwd)"
RELEASE="versus-test"
MAIN="versus-test-versus-incident"
WORKER="$MAIN-learning-worker"
BASE="$SCRIPT_DIR/values/learning-worker.yaml"

for tool in helm yq jq; do
  if ! command -v "$tool" >/dev/null 2>&1; then
    echo "$tool not found; the learning-worker checks need helm, yq v4 and jq" >&2
    exit 2
  fi
done

WORK_DIR="$(mktemp -d)"
trap 'rm -rf "$WORK_DIR"' EXIT

pass=0
fail=0

ok() { echo "ok   $1"; pass=$((pass+1)); }
bad() { echo "FAIL $1"; [ -n "${2:-}" ] && printf '%s\n' "$2" | sed 's/^/  | /'; fail=$((fail+1)); }

# render NAME ARGS...: render the chart into $WORK_DIR/NAME.yaml.
render() {
  local name=$1
  shift
  if ! helm template "$RELEASE" "$CHART_DIR" "$@" >"$WORK_DIR/$name.yaml" 2>"$WORK_DIR/$name.err"; then
    bad "render $name" "$(cat "$WORK_DIR/$name.err")"
    return 1
  fi
}

# query NAME EXPR: run a yq expression over every document of a render.
query() { yq eval-all "$2" "$WORK_DIR/$1.yaml"; }

# same LABEL A B: pass when the two values are equal.
same() {
  if [ "$2" == "$3" ]; then ok "$1"; else bad "$1" "$(diff <(printf '%s\n' "$2") <(printf '%s\n' "$3"))"; fi
}

# same_data LABEL A B: pass when two JSON documents hold the same data. Key
# order and the spelling of a number do not count: Helm writes 0.00001 as
# 1e-05, and some yq versions keep the spelling they read. Adding 0 makes jq
# print every number its own way instead of repeating the input. Types do count:
# "1" is not 1. Input that is empty, null or not JSON fails.
same_data() {
  local a b spelling='walk(if type == "number" then . + 0 else . end)'
  if a=$(jq -e -S "$spelling" <<<"$2" 2>&1) && b=$(jq -e -S "$spelling" <<<"$3" 2>&1); then
    same "$1" "$a" "$b"
  else
    bad "$1" "not a JSON document: ${a:-empty} ${b:-}"
  fi
}

# expect LABEL WANT GOT
expect() {
  if [ "$2" == "$3" ]; then ok "$1"; else bad "$1" "want: $2
got:  $3"; fi
}

main_workload='select((.kind == "Deployment" or .kind == "StatefulSet") and .metadata.name == "'$MAIN'")'
worker_workload='select(.kind == "Deployment" and .metadata.name == "'$WORKER'")'
worker_only_env='["VERSUS_ROLE", "VERSUS_POD_TEMPLATE_HASH", "POD_NAME"]'

# The pod parts both roles must share, for a render with the worker on.
pod_parity() {
  local name=$1 part
  for part in \
    '.spec.template.metadata.annotations' \
    '.spec.template.spec.securityContext' \
    '.spec.template.spec.initContainers' \
    '.spec.template.spec.volumes' \
    '.spec.template.spec.containers[0].image' \
    '.spec.template.spec.containers[0].imagePullPolicy' \
    '.spec.template.spec.containers[0].securityContext' \
    '.spec.template.spec.containers[0].envFrom' \
    '.spec.template.spec.containers[0].volumeMounts'; do
    same "$name: worker and main share $part" \
      "$(query "$name" "$main_workload | $part")" \
      "$(query "$name" "$worker_workload | $part")"
  done
  # The environment is the main pod's plus the worker's role and identity;
  # POD_NAME is shared on the HA StatefulSet, where the main pod has it too.
  local main_env worker_env
  main_env=$(query "$name" "$main_workload | .spec.template.spec.containers[0].env | map(select(.name as \$n | $worker_only_env | contains([\$n]) | not))")
  worker_env=$(query "$name" "$worker_workload | .spec.template.spec.containers[0].env | map(select(.name as \$n | $worker_only_env | contains([\$n]) | not))")
  same "$name: worker env equals main env except the role and identity" "$main_env" "$worker_env"
}

# Default values, and values from a release that predates the worker: no
# worker object, and the main Deployment is the same either way.
# A fixed sign-in secret, so the Secret checksum does not vary between renders.
fixed=(--set gatewaySecret=test-secret-do-not-use-in-prod)
render defaults "${fixed[@]}" &&
  render off-explicit "${fixed[@]}" --set learningWorker.enabled=false &&
  render off-absent "${fixed[@]}" --set learningWorker=null &&
  {
    expect "defaults: no learning-worker object" "0" "$(query defaults '[select(.metadata.name | test("learning-worker"))] | length')"
    same "defaults: main Deployment equal with learningWorker.enabled=false" \
      "$(query defaults "$main_workload")" "$(query off-explicit "$main_workload")"
    same "defaults: main Deployment equal with no learningWorker values" \
      "$(query defaults "$main_workload")" "$(query off-absent "$main_workload")"
  }

# Parity across value sets that change the shared parts.
render on -f "$BASE" && {
  pod_parity on
  # Default sizing: a replica that learns several large clusters needs a few
  # hundred MiB for workload baselines and events, so the limit is 512Mi.
  expect "on: worker default resources" \
    '{"limits":{"cpu":"500m","memory":"512Mi"},"requests":{"cpu":"50m","memory":"128Mi"}}' \
    "$(yq eval-all -o=json -I=0 "$worker_workload | .spec.template.spec.containers[0].resources" "$WORK_DIR/on.yaml")"
}
# The key that opens the settings saved in the UI (the AI key, the channels):
# the worker reads the same Secret as the main pod, or can't use them.
secret_key_ref='.spec.template.spec.containers[0].env[] | select(.name == "VERSUS_ENTERPRISE_SECRET_KEY") | .valueFrom.secretKeyRef | .name + "/" + .key'
render on-secret-key -f "$BASE" --set enterprise.secretKey=dGVzdA== && {
  pod_parity on-secret-key
  expect "on-secret-key: the worker gets VERSUS_ENTERPRISE_SECRET_KEY" "$MAIN-secrets/versus_enterprise_secret_key" \
    "$(query on-secret-key "$worker_workload | $secret_key_ref")"
}
render on-secret-key-existing -f "$BASE" --set enterprise.secretKeyExistingSecret=my-key --set enterprise.secretKeyExistingSecretKey=master && {
  pod_parity on-secret-key-existing
  expect "on-secret-key-existing: the worker gets VERSUS_ENTERPRISE_SECRET_KEY" "my-key/master" \
    "$(query on-secret-key-existing "$worker_workload | $secret_key_ref")"
}
render on-ha -f "$BASE" -f "$SCRIPT_DIR/05-ha.yaml" --set learningWorker.enabled=true && pod_parity on-ha
render on-channels -f "$BASE" \
  --set oncall.enable=true --set redis.enabled=true \
  --set alert.slack.enable=true --set alert.slack.token=x --set alert.slack.channelId=y \
  --set 'extraEnvFrom[0].secretRef.name=extra' \
  --set 'extraEnv[0].name=EXTRA' --set 'extraEnv[0].value=1' &&
  pod_parity on-channels

# The worker on changes the main workload only by the license it now needs.
render off-ha -f "$BASE" -f "$SCRIPT_DIR/05-ha.yaml" --set learningWorker.enabled=false &&
  same "HA: main StatefulSet equal with the worker on and off" \
    "$(query off-ha "$main_workload")" "$(query on-ha "$main_workload")"
render off-single -f "$BASE" --set learningWorker.enabled=false && {
  strip='del(.spec.template.metadata.annotations."checksum/secret") | del(.spec.template.spec.containers[0].env[] | select(.name == "LICENSE_KEY"))'
  same "single pod: main Deployment differs only by LICENSE_KEY and the Secret checksum" \
    "$(query off-single "$main_workload | $strip")" "$(query on "$main_workload | $strip")"
}

# Pod shape of the worker.
expect "worker: role from the environment" "learning-worker" \
  "$(query on "$worker_workload | .spec.template.spec.containers[0].env[] | select(.name == \"VERSUS_ROLE\") | .value")"
expect "worker: rollout identity from the pod-template-hash label" "metadata.labels['pod-template-hash']" \
  "$(query on "$worker_workload | .spec.template.spec.containers[0].env[] | select(.name == \"VERSUS_POD_TEMPLATE_HASH\") | .valueFrom.fieldRef.fieldPath")"
expect "worker: no persistent volume" "0" \
  "$(query on "[$worker_workload | .spec.template.spec.volumes[] | select(has(\"persistentVolumeClaim\"))] | length")"
expect "worker: read-only root filesystem" "true" \
  "$(query on "$worker_workload | .spec.template.spec.containers[0].securityContext.readOnlyRootFilesystem")"
expect "worker: probes on /healthz and /readyz" "/healthz /readyz" \
  "$(query on "$worker_workload | .spec.template.spec.containers[0] | .livenessProbe.httpGet.path + \" \" + .readinessProbe.httpGet.path")"
svc_name=$(query on "select(.kind == \"Service\" and .metadata.name == \"$MAIN\") | .spec.selector.\"app.kubernetes.io/name\"")
pod_name=$(query on "$worker_workload | .spec.template.metadata.labels.\"app.kubernetes.io/name\"")
if [ -n "$svc_name" ] && [ "$svc_name" != "$pod_name" ]; then
  ok "worker: the main Service does not select worker pods ($svc_name, $pod_name)"
else
  bad "worker: the main Service does not select worker pods" "service selects name=$svc_name, worker pods carry name=$pod_name"
fi
expect "worker: one replica is Recreate with no PodDisruptionBudget" "Recreate 0" \
  "$(query on "$worker_workload | .spec.strategy.type") $(query on '[select(.kind == "PodDisruptionBudget")] | length')"

render two -f "$BASE" --set learningWorker.replicas=2 && {
  expect "two replicas: rolling update, maxSurge 1, maxUnavailable 0" "RollingUpdate 1 0" \
    "$(query two "$worker_workload | .spec.strategy | .type + \" \" + (.rollingUpdate.maxSurge | tostring) + \" \" + (.rollingUpdate.maxUnavailable | tostring)")"
  expect "two replicas: PodDisruptionBudget minAvailable 1 on the worker pods" "1 learning-worker" \
    "$(query two 'select(.kind == "PodDisruptionBudget") | (.spec.minAvailable | tostring) + " " + .spec.selector.matchLabels."app.kubernetes.io/component"')"
  expect "two replicas: anti-affinity on the worker pods" "learning-worker" \
    "$(query two "$worker_workload | .spec.template.spec.affinity.podAntiAffinity.preferredDuringSchedulingIgnoredDuringExecution[0].podAffinityTerm.labelSelector.matchLabels.\"app.kubernetes.io/component\"")"
}
render two-affinity -f "$BASE" --set learningWorker.replicas=2 \
  --set 'learningWorker.affinity.nodeAffinity.requiredDuringSchedulingIgnoredDuringExecution.nodeSelectorTerms[0].matchExpressions[0].key=pool' \
  --set 'learningWorker.affinity.nodeAffinity.requiredDuringSchedulingIgnoredDuringExecution.nodeSelectorTerms[0].matchExpressions[0].operator=Exists' &&
  expect "two replicas: a set affinity replaces the default" "false true" \
    "$(query two-affinity "$worker_workload | .spec.template.spec.affinity | (has(\"podAntiAffinity\") | tostring) + \" \" + (has(\"nodeAffinity\") | tostring)")"

# ServiceAccount options.
irsa='serviceAccount.annotations.eks\.amazonaws\.com/role-arn=arn:aws:iam::111111111111:role/versus'
expect "default: the worker uses the main ServiceAccount, no worker binding" "$MAIN 0" \
  "$(query on "$worker_workload | .spec.template.spec.serviceAccountName") $(query on '[select(.metadata.name | test("learning-worker-reader"))] | length')"
render sa-create -f "$BASE" --set learningWorker.serviceAccount.create=true --set "$irsa" && {
  same "create: the worker ServiceAccount copies the main annotations" \
    "$(query sa-create "select(.kind == \"ServiceAccount\" and .metadata.name == \"$MAIN\") | .metadata.annotations")" \
    "$(query sa-create "select(.kind == \"ServiceAccount\" and .metadata.name == \"$WORKER\") | .metadata.annotations")"
  expect "create: the pod runs as the new ServiceAccount" "$WORKER" \
    "$(query sa-create "$worker_workload | .spec.template.spec.serviceAccountName")"
  expect "create: bound only to the reader role" "$MAIN-kubernetes-reader" \
    "$(query sa-create "select((.kind == \"ClusterRoleBinding\" or .kind == \"RoleBinding\") and (.subjects[] | .name == \"$WORKER\")) | .roleRef.name")"
}
render sa-create-actor -f "$BASE" --set learningWorker.serviceAccount.create=true \
  --set kubernetesActionsRBAC.enabled=true --set kubernetesActionsRBAC.namespace=apps &&
  expect "create: no actor grant for the worker" "$MAIN-kubernetes-reader" \
    "$(query sa-create-actor "select((.kind == \"ClusterRoleBinding\" or .kind == \"RoleBinding\") and (.subjects[] | .name == \"$WORKER\")) | .roleRef.name")"
render sa-override -f "$BASE" --set learningWorker.serviceAccount.create=true --set "$irsa" \
  --set 'learningWorker.serviceAccount.annotations.eks\.amazonaws\.com/role-arn=arn:aws:iam::111111111111:role/worker' &&
  expect "create: learningWorker.serviceAccount.annotations replaces the copy" "arn:aws:iam::111111111111:role/worker" \
    "$(query sa-override "select(.kind == \"ServiceAccount\" and .metadata.name == \"$WORKER\") | .metadata.annotations.\"eks.amazonaws.com/role-arn\"")"
render sa-secrets -f "$BASE" --set learningWorker.serviceAccount.create=true --set kubernetesReaderRBAC.secrets=true && {
  role=$(query sa-secrets "select(.kind == \"ClusterRoleBinding\" and .metadata.name == \"$WORKER-reader\") | .roleRef.name")
  expect "secrets list on: the worker gets its own reader role" "$WORKER-reader" "$role"
  expect "secrets list on: the worker role does not list Secrets" "0" \
    "$(query sa-secrets "[select(.kind == \"ClusterRole\" and .metadata.name == \"$role\") | .rules[] | select(.resources[]? == \"secrets\")] | length")"
  same "secrets list on: the worker role is the reader role without the Secret list" \
    "$(query sa-secrets "select(.kind == \"ClusterRole\" and .metadata.name == \"$MAIN-kubernetes-reader\") | .rules | map(select((.resources // []) | contains([\"secrets\"]) | not))")" \
    "$(query sa-secrets "select(.kind == \"ClusterRole\" and .metadata.name == \"$role\") | .rules")"
}
render sa-existing -f "$BASE" --set learningWorker.serviceAccount.name=existing-worker && {
  expect "name: no ServiceAccount is created for the worker" "0" \
    "$(query sa-existing '[select(.kind == "ServiceAccount" and .metadata.name != "'$MAIN'")] | length')"
  expect "name: the existing ServiceAccount is bound to the reader role" "existing-worker $MAIN-kubernetes-reader" \
    "$(query sa-existing "select(.kind == \"ClusterRoleBinding\" and .metadata.name == \"$WORKER-reader\") | .subjects[0].name + \" \" + .roleRef.name")"
}

# NetworkPolicy.
expect "no policy without ha.networkPolicy or learningWorker.networkPolicy" "0" \
  "$(query on '[select(.kind == "NetworkPolicy")] | length')"
if [ -f "$WORK_DIR/on-ha.yaml" ]; then
  same "HA policy on: the worker egress equals the main egress" \
    "$(query on-ha "select(.kind == \"NetworkPolicy\" and .metadata.name == \"$MAIN\") | .spec.egress")" \
    "$(query on-ha "select(.kind == \"NetworkPolicy\" and .metadata.name == \"$WORKER\") | .spec.egress")"
  expect "HA policy on: the worker ingress is the probe port only" '[{"ports":[{"port":3000,"protocol":"TCP"}]}]' \
    "$(query on-ha "select(.kind == \"NetworkPolicy\" and .metadata.name == \"$WORKER\") | .spec.ingress" | yq -o=json -I=0 '.')"
fi
render np-restricted -f "$BASE" --set learningWorker.networkPolicy.enabled=true \
  --set ha.networkPolicy.allowAllEgress=false --set 'ha.networkPolicy.egress[0].to[0].ipBlock.cidr=10.0.0.0/8' &&
  expect "policy on without HA: the worker egress follows ha.networkPolicy.egress" "10.0.0.0/8" \
    "$(query np-restricted "select(.kind == \"NetworkPolicy\" and .metadata.name == \"$WORKER\") | .spec.egress[0].to[0].ipBlock.cidr")"
render np-off -f "$BASE" -f "$SCRIPT_DIR/05-ha.yaml" --set learningWorker.enabled=true --set learningWorker.networkPolicy.enabled=false &&
  expect "learningWorker.networkPolicy.enabled=false: no worker policy" "0" \
    "$(query np-off "[select(.kind == \"NetworkPolicy\" and .metadata.name == \"$WORKER\")] | length")"

# Data sources. The worker reads the metric and trace sources linked to its
# clusters from agent_sources.yaml, and their tokens from the environment, so
# it needs the file and the variables the main pod gets, with the agent on or
# off. The values are set once, for both pods. With the agent and the worker
# both off, listed sources render nothing, so the main pod reads no source.
TEMPO="$SCRIPT_DIR/values/learning-worker-tempo-source.yaml"
# source_file NAME WORKLOAD: the ConfigMap key and mount path of
# agent_sources.yaml in WORKLOAD's container, or nothing.
source_file() {
  query "$1" "$2 | .spec.template.spec.containers[0].volumeMounts[] | select(.subPath == \"agent_sources.yaml\") | .name + \" \" + .mountPath"
}
for agent in false true; do
  name="tempo-agent-$agent"
  render "$name" -f "$BASE" -f "$TEMPO" --set "agent.enable=$agent" || continue
  expect "$name: the ConfigMap carries the Tempo source and its token reference" "tempo traces tempo \${TEMPO_TOKEN}" \
    "$(query "$name" 'select(.kind == "ConfigMap") | .data."agent_sources.yaml"' | yq '.sources[0] | .name + " " + .type + " " + .options.backend + " " + .options.bearer_token')"
  expect "$name: the worker mounts agent_sources.yaml from the config volume" "config-volume /app/config/agent_sources.yaml" \
    "$(source_file "$name" "$worker_workload")"
  same "$name: the worker mounts agent_sources.yaml like the main pod" \
    "$(source_file "$name" "$main_workload")" "$(source_file "$name" "$worker_workload")"
  expect "$name: the worker reads the token from the user's Secret" "tempo-auth token" \
    "$(query "$name" "$worker_workload | .spec.template.spec.containers[0].env[] | select(.name == \"TEMPO_TOKEN\") | .valueFrom.secretKeyRef | .name + \" \" + .key")"
  pod_parity "$name"
done

name="tempo-agent-false-worker-false"
render "$name" -f "$BASE" -f "$TEMPO" --set agent.enable=false --set learningWorker.enabled=false && {
  expect "$name: the ConfigMap has no agent_sources.yaml" "false" \
    "$(query "$name" 'select(.kind == "ConfigMap" and .metadata.name == "'$MAIN'-config") | .data | has("agent_sources.yaml")')"
  expect "$name: the main pod does not mount agent_sources.yaml" "" "$(source_file "$name" "$main_workload")"
  expect "$name: no worker Deployment" "0" "$(query "$name" "[$worker_workload] | length")"
}
# The worker on and the agent off: the main pod gets the file as well.
[ -s "$WORK_DIR/tempo-agent-false.yaml" ] &&
  expect "tempo-agent-false: the main pod mounts agent_sources.yaml too" "config-volume /app/config/agent_sources.yaml" \
    "$(source_file tempo-agent-false "$main_workload")"

# An environment variable or Secret added for the main pod reaches the worker.
render extra-env -f "$BASE" \
  --set 'extraEnv[0].name=SIGNOZ_URL' --set 'extraEnv[0].value=http://signoz:8080' \
  --set 'extraEnv[1].name=SIGNOZ_TOKEN' --set 'extraEnv[1].valueFrom.secretKeyRef.name=signoz-auth' \
  --set 'extraEnv[1].valueFrom.secretKeyRef.key=token' \
  --set 'extraEnvFrom[0].secretRef.name=source-credentials' \
  --set 'extraEnvFrom[1].configMapRef.name=source-settings' && {
  extra='.spec.template.spec.containers[0].env[] | select(.name == "SIGNOZ_URL" or .name == "SIGNOZ_TOKEN")'
  expect "extra env: the worker gets the main pod's plain value and Secret reference" \
    "SIGNOZ_URL=http://signoz:8080 SIGNOZ_TOKEN=signoz-auth/token" \
    "$(query extra-env "[$worker_workload | $extra | .name + \"=\" + (.value // (.valueFrom.secretKeyRef.name + \"/\" + .valueFrom.secretKeyRef.key))] | join(\" \")")"
  same "extra env: worker and main carry the same extra variables" \
    "$(query extra-env "$main_workload | $extra")" "$(query extra-env "$worker_workload | $extra")"
  expect "extra env: the worker imports the main pod's Secret and ConfigMap" "secret:source-credentials configmap:source-settings" \
    "$(query extra-env "[$worker_workload | .spec.template.spec.containers[0].envFrom[] | to_entries[0] | (.key | sub(\"Ref$\"; \"\") | downcase) + \":\" + .value.name] | join(\" \")")"
  pod_parity extra-env
}

# History store. The worker reads workers.yaml from beside its config.yaml, so
# the chart renders it only for type s3, in a ConfigMap of its own mounted in
# the worker pod only; the main pod is the same with history on or off.
MINIO="$SCRIPT_DIR/values/learning-worker-history-minio.yaml"
AWS="$SCRIPT_DIR/values/learning-worker-history-aws.yaml"
workers_cm='select(.kind == "ConfigMap" and .metadata.name == "'$WORKER'-config")'
# workers_file NAME: the rendered workers.yaml, or nothing.
workers_file() { query "$1" "$workers_cm | .data.\"workers.yaml\""; }
# workers_mount NAME WORKLOAD: "<volume> <ConfigMap> <mount dir>" for the
# workers.yaml mount of WORKLOAD's container, or nothing.
workers_mount() {
  local volume
  volume=$(query "$1" "$2 | .spec.template.spec.containers[0].volumeMounts[] | select(.subPath == \"workers.yaml\") | .name")
  [ -n "$volume" ] || return 0
  printf '%s %s %s\n' "$volume" \
    "$(query "$1" "$2 | .spec.template.spec.volumes[] | select(.name == \"$volume\") | .configMap.name")" \
    "$(dirname "$(query "$1" "$2 | .spec.template.spec.containers[0].volumeMounts[] | select(.subPath == \"workers.yaml\") | .mountPath")")"
}
config_dir() {
  dirname "$(query "$1" "$2 | .spec.template.spec.containers[0].volumeMounts[] | select(.subPath == \"config.yaml\") | .mountPath")"
}

expect "history default: no workers.yaml and no worker mount" "0 " \
  "$(query on "[$workers_cm] | length") $(workers_mount on "$worker_workload")"

render history-minio -f "$BASE" -f "$MINIO" && {
  expect "history MinIO: workers.yaml holds the values under worker.history" \
    "s3 30d versus-history learning us-east-1 http://minio.minio.svc:9000 true" \
    "$(workers_file history-minio | yq '.worker.history | [.type, .retention, .s3.bucket, .s3.prefix, .s3.region, .s3.endpoint, .s3.path_style] | join(" ")')"
  expect "history MinIO: the worker mounts workers.yaml from its ConfigMap beside config.yaml" \
    "workers-volume $WORKER-config $(config_dir history-minio "$worker_workload")" \
    "$(workers_mount history-minio "$worker_workload")"
  expect "history MinIO: the main pod does not mount workers.yaml" "" "$(workers_mount history-minio "$main_workload")"
  expect "history MinIO: the worker imports the key Secret after the shared imports" "versus-history-minio" \
    "$(query history-minio "[$worker_workload | .spec.template.spec.containers[0].envFrom[].secretRef.name] | join(\" \")")"
  expect "history MinIO: the main pod does not import the key Secret" "0" \
    "$(query history-minio "[$main_workload | .spec.template.spec.containers[0].envFrom[]? | select(.secretRef.name == \"versus-history-minio\")] | length")"
  expect "history MinIO: the worker pod carries a workers.yaml checksum, the main pod none" "true null" \
    "$(query history-minio "$worker_workload | .spec.template.metadata.annotations.\"checksum/workers\" | test(\"^[0-9a-f]{64}\$\")") $(query history-minio "$main_workload | .spec.template.metadata.annotations.\"checksum/workers\"")"
  same "history MinIO: the main workload equals the render without history" \
    "$(query on "$main_workload")" "$(query history-minio "$main_workload")"
  same "history MinIO: the main ConfigMap equals the render without history" \
    "$(query on 'select(.kind == "ConfigMap" and .metadata.name == "'$MAIN'-config")')" \
    "$(query history-minio 'select(.kind == "ConfigMap" and .metadata.name == "'$MAIN'-config")')"
}
render history-minio-shared-env -f "$BASE" -f "$MINIO" --set 'extraEnvFrom[0].secretRef.name=source-credentials' &&
  expect "history MinIO with shared imports: the worker gets both, shared first" "source-credentials versus-history-minio" \
    "$(query history-minio-shared-env "[$worker_workload | .spec.template.spec.containers[0].envFrom[].secretRef.name] | join(\" \")")"
render history-minio-bucket -f "$BASE" -f "$MINIO" --set learningWorker.history.s3.bucket=other &&
  if [ "$(query history-minio-bucket "$worker_workload | .spec.template.metadata.annotations.\"checksum/workers\"")" != \
    "$(query history-minio "$worker_workload | .spec.template.metadata.annotations.\"checksum/workers\"")" ]; then
    ok "history MinIO: a changed bucket rolls the worker"
  else
    bad "history MinIO: a changed bucket rolls the worker" "checksum/workers did not change"
  fi

render history-aws -f "$BASE" -f "$AWS" && {
  expect "history AWS: workers.yaml has no endpoint and virtual-host addressing" \
    "s3 2160h acme-versus-history eu-west-1 false false" \
    "$(workers_file history-aws | yq '.worker.history | [.type, .retention, .s3.bucket, .s3.region, (.s3 | has("endpoint")), .s3.path_style] | join(" ")')"
  expect "history AWS: the worker runs as its ServiceAccount with the IRSA role" \
    "$WORKER arn:aws:iam::111111111111:role/versus-history" \
    "$(query history-aws "$worker_workload | .spec.template.spec.serviceAccountName") $(query history-aws "select(.kind == \"ServiceAccount\" and .metadata.name == \"$WORKER\") | .metadata.annotations.\"eks.amazonaws.com/role-arn\"")"
  expect "history AWS: the role is not on the main ServiceAccount" "null" \
    "$(query history-aws "select(.kind == \"ServiceAccount\" and .metadata.name == \"$MAIN\") | .metadata.annotations.\"eks.amazonaws.com/role-arn\"")"
  expect "history AWS: no static key reaches the worker" "0" \
    "$(query history-aws "[$worker_workload | .spec.template.spec.containers[0] | (.env[]?.name, .envFrom[]?.secretRef.name) | select(test(\"AWS_ACCESS_KEY_ID|AWS_SECRET_ACCESS_KEY|history\"))] | length")"
  expect "history AWS: the worker mounts workers.yaml beside config.yaml" \
    "workers-volume $WORKER-config $(config_dir history-aws "$worker_workload")" \
    "$(workers_mount history-aws "$worker_workload")"
}

# The documented static key for the history store uses the variables only the
# history store reads. The standard AWS key variables would replace IRSA or Pod
# Identity for every AWS client in the worker, so the learningWorker values may
# name them only in the line that warns against them.
worker_values="$(awk '/^learningWorker:/ {on=1; next} on && /^[^#[:space:]]/ {exit} on' "$CHART_DIR/values.yaml")"
expect "history docs: the static key uses the history store's own variables" \
  "VERSUS_HISTORY_S3_ACCESS_KEY_ID VERSUS_HISTORY_S3_SECRET_ACCESS_KEY VERSUS_HISTORY_S3_SESSION_TOKEN" \
  "$(for name in VERSUS_HISTORY_S3_ACCESS_KEY_ID VERSUS_HISTORY_S3_SECRET_ACCESS_KEY VERSUS_HISTORY_S3_SESSION_TOKEN; do
    grep -q "$name" <<<"$worker_values" && printf '%s ' "$name"
  done | sed 's/ $//')"
expect "history docs: the standard AWS key variables appear only in the warning" "" \
  "$(grep -E 'AWS_ACCESS_KEY_ID|AWS_SECRET_ACCESS_KEY|AWS_SESSION_TOKEN' <<<"$worker_values" | grep -Ev 'VERSUS_HISTORY_S3_|Do not put the standard AWS_ACCESS_KEY_ID')"

# Anomaly detection settings. connectors.yaml is a subPath mount, which a
# running pod never sees change, so a changed block has to change the config
# checksum of the main pod and the worker. An empty block renders nothing.
ANOMALY="$SCRIPT_DIR/values/anomaly-detection.yaml"
SEVERAL="$SCRIPT_DIR/123-anomaly-detection-several-clusters.yaml"
# connectors_file NAME: the rendered connectors.yaml.
connectors_file() { query "$1" 'select(.kind == "ConfigMap" and .metadata.name == "'$MAIN'-config") | .data."connectors.yaml"'; }
config_checksum() { query "$1" "$2 | .spec.template.metadata.annotations.\"checksum/config\""; }
# rolls LABEL A B: pass when both pods carry another config checksum in B.
rolls() {
  local workload before after
  for workload in main worker; do
    case "$workload" in
      main) before=$(config_checksum "$2" "$main_workload"); after=$(config_checksum "$3" "$main_workload") ;;
      worker) before=$(config_checksum "$2" "$worker_workload"); after=$(config_checksum "$3" "$worker_workload") ;;
    esac
    if [[ "$before" =~ ^[0-9a-f]{64}$ && "$after" =~ ^[0-9a-f]{64}$ && "$before" != "$after" ]]; then
      ok "$1 rolls the $workload pod"
    else
      bad "$1 rolls the $workload pod" "before: $before
after:  $after"
    fi
  done
}
render anomaly -f "$BASE" -f "$ANOMALY" && {
  same_data "anomaly detection: the rendered block equals the values, types included" \
    "$(yq -o=json '.connectors.kubernetes.anomalyDetection' "$ANOMALY")" \
    "$(connectors_file anomaly | yq -o=json '.connectors.kubernetes.anomaly_detection')"
  pod_parity anomaly
  rolls "anomaly detection: adding the block" on anomaly
}
render anomaly-changed -f "$BASE" -f "$ANOMALY" --set 'connectors.kubernetes.anomalyDetection.alert_layers={sibling}' &&
  rolls "anomaly detection: changing alert_layers" anomaly anomaly-changed
render anomaly-null -f "$BASE" --set connectors.kubernetes.anomalyDetection=null &&
  same "anomaly detection: unset and empty render the same" "$(cat "$WORK_DIR/on.yaml")" "$(cat "$WORK_DIR/anomaly-null.yaml")"
expect "anomaly detection: an empty block renders nothing" "false" \
  "$(connectors_file on | yq '.connectors.kubernetes | has("anomaly_detection")')"
render several -f "$BASE" -f "$SEVERAL" && {
  expect "anomaly detection: the shared block and each cluster's own block" \
    '{"shared":{"alert_layers":["version"]},"clusters":[["production",{"alert_layers":["version","baseline"],"logs":{"max_patterns":100000}}],["staging",null]]}' \
    "$(connectors_file several | yq -o=json -I=0 '.connectors.kubernetes | {"shared": .anomaly_detection, "clusters": [.clusters[] | [.cluster_id, .anomaly_detection]]}')"
}
render several-changed -f "$BASE" -f "$SEVERAL" --set 'connectors.kubernetes.clusters[1].anomalyDetection.first_grace=1h' &&
  rolls "anomaly detection: changing one cluster's block" several several-changed

# The worker off: history values render nothing and leave the main pod as it was.
render history-worker-off "${fixed[@]}" -f "$MINIO" --set learningWorker.enabled=false && {
  expect "history with the worker off: no worker ConfigMap" "0" "$(query history-worker-off "[$workers_cm] | length")"
  same "history with the worker off: main Deployment equal to the defaults" \
    "$(query defaults "$main_workload")" "$(query history-worker-off "$main_workload")"
}

echo
echo "==> learning worker: $pass passed, $fail failed"
[ "$fail" -eq 0 ]
