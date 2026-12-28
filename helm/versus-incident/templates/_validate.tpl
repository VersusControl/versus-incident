{{/*
Validate Redis configuration.

Redis is required only when on-call is enabled. When required, the user must
choose exactly one of:
  - bundled Redis  (redis.enabled=true)
  - external Redis (redis.enabled=false AND externalRedis.host non-empty)

Common misconfigurations caught here:
  - the bundled Redis turned on with values for the Bitnami Redis subchart
    the chart used to ship (redis.master, redis.architecture), which
    --reuse-values carries over from an older release
  - the bundled Redis turned on with a Bitnami image (bitnami/,
    bitnamilegacy/ or bitnamisecure/, with or without a registry), or a
    Bitnami-style tag (-debian-, -r<n>) on the official redis image, which an
    older release may have set and --reset-then-reuse-values keeps; this chart
    runs the official redis image with its own tag, so either fails to pull
  - on-call enabled but no Redis selected at all
  - redis.enabled=true alongside a non-empty externalRedis.host
    (the externalRedis.* block would be silently ignored — see issue #100)
*/}}
{{- define "versus-incident.validateRedis" -}}
{{- $redis := .Values.redis | default dict -}}
{{- /* A key set to null (--set redis.master=null) stays in the values with
       no value; only keys that still carry a value are refused. */}}
{{- if and $redis.enabled (or $redis.master $redis.architecture) -}}
  {{- fail "versus-incident: redis.master and redis.architecture belong to the Bitnami Redis subchart, which this chart no longer uses. Move redis.master.persistence.* to redis.persistence.* in your values file, remove redis.architecture, and upgrade with only -f <values> (no --reuse-values). With --reset-then-reuse-values, also add --set redis.master=null --set redis.architecture=null if you set those keys yourself. See \"Upgrading from the Bitnami Redis\" in the chart README." -}}
{{- end -}}
{{- $redisImage := $redis.image | default dict -}}
{{- $redisRepo := toString ($redisImage.repository | default "redis") -}}
{{- $redisTag := toString ($redisImage.tag | default "") -}}
{{- $bitnamiFix := "Remove redis.image from your values file. If your old release values set redis.image (for example the bitnamilegacy/redis override), also add --set redis.image=null when you upgrade with --reset-then-reuse-values. See \"Upgrading from the Bitnami Redis\" in the chart README." -}}
{{- if and $redis.enabled (regexMatch "(^|/)bitnami(legacy|secure)?/" $redisRepo) -}}
  {{- fail (printf "versus-incident: redis.image.repository=%q is a Bitnami image, left from the Bitnami Redis subchart this chart no longer uses. The bundled Redis runs the official redis image, and the Bitnami one with this chart's tag cannot be pulled. %s" $redisRepo $bitnamiFix) -}}
{{- end -}}
{{- if and $redis.enabled (regexMatch "^(docker\\.io/)?(library/)?redis$" $redisRepo) (regexMatch "-debian-|-r[0-9]+$" $redisTag) -}}
  {{- fail (printf "versus-incident: redis.image.tag=%q is a Bitnami Redis tag, left from the Bitnami Redis subchart this chart no longer uses. The official redis image has no such tag. %s" $redisTag $bitnamiFix) -}}
{{- end -}}
{{- $oncallNeeded := or .Values.oncall.enable .Values.oncall.initializedOnly -}}
{{- if $oncallNeeded -}}
  {{- if and .Values.redis.enabled .Values.externalRedis.host -}}
    {{- fail (printf "versus-incident: ambiguous Redis configuration. redis.enabled=true and externalRedis.host=%q are both set, but externalRedis.* is only used when redis.enabled=false. Pick one mode (see helm/versus-incident/values.yaml)." .Values.externalRedis.host) -}}
  {{- end -}}
  {{- if and (not .Values.redis.enabled) (not .Values.externalRedis.host) -}}
    {{- fail "versus-incident: on-call is enabled but no Redis is configured. Either set redis.enabled=true to deploy bundled Redis, or set externalRedis.host to point at an existing Redis." -}}
  {{- end -}}
{{- end -}}
{{- end -}}

{{/*
Validate storage configuration.

Two backends are supported end-to-end:
  file     — local filesystem under /app/data; single-replica only.
  postgres — durable, shared, multi-writer; REQUIRED for HA (>1 replica).

Caught here:
  - unsupported storage.type
  - postgres without a DSN (no storage.postgres.dsn / dsnExistingSecret)
  - file backend with replicaCount > 1 (each pod would keep its own state;
    with a shared volume, multiple writers race on the same JSON files)
  - existingClaim set without persistence.enabled
*/}}
{{- define "versus-incident.validateStorage" -}}
{{- $type := include "versus-incident.storageType" . -}}
{{- if not (has $type (list "file" "postgres")) -}}
  {{- fail (printf "versus-incident: storage.type=%q is not recognised. Valid values: file, postgres." $type) -}}
{{- end -}}
{{- if eq $type "postgres" -}}
  {{- if and (not .Values.storage.postgres.dsn) (not .Values.storage.postgres.dsnExistingSecret) -}}
    {{- fail "versus-incident: storage.type=postgres requires a DSN. Set storage.postgres.dsn (e.g. postgres://user:pass@host:5432/versus?sslmode=require) or storage.postgres.dsnExistingSecret to reference a Secret." -}}
  {{- end -}}
{{- end -}}
{{- if eq $type "file" -}}
  {{- $replicas := int (default 1 .Values.replicaCount) -}}
  {{- if gt $replicas 1 -}}
    {{- fail (printf "versus-incident: storage.type=file with %d replicas. The file backend keeps state inside each pod, so pages and settings would disagree between pods. Use storage.type=postgres for more than one replica, or set replicaCount=1." $replicas) -}}
  {{- end -}}
  {{- if and .Values.storage.persistence.existingClaim (not .Values.storage.persistence.enabled) -}}
    {{- fail "versus-incident: storage.persistence.existingClaim is set but storage.persistence.enabled is false. Set persistence.enabled=true to bind the existing claim." -}}
  {{- end -}}
{{- end -}}
{{- end -}}

{{/*
Validate HA / multi-instance (epic X9) configuration.

HA is an ENTERPRISE capability: it runs the enterprise image with a LICENSE_KEY,
renders a StatefulSet whose stable POD_NAME ordinals supply each replica's
instance index, sets INSTANCE_COUNT from replicaCount, and shares ONE Postgres
across all replicas (the binary log.Fatals on file + INSTANCE_COUNT>1).

Caught here:
  - ha.enabled without an enterprise license (licenseKey / existingSecret)
  - replicaCount < 1
The postgres-backend + DSN requirement is enforced by validateStorage above
(storageType is DERIVED to postgres whenever ha.enabled).
*/}}
{{- define "versus-incident.validateHA" -}}
{{- if .Values.ha.enabled -}}
  {{- if and (not .Values.enterprise.licenseKey) (not .Values.enterprise.existingSecret) -}}
    {{- fail "versus-incident: ha.enabled=true is an ENTERPRISE capability and requires a license. Set enterprise.licenseKey (e.g. --set enterprise.licenseKey=...) or enterprise.existingSecret to reference a Secret that holds it." -}}
  {{- end -}}
  {{- $replicas := int (default 1 .Values.replicaCount) -}}
  {{- if lt $replicas 1 -}}
    {{- fail (printf "versus-incident: replicaCount must be >= 1, got %d." $replicas) -}}
  {{- end -}}
{{- end -}}
{{- end -}}

{{/*
Validate agent configuration.

Caught here:
  - unrecognised agent.mode
  - agent.enable=true with replicaCount > 1 (the agent worker is single-
    writer to the catalog/detect log; multiple replicas race)
  - agent.ai.enable=true with empty agent.ai.apiKey
  - detect mode without agent.ai.enable=true (silently dry-runs — surface it)
*/}}
{{- define "versus-incident.validateAgent" -}}
{{- if .Values.agent.enable -}}
  {{- $mode := .Values.agent.mode | default "training" -}}
  {{- if not (has $mode (list "training" "shadow" "detect")) -}}
    {{- fail (printf "versus-incident: agent.mode=%q is not recognised. Valid values: training, shadow, detect." $mode) -}}
  {{- end -}}
  {{- $replicas := int (default 1 .Values.replicaCount) -}}
  {{- if and (gt $replicas 1) (not .Values.ha.enabled) -}}
    {{- fail (printf "versus-incident: agent.enable=true with %d replicas. The OSS agent worker is single-writer to the pattern catalog and detect log; running multiple replicas will produce racing writes. Set replicaCount=1, or enable ha.enabled=true (enterprise) which partitions signal sources across replicas by hash-ownership." $replicas) -}}
  {{- end -}}
  {{- if .Values.agent.ai.enable -}}
    {{- if not .Values.agent.ai.apiKey -}}
      {{- fail "versus-incident: agent.ai.enable=true but agent.ai.apiKey is empty. Set the OpenAI API key (preferably via --set agent.ai.apiKey or an external secret)." -}}
    {{- end -}}
  {{- end -}}
  {{- if and (eq $mode "detect") (not .Values.agent.ai.enable) -}}
    {{/* Not fatal — detect mode without AI is a valid dry-run. Just a hint. */}}
  {{- end -}}
{{- end -}}
{{- end -}}

{{/*
Validate the Kubernetes reader role.

With auth.mode=in_cluster the connector reads the cluster as the pod
ServiceAccount, so it needs the reader role. Turning the role off without
saying who grants that access leaves every page "permission denied".
*/}}
{{- define "versus-incident.validateKubernetesReaderRBAC" -}}
{{- $rbac := .Values.kubernetesReaderRBAC | default dict -}}
{{- if hasKey $rbac "gatewayAPI" -}}
  {{- fail "versus-incident: kubernetesReaderRBAC.gatewayAPI was replaced by kubernetesReaderRBAC.optionalKinds (true by default: Gateway API, Argo CD, Argo Rollouts and Flux kinds). Remove gatewayAPI and set optionalKinds." -}}
{{- end -}}
{{- if and (include "versus-incident.kubernetesReaderRBACEnabled" .) (not .Values.serviceAccount.create) (not .Values.serviceAccount.name) -}}
  {{- fail "versus-incident: the Kubernetes reader role is enabled but serviceAccount.create=false and serviceAccount.name is empty, so the role would be bound to the namespace's default ServiceAccount. Set serviceAccount.name to the ServiceAccount the pod uses, or set serviceAccount.create=true." -}}
{{- end -}}
{{- if and (include "versus-incident.kubernetesInCluster" .) (eq (include "versus-incident.kubernetesReaderRBACSetting" .) "false") (not $rbac.external) -}}
  {{- fail "versus-incident: kubernetesReaderRBAC.enabled=false, but the Kubernetes connector uses auth.mode=in_cluster and needs read access to the cluster. Remove kubernetesReaderRBAC.enabled to let the chart create the read-only role, set kubernetesReaderRBAC.external=true if you bind the ServiceAccount to your own role, or set connectors.kubernetes.enabled=false to turn the connector off." -}}
{{- end -}}
{{- end -}}

{{/*
Refuse excluding the kinds every Kubernetes view is built from.
*/}}
{{- define "versus-incident.validateExcludeResources" -}}
{{- range $resource := . -}}
{{- if has $resource (list "pods" "namespaces") -}}
{{- fail (printf "versus-incident: connectors.kubernetes.excludeResources cannot exclude %q: every Kubernetes view is built from it." $resource) -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/*
Validate the AWS connector.

Caught here:
  - connectors.aws.credentials.existingSecret set while the connector is off,
    so the keys would be mounted for nothing
  - the same Secret wiring alongside the aws.accessKeyId/aws.secretAccessKey
    keys the SNS or SQS listener uses, which would set AWS_ACCESS_KEY_ID twice
  - an account ID that is not 12 digits, which the binary refuses at start
*/}}
{{- define "versus-incident.validateAWS" -}}
{{- $aws := (.Values.connectors | default dict).aws | default dict -}}
{{- $credentials := $aws.credentials | default dict -}}
{{- if $credentials.existingSecret -}}
  {{- if not $aws.enable -}}
    {{- fail (printf "versus-incident: connectors.aws.credentials.existingSecret=%q is set but connectors.aws.enable is false. Set connectors.aws.enable=true to read AWS with these keys, or remove connectors.aws.credentials.existingSecret." (toString $credentials.existingSecret)) -}}
  {{- end -}}
  {{- $listenerAWS := .Values.aws | default dict -}}
  {{- if and (or .Values.alert.sns.enable .Values.alert.sqs.enable) $listenerAWS.accessKeyId $listenerAWS.secretAccessKey -}}
    {{- fail "versus-incident: connectors.aws.credentials.existingSecret and aws.accessKeyId/aws.secretAccessKey both set AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY for the same container. Keep one: remove aws.accessKeyId and aws.secretAccessKey to let the SNS/SQS listener use the keys from the Secret too." -}}
  {{- end -}}
{{- end -}}
{{- range $index, $account := ($aws.accounts | default list) -}}
  {{- $id := include "versus-incident.awsAccountId" ($account | default dict).accountId -}}
  {{- if not (regexMatch "^[0-9]{12}$" $id) -}}
    {{- fail (printf "versus-incident: connectors.aws.accounts[%d].accountId=%q is not a 12-digit AWS account ID. Use the Account value from `aws sts get-caller-identity`, quoted in a values file (accountId: \"111122223333\") so a leading zero is kept." $index $id) -}}
  {{- end -}}
{{- end -}}
{{- end -}}

{{/*
Seconds in a learning-worker duration, or empty when the text is not one.
The worker reads days (90d) or a Go duration (2160h, 1h30m).
*/}}
{{- define "versus-incident.learningWorkerDurationSeconds" -}}
{{- $text := toString . -}}
{{- if regexMatch "^[+-]?[0-9]+d$" $text -}}
{{- $days := int64 (trimSuffix "d" (trimPrefix "+" $text)) -}}
{{- if and (ge $days 0) (le $days 36500) -}}
{{- mul $days 86400 -}}
{{- end -}}
{{- else if regexMatch "^[+]?(([0-9]+(\\.[0-9]*)?|\\.[0-9]+)(ns|us|µs|μs|ms|s|m|h))+$" $text -}}
{{- $units := dict "h" 3600.0 "m" 60.0 "s" 1.0 "ms" 0.001 "us" 0.000001 "µs" 0.000001 "μs" 0.000001 "ns" 0.000000001 -}}
{{- $total := 0.0 -}}
{{- range regexFindAll "([0-9]+(\\.[0-9]*)?|\\.[0-9]+)(ns|us|µs|μs|ms|s|m|h)" $text -1 -}}
{{- $number := regexFind "^[0-9.]+" . -}}
{{- $total = addf $total (mulf (float64 $number) (get $units (trimPrefix $number .))) -}}
{{- end -}}
{{- $total -}}
{{- end -}}
{{- end -}}

{{/*
Validate learningWorker.history with the rules the worker applies when it
reads workers.yaml, so a bad value fails the install instead of the worker
start. Checked only with the worker on; type none renders no file, so only
the type is checked then.
*/}}
{{- define "versus-incident.validateLearningWorkerHistory" -}}
{{- if include "versus-incident.learningWorkerEnabled" . -}}
{{- $h := include "versus-incident.learningWorkerHistory" . | fromJson -}}
{{- if not (has $h.type (list "none" "s3")) -}}
  {{- fail (printf "versus-incident: learningWorker.history.type must be none or s3, got %q." $h.type) -}}
{{- end -}}
{{- if eq $h.type "s3" -}}
{{- $seconds := include "versus-incident.learningWorkerDurationSeconds" $h.retention -}}
{{- if or (not $seconds) (lt (float64 $seconds) 86400.0) (gt (float64 $seconds) 315360000.0) -}}
  {{- fail (printf "versus-incident: learningWorker.history.retention must be a duration from 1d to 3650d (days such as 90d, or a Go duration such as 2160h), got %q." $h.retention) -}}
{{- end -}}
{{- if not $h.bucket -}}
  {{- fail "versus-incident: learningWorker.history.type=s3 needs learningWorker.history.s3.bucket. Set the bucket name, or set learningWorker.history.type=none." -}}
{{- end -}}
{{- range $key, $max := dict "bucket" 63 "prefix" 256 "region" 64 -}}
{{- $value := get $h $key -}}
{{- if or (regexMatch "[\\x00-\\x1f\\x7f]" $value) (gt (len $value) $max) -}}
  {{- fail (printf "versus-incident: learningWorker.history.s3.%s must be text of at most %d characters with no control characters, got %d characters." $key $max (len $value)) -}}
{{- end -}}
{{- end -}}
{{- with $h.endpoint -}}
{{- $parsed := dict -}}
{{- /* Only URLs the worker's parser accepts reach urlParse, which aborts
       the render on a parse error: a host or bracketed IPv6 address, an
       optional numeric port, and a path with valid escapes. User info
       (an @ before the path) is refused. */ -}}
{{- if regexMatch "^[A-Za-z][A-Za-z0-9+.-]*://(\\[[0-9A-Fa-f:.]+\\]|[^/?#@:%\\[\\]\\s\\x00-\\x1f\\x7f]+)(:[0-9]*)?([/?#]([^\\s%\\x00-\\x1f\\x7f]|%[0-9A-Fa-f]{2})*)?$" . -}}
{{- $parsed = urlParse . -}}
{{- end -}}
{{- if or (not (has (lower (get $parsed "scheme" | toString)) (list "http" "https"))) (not (get $parsed "host")) -}}
  {{- fail (printf "versus-incident: learningWorker.history.s3.endpoint must be an http or https URL with no user or password, such as http://minio.minio:9000, got %q." .) -}}
{{- end -}}
{{- end -}}
{{- if not (or (kindIs "invalid" $h.pathStyle) (kindIs "bool" $h.pathStyle)) -}}
  {{- fail (printf "versus-incident: learningWorker.history.s3.pathStyle must be true or false, got %v." $h.pathStyle) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
