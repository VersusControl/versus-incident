{{/*
"true" when the learning worker is on. learningWorker may be missing from the
values of a release installed before the worker existed.
*/}}
{{- define "versus-incident.learningWorkerEnabled" -}}
{{- if ((.Values.learningWorker | default dict).enabled) -}}
true
{{- end -}}
{{- end -}}

{{/*
"true" when the pods get the Enterprise LICENSE_KEY: HA and the learning
worker are both Enterprise capabilities.
*/}}
{{- define "versus-incident.enterpriseLicenseWired" -}}
{{- if or .Values.ha.enabled (include "versus-incident.learningWorkerEnabled" .) -}}
true
{{- end -}}
{{- end -}}

{{/*
Learning-worker replica count (default 1).
*/}}
{{- define "versus-incident.learningWorkerReplicas" -}}
{{- $replicas := (.Values.learningWorker | default dict).replicas -}}
{{- if kindIs "invalid" $replicas -}}1{{- else -}}{{- int $replicas -}}{{- end -}}
{{- end -}}

{{/*
Learning-worker resource name: <fullname>-learning-worker, within 63
characters.
*/}}
{{- define "versus-incident.learningWorkerFullname" -}}
{{- printf "%s-learning-worker" (include "versus-incident.fullname" . | trunc 46 | trimSuffix "-") -}}
{{- end -}}

{{/*
Learning-worker selector labels. The name differs from the main pod's, so the
main Service, PodDisruptionBudget, NetworkPolicy and anti-affinity never
select a worker pod, and the worker's never select a main pod.
*/}}
{{- define "versus-incident.learningWorkerSelectorLabels" -}}
app.kubernetes.io/name: {{ printf "%s-learning-worker" (include "versus-incident.name" . | trunc 46 | trimSuffix "-") }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/component: learning-worker
{{- end -}}

{{- define "versus-incident.learningWorkerLabels" -}}
helm.sh/chart: {{ include "versus-incident.chart" . }}
{{ include "versus-incident.learningWorkerSelectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end -}}

{{/*
"true" when the learning worker runs as its own ServiceAccount instead of the
main pod's: learningWorker.serviceAccount.create, or a name of an existing one.
*/}}
{{- define "versus-incident.learningWorkerOwnServiceAccount" -}}
{{- $sa := ((.Values.learningWorker | default dict).serviceAccount | default dict) -}}
{{- if or $sa.create $sa.name -}}
true
{{- end -}}
{{- end -}}

{{/*
The learning worker's ServiceAccount. By default the main pod's, so the worker
reaches the clusters with the same identity and needs no setup.
*/}}
{{- define "versus-incident.learningWorkerServiceAccountName" -}}
{{- $sa := ((.Values.learningWorker | default dict).serviceAccount | default dict) -}}
{{- if $sa.create -}}
{{- $sa.name | default (include "versus-incident.learningWorkerFullname" .) -}}
{{- else if $sa.name -}}
{{- $sa.name -}}
{{- else -}}
{{- include "versus-incident.serviceAccountName" . -}}
{{- end -}}
{{- end -}}

{{/*
Annotations of the learning worker's own ServiceAccount, as YAML. Unset copies
the main ServiceAccount's annotations (IRSA, Workload Identity), so the worker
keeps the main pod's cloud identity; a map, even an empty one, replaces them.
*/}}
{{- define "versus-incident.learningWorkerServiceAccountAnnotations" -}}
{{- $annotations := ((.Values.learningWorker | default dict).serviceAccount | default dict).annotations -}}
{{- if not (kindIs "map" $annotations) -}}
{{- $annotations = .Values.serviceAccount.annotations -}}
{{- end -}}
{{- with $annotations -}}
{{- toYaml . -}}
{{- end -}}
{{- end -}}

{{/*
learningWorker.history with every key present, for releases whose values
predate it.
*/}}
{{- define "versus-incident.learningWorkerHistory" -}}
{{- $history := ((.Values.learningWorker | default dict).history | default dict) -}}
{{- $s3 := $history.s3 | default dict -}}
{{- dict
    "type" (trim (toString ($history.type | default "none")))
    "retention" (trim (toString ($history.retention | default "90d")))
    "bucket" (trim (toString ($s3.bucket | default "")))
    "prefix" (trim (toString ($s3.prefix | default "")))
    "region" (trim (toString ($s3.region | default "")))
    "endpoint" (trim (toString ($s3.endpoint | default "")))
    "pathStyle" $s3.pathStyle
  | toJson -}}
{{- end -}}

{{/*
The worker's workers.yaml, read from beside its config.yaml. Rendered only
when the worker is on and writes history; otherwise empty, and the worker
runs with its defaults (history type none). Strings are written as JSON
strings, which YAML reads as they are.
*/}}
{{- define "versus-incident.learningWorkerFile" -}}
{{- if include "versus-incident.learningWorkerEnabled" . -}}
{{- $h := include "versus-incident.learningWorkerHistory" . | fromJson -}}
{{- if eq $h.type "s3" -}}
# The learning worker's own settings, read once when it starts.
worker:
  history:
    type: s3
    retention: {{ $h.retention | toJson }}
    s3:
      bucket: {{ $h.bucket | toJson }}
      {{- if $h.prefix }}
      prefix: {{ $h.prefix | toJson }}
      {{- end }}
      {{- if $h.region }}
      region: {{ $h.region | toJson }}
      {{- end }}
      {{- if $h.endpoint }}
      endpoint: {{ $h.endpoint | toJson }}
      {{- end }}
      path_style: {{ if $h.pathStyle }}true{{ else }}false{{ end }}
{{ end -}}
{{- end -}}
{{- end -}}

{{/*
"true" when the learning worker gets its own NetworkPolicy. Unset follows the
main pod's policy (ha.enabled with ha.networkPolicy.enabled); true or false
decides.
*/}}
{{- define "versus-incident.learningWorkerNetworkPolicyEnabled" -}}
{{- $enabled := (((.Values.learningWorker | default dict).networkPolicy | default dict).enabled) -}}
{{- if kindIs "bool" $enabled -}}
{{- if $enabled -}}true{{- end -}}
{{- else if and .Values.ha.enabled .Values.ha.networkPolicy.enabled -}}
true
{{- end -}}
{{- end -}}

{{/*
Validate the learning worker. The worker is the Enterprise binary in the
learning-worker role: the OSS image does not have the role, and it shares the
main Postgres with the main pod.

Caught here:
  - the OSS image (repository name versus-incident)
  - no Enterprise license (enterprise.licenseKey / existingSecret)
  - file main storage, which belongs to one process
  - replicas below 1
*/}}
{{- define "versus-incident.validateLearningWorker" -}}
{{- if include "versus-incident.learningWorkerEnabled" . -}}
{{- $repository := toString .Values.image.repository -}}
{{- if eq (base $repository) "versus-incident" -}}
  {{- fail (printf "versus-incident: learningWorker.enabled=true needs the Enterprise image, but image.repository=%q is the OSS image. Set image.repository=ghcr.io/versuscontrol/versus-enterprise (and image.tag), or set learningWorker.enabled=false." $repository) -}}
{{- end -}}
{{- if and (not .Values.enterprise.licenseKey) (not .Values.enterprise.existingSecret) -}}
  {{- fail "versus-incident: learningWorker.enabled=true needs an Enterprise license. Set enterprise.licenseKey or enterprise.existingSecret, or set learningWorker.enabled=false." -}}
{{- end -}}
{{- $type := include "versus-incident.storageType" . -}}
{{- if ne $type "postgres" -}}
  {{- fail (printf "versus-incident: learningWorker.enabled=true needs Postgres main storage, but storage.type=%s. Set storage.type=postgres with storage.postgres.dsn or storage.postgres.dsnExistingSecret, or set learningWorker.enabled=false." $type) -}}
{{- end -}}
{{- $replicas := int (include "versus-incident.learningWorkerReplicas" .) -}}
{{- if lt $replicas 1 -}}
  {{- fail (printf "versus-incident: learningWorker.replicas must be 1 or more, got %d. Set learningWorker.enabled=false to run no worker." $replicas) -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/*
Rules of the Kubernetes reader ClusterRole. Called with a dict: "root" (the
chart context) and "secrets" (add the optional Secret list grant). The main
role and the learning worker's own role share them; the worker's never lists
Secrets.
*/}}
{{- define "versus-incident.kubernetesReaderRules" }}
  - nonResourceURLs: ["/.well-known/openid-configuration", "/openid/v1/jwks"]
    verbs: ["get"]
  - apiGroups: [""]
    resources: ["nodes", "namespaces", "pods", "services", "events", "configmaps", "serviceaccounts", "persistentvolumeclaims", "persistentvolumes"]
    verbs: ["get", "list"]
  {{- if .secrets }}
  - apiGroups: [""]
    resources: ["secrets"]
    verbs: ["list"]
  {{- end }}
  - apiGroups: [""]
    resources: ["pods/log"]
    verbs: ["get"]
  - apiGroups: ["apps"]
    resources: ["deployments", "statefulsets", "daemonsets", "replicasets", "controllerrevisions"]
    verbs: ["get", "list"]
  - apiGroups: ["batch"]
    resources: ["jobs", "cronjobs"]
    verbs: ["get", "list"]
  - apiGroups: ["discovery.k8s.io"]
    resources: ["endpointslices"]
    verbs: ["get", "list"]
  - apiGroups: ["networking.k8s.io"]
    resources: ["ingresses", "networkpolicies"]
    verbs: ["get", "list"]
  - apiGroups: ["autoscaling"]
    resources: ["horizontalpodautoscalers"]
    verbs: ["get", "list"]
  - apiGroups: ["policy"]
    resources: ["poddisruptionbudgets"]
    verbs: ["get", "list"]
  - apiGroups: ["storage.k8s.io"]
    resources: ["storageclasses"]
    verbs: ["get", "list"]
  - apiGroups: ["apiextensions.k8s.io"]
    resources: ["customresourcedefinitions"]
    verbs: ["get", "list"]
  - apiGroups: ["metrics.k8s.io"]
    resources: ["nodes", "pods"]
    verbs: ["get", "list"]
  {{- if .root.Values.kubernetesReaderRBAC.optionalKinds }}
  - apiGroups: ["gateway.networking.k8s.io"]
    resources: ["gateways", "httproutes"]
    verbs: ["get", "list"]
  - apiGroups: ["argoproj.io"]
    resources: ["applications", "rollouts"]
    verbs: ["get", "list"]
  - apiGroups: ["kustomize.toolkit.fluxcd.io"]
    resources: ["kustomizations"]
    verbs: ["get", "list"]
  - apiGroups: ["helm.toolkit.fluxcd.io"]
    resources: ["helmreleases"]
    verbs: ["get", "list"]
  {{- end }}
{{- end }}
