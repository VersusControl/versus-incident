{{/*
The main container and the learning-worker container are built from the
helpers in this file, so the two pods cannot drift apart. Each helper output
starts with a newline and keeps the indentation of a Deployment pod template;
include it right after the key with {{- include ... }}.
*/}}

{{/*
"true" when the pods get agent_sources.yaml: the agent is on, or the learning
worker is on and data sources are set. The worker reads the metric and trace
sources linked to its clusters even with agent.enable=false, so the file then
reaches both pods. With the worker on and no sources there is nothing to read,
and the main pod stays as it is with the worker off. With the agent and the
worker both off, sources listed in values stay unread: no file, no mount, and
no new traffic from the main pod.
*/}}
{{- define "versus-incident.agentSourcesFile" -}}
{{- if or .Values.agent.enable (and (.Values.learningWorker | default dict).enabled .Values.agent.sources) -}}
true
{{- end -}}
{{- end -}}

{{/*
Pod annotations shared by the main pod and the learning worker: the config
and Secret checksums, so a change to either rolls both.
*/}}
{{- define "versus-incident.appPodAnnotations" }}
        checksum/config: {{ include (print $.Template.BasePath "/configmap.yaml") . | sha256sum }}
        checksum/secret: {{ include (print $.Template.BasePath "/secret.yaml") . | sha256sum }}
        {{- if include "versus-incident.bundledRedisInUse" . }}
        # Restart with the bundled Redis whenever its password changes.
        checksum/redis-password: {{ include "versus-incident.redisPasswordChecksum" . }}
        {{- end }}
{{- end }}

{{/*
The init container that waits for the bundled Redis, shared by the main pod
and the learning worker: on-call pings Redis at startup in both roles.
*/}}
{{- define "versus-incident.waitForRedisInitContainer" }}
      {{- if include "versus-incident.bundledRedisInUse" . }}
      # Wait for the bundled Redis before starting: on-call pings Redis at
      # startup and exits if it does not answer.
      initContainers:
        - name: wait-for-redis
          image: {{ include "versus-incident.redisImage" . | quote }}
          imagePullPolicy: {{ include "versus-incident.redisImagePullPolicy" . }}
          {{- with .Values.securityContext }}
          securityContext:
            {{- toYaml . | nindent 12 }}
          {{- end }}
          command: ["/bin/sh", "-c"]
          args:
            - |
              deadline=$(( $(date +%s) + {{ .Values.redis.waitTimeoutSeconds | default 120 | int }} ))
              until redis-cli -h {{ include "versus-incident.redisFullname" . }} -p 6379 ping 2>/dev/null | grep -q PONG; do
                if [ "$(date +%s)" -ge "$deadline" ]; then
                  echo "Redis {{ include "versus-incident.redisFullname" . }}:6379 did not answer within {{ .Values.redis.waitTimeoutSeconds | default 120 | int }}s"
                  exit 1
                fi
                sleep 2
              done
              echo "Redis {{ include "versus-incident.redisFullname" . }}:6379 is ready"
          {{- if include "versus-incident.redisAuthEnabled" . }}
          env:
            {{- include "versus-incident.redisCliAuthEnv" . | nindent 12 }}
          {{- end }}
          resources:
            limits:
              cpu: 100m
              memory: 32Mi
            requests:
              cpu: 10m
              memory: 16Mi
      {{- end }}
{{- end }}

{{/*
Container environment shared by the main pod and the learning worker, so the
worker reads the same storage, license, connector, channel and on-call
settings as the main process. The worker adds only its role and identity.
*/}}
{{- define "versus-incident.appEnv" }}
            {{- /* Sign-in secret. A user-supplied Secret is read as optional
                   so the pod starts and the app logs which Secret is missing,
                   instead of a bare CreateContainerConfigError. */}}
            - name: GATEWAY_SECRET
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.gatewaySecretName" . }}
                  key: {{ include "versus-incident.gatewaySecretKey" . }}
                  {{- if .Values.gatewaySecretExistingSecret }}
                  optional: true
                  {{- end }}
            - name: GATEWAY_SECRET_REQUIRED
              value: "true"
            {{- if .Values.gatewaySecretExistingSecret }}
            {{- /* "$$" is how Kubernetes writes a literal "$" in an env value. */}}
            - name: GATEWAY_SECRET_HINT
              value: {{ printf "create it with: kubectl -n %s create secret generic %s --from-literal=%s=$$(openssl rand -hex 32), then restart the pod" .Release.Namespace (include "versus-incident.gatewaySecretName" .) (include "versus-incident.gatewaySecretKey" .) | quote }}
            {{- end }}

            {{- /* Alert token. A user-supplied Secret is read as optional, so the
                   app starts far enough to log that the token is missing. */}}
            {{- if or .Values.alert.tokens .Values.alert.tokensExistingSecret }}
            - name: ALERT_TOKENS
              valueFrom:
                secretKeyRef:
                  {{- if .Values.alert.tokensExistingSecret }}
                  name: {{ .Values.alert.tokensExistingSecret }}
                  key: {{ .Values.alert.tokensExistingSecretKey | default "alert_tokens" }}
                  optional: true
                  {{- else }}
                  name: {{ include "versus-incident.fullname" . }}-secrets
                  key: alert_tokens
                  {{- end }}
            - name: ALERT_TOKENS_REQUIRED
              value: "true"
            {{- end }}

            {{- /* HA / multi-instance identity. On a StatefulSet the
                   POD_NAME trailing ordinal (Downward API) is the authoritative
                   instance index; INSTANCE_COUNT is the replica count. The
                   binary partitions signal sources + the SLO scheduler job by
                   hash-ownership so exactly one replica owns each. HA and the
                   learning worker are enterprise capabilities, so both need
                   LICENSE_KEY. */}}
            {{- if .Values.ha.enabled }}
            - name: POD_NAME
              valueFrom:
                fieldRef:
                  fieldPath: metadata.name
            - name: INSTANCE_COUNT
              value: {{ .Values.replicaCount | quote }}
            {{- end }}
            {{- if include "versus-incident.enterpriseLicenseWired" . }}
            - name: LICENSE_KEY
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.licenseSecretName" . }}
                  key: {{ include "versus-incident.licenseSecretKey" . }}
            {{- if or .Values.enterprise.secretKey .Values.enterprise.secretKeyExistingSecret }}
            - name: VERSUS_ENTERPRISE_SECRET_KEY
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.enterpriseSecretKeyName" . }}
                  key: {{ include "versus-incident.enterpriseSecretKeyKey" . }}
            {{- end }}
            {{- end }}

            {{- /* Storage backend. HA derives postgres (shared multi-writer
                   store); the binary log.Fatals on file + INSTANCE_COUNT>1. */}}
            - name: STORAGE_TYPE
              value: {{ include "versus-incident.storageType" . | quote }}
            {{- if eq (include "versus-incident.storageType" .) "postgres" }}
            - name: POSTGRES_DSN
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.postgresSecretName" . }}
                  key: {{ include "versus-incident.postgresSecretKey" . }}
            {{- end }}

            {{- /* Agent (opt-in). Detect mode requires agent.ai.apiKey. */}}
            {{- if .Values.agent.enable }}
            - name: AGENT_ENABLE
              value: "true"
            - name: AGENT_MODE
              value: {{ .Values.agent.mode | default "training" | quote }}
            {{- if .Values.agent.newServiceGrace }}
            - name: AGENT_NEW_SERVICE_GRACE
              value: {{ .Values.agent.newServiceGrace | quote }}
            {{- end }}
            {{- if .Values.agent.ai.enable }}
            - name: AGENT_AI_ENABLE
              value: "true"
            - name: AGENT_AI_PROVIDER
              value: {{ .Values.agent.ai.provider | default "openai" | quote }}
            - name: AGENT_AI_MODEL
              value: {{ .Values.agent.ai.model | default "gpt-4o-mini" | quote }}
            - name: AGENT_AI_API_KEY
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.fullname" . }}-secrets
                  key: agent_ai_api_key
            {{- end }}
            {{- /* Analyze-tool credentials — injected from the Secret and
                   expanded into tools.yaml via ${VAR}, never rendered into
                   the ConfigMap. */}}
            {{- $git := ((( .Values.agent.tools | default dict).recentChanges | default dict).git | default dict) }}
            - name: GIT_AUTH_TOKEN
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.fullname" . }}-secrets
                  key: git_auth_token
            {{- range $i, $repo := ($git.repos | default list) }}
            {{- if $repo.auth }}
            - name: GIT_AUTH_TOKEN_{{ $i }}
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.fullname" $ }}-secrets
                  key: git_auth_token_{{ $i }}
            {{- end }}
            {{- end }}
                {{- end }}
            {{- $kubernetes := (.Values.connectors | default dict).kubernetes | default dict }}
            {{- if include "versus-incident.kubernetesConnectorEnabled" . }}
            {{- if $kubernetes.multiple }}
            {{- range $cluster := $kubernetes.clusters }}
            {{- $id := $cluster.clusterId | default $cluster.clusterID }}
            {{- range $key := list "token" "ca_data" "client_certificate_data" "client_key_data" "aks_client_secret" "actor_token" "actor_client_certificate_data" "actor_client_key_data" "actor_aks_client_secret" }}
            - name: KUBERNETES_CLUSTER_{{ $id | upper | replace "-" "_" }}_{{ $key | upper }}
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.fullname" $ }}-secrets
                  key: kubernetes_cluster_{{ $id }}_{{ $key }}
            {{- end }}
            {{- end }}
            {{- else }}
            - name: KUBERNETES_TOKEN
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.fullname" . }}-secrets
                  key: kubernetes_token
            - name: KUBERNETES_CA_DATA
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.fullname" . }}-secrets
                  key: kubernetes_ca_data
            - name: KUBERNETES_CLIENT_CERTIFICATE_DATA
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.fullname" . }}-secrets
                  key: kubernetes_client_certificate_data
            - name: KUBERNETES_CLIENT_KEY_DATA
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.fullname" . }}-secrets
                  key: kubernetes_client_key_data
            - name: KUBERNETES_AKS_CLIENT_SECRET
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.fullname" . }}-secrets
                  key: kubernetes_aks_client_secret
            {{- range $key := list "token" "client_certificate_data" "client_key_data" "aks_client_secret" }}
            - name: KUBERNETES_ACTOR_{{ $key | upper }}
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.fullname" $ }}-secrets
                  key: kubernetes_actor_{{ $key }}
            {{- end }}
                {{- end }}
            {{- end }}

            {{- if .Values.alert.slack.enable }}
            - name: SLACK_ENABLE
              value: "true"
            - name: SLACK_TOKEN
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.fullname" . }}-secrets
                  key: slack_token
            - name: SLACK_CHANNEL_ID
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.fullname" . }}-secrets
                  key: slack_channel_id
            {{- end }}
            
            {{- /* Proxy configuration */ -}}
            {{- if .Values.proxy.url }}
            - name: PROXY_URL
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.fullname" . }}-secrets
                  key: proxy_url
            {{- if .Values.proxy.username }}
            - name: PROXY_USERNAME
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.fullname" . }}-secrets
                  key: proxy_username
            {{- end }}
            {{- if .Values.proxy.password }}
            - name: PROXY_PASSWORD
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.fullname" . }}-secrets
                  key: proxy_password
            {{- end }}
            {{- end }}
            
            {{- if .Values.alert.telegram.enable }}
            - name: TELEGRAM_ENABLE
              value: "true"
            - name: TELEGRAM_BOT_TOKEN
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.fullname" . }}-secrets
                  key: telegram_bot_token
            - name: TELEGRAM_CHAT_ID
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.fullname" . }}-secrets
                  key: telegram_chat_id
            {{- if .Values.alert.telegram.useProxy }}
            - name: TELEGRAM_USE_PROXY
              value: "true"
            {{- end }}
            {{- end }}
            
            {{- if .Values.alert.viber.enable }}
            - name: VIBER_ENABLE
              value: "true"
            - name: VIBER_BOT_TOKEN
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.fullname" . }}-secrets
                  key: viber_bot_token
            - name: VIBER_USER_ID
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.fullname" . }}-secrets
                  key: viber_user_id
            - name: VIBER_CHANNEL_ID
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.fullname" . }}-secrets
                  key: viber_channel_id
            - name: VIBER_API_TYPE
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.fullname" . }}-secrets
                  key: viber_api_type
            {{- if .Values.alert.viber.useProxy }}
            - name: VIBER_USE_PROXY
              value: "true"
            {{- end }}
            {{- end }}
            
            {{- if .Values.alert.email.enable }}
            - name: EMAIL_ENABLE
              value: "true"
            - name: SMTP_HOST
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.fullname" . }}-secrets
                  key: smtp_host
            - name: SMTP_PORT
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.fullname" . }}-secrets
                  key: smtp_port
            - name: SMTP_USERNAME
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.fullname" . }}-secrets
                  key: smtp_username
            - name: SMTP_PASSWORD
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.fullname" . }}-secrets
                  key: smtp_password
            - name: EMAIL_TO
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.fullname" . }}-secrets
                  key: email_to
            - name: EMAIL_SUBJECT
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.fullname" . }}-secrets
                  key: email_subject
            {{- end }}
            
            {{- if .Values.alert.msteams.enable }}
            - name: MSTEAMS_ENABLE
              value: "true"
            - name: MSTEAMS_POWER_AUTOMATE_URL
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.fullname" . }}-secrets
                  key: msteams_power_automate_url
            {{- range $key, $val := .Values.alert.msteams.otherPowerUrls }}
            - name: MSTEAMS_OTHER_POWER_URL_{{ $key | upper }}
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.fullname" $ }}-secrets
                  key: msteams_other_power_url_{{ $key }}
            {{- end }}
            {{- end }}
            
            {{- if .Values.alert.lark.enable }}
            - name: LARK_ENABLE
              value: "true"
            - name: LARK_WEBHOOK_URL
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.fullname" . }}-secrets
                  key: lark_webhook_url
            {{- range $key, $val := .Values.alert.lark.otherWebhookUrls }}
            - name: LARK_OTHER_WEBHOOK_URL_{{ $key | upper }}
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.fullname" $ }}-secrets
                  key: lark_other_webhook_url_{{ $key }}
            {{- end }}
            {{- if .Values.alert.lark.useProxy }}
            - name: LARK_USE_PROXY
              value: "true"
            {{- end }}
            {{- end }}
            
            {{- if .Values.alert.sns.enable }}
            - name: SNS_ENABLE
              value: "true"
            {{- if .Values.alert.sns.topicArn }}
            - name: SNS_TOPIC_ARN
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.fullname" . }}-secrets
                  key: sns_topic_arn
            {{- end }}
            {{- if .Values.alert.sns.httpsEndpointSubscription }}
            - name: SNS_HTTPS_ENDPOINT_SUBSCRIPTION
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.fullname" . }}-secrets
                  key: sns_https_endpoint_subscription
            {{- end }}
            {{- end }}
            
            {{- if .Values.alert.sqs.enable }}
            - name: SQS_ENABLE
              value: "true"
            - name: SQS_QUEUE_URL
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.fullname" . }}-secrets
                  key: sqs_queue_url
            {{- end }}
            
            {{- if or .Values.oncall.enable .Values.oncall.initializedOnly }}
            - name: ONCALL_ENABLE
              value: "{{ .Values.oncall.enable }}"
            - name: ONCALL_INITIALIZED_ONLY
              value: "{{ .Values.oncall.initializedOnly }}"
            - name: ONCALL_WAIT_MINUTES
              value: "{{ .Values.oncall.waitMinutes }}"
            - name: ONCALL_PROVIDER
              value: "{{ .Values.oncall.provider }}"
            
            {{- if eq .Values.oncall.provider "aws_incident_manager" }}
            - name: AWS_INCIDENT_MANAGER_RESPONSE_PLAN_ARN
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.fullname" . }}-secrets
                  key: aws_incident_manager_response_plan_arn
            {{- range $key, $val := .Values.oncall.awsIncidentManager.otherResponsePlanArns }}
            - name: AWS_INCIDENT_MANAGER_OTHER_RESPONSE_PLAN_ARN_{{ $key | upper }}
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.fullname" $ }}-secrets
                  key: aws_incident_manager_other_response_plan_arn_{{ $key }}
            {{- end }}
            {{- end }}
            
            {{- if eq .Values.oncall.provider "pagerduty" }}
            - name: PAGERDUTY_ROUTING_KEY
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.fullname" . }}-secrets
                  key: pagerduty_routing_key
            {{- range $key, $val := .Values.oncall.pagerduty.otherRoutingKeys }}
            - name: PAGERDUTY_OTHER_ROUTING_KEY_{{ $key | upper }}
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.fullname" $ }}-secrets
                  key: pagerduty_other_routing_key_{{ $key }}
            {{- end }}
            {{- end }}

            {{- if eq .Values.oncall.provider "servicenow" }}
            - name: SERVICENOW_INSTANCE_URL
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.fullname" . }}-secrets
                  key: servicenow_instance_url
            - name: SERVICENOW_USERNAME
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.fullname" . }}-secrets
                  key: servicenow_username
            - name: SERVICENOW_PASSWORD
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.fullname" . }}-secrets
                  key: servicenow_password
            {{- range $key, $val := .Values.oncall.servicenow.otherInstanceUrls }}
            - name: SERVICENOW_OTHER_INSTANCE_URL_{{ $key | upper }}
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.fullname" $ }}-secrets
                  key: servicenow_other_instance_url_{{ $key }}
            {{- end }}
            {{- end }}

            {{- if eq .Values.oncall.provider "incident_io" }}
            - name: INCIDENTIO_API_KEY
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.fullname" . }}-secrets
                  key: incidentio_api_key
            - name: INCIDENTIO_ALERT_SOURCE_CONFIG_ID
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.fullname" . }}-secrets
                  key: incidentio_alert_source_config_id
            {{- range $key, $val := .Values.oncall.incidentIo.otherAlertSourceConfigIds }}
            - name: INCIDENTIO_OTHER_ALERT_SOURCE_CONFIG_ID_{{ $key | upper }}
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.fullname" $ }}-secrets
                  key: incidentio_other_alert_source_config_id_{{ $key }}
            {{- end }}
            {{- end }}
            
            {{- /* Redis configuration - used for on-call functionality */}}
            - name: REDIS_HOST
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.fullname" . }}-secrets
                  key: redis_host
            - name: REDIS_PORT
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.fullname" . }}-secrets
                  key: redis_port
            {{- if not .Values.redis.enabled }}
            - name: REDIS_PASSWORD
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.fullname" . }}-secrets
                  key: redis_password
            {{- else if include "versus-incident.redisAuthEnabled" . }}
            - name: REDIS_PASSWORD
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.redisSecretName" . }}
                  key: {{ include "versus-incident.redisSecretKey" . }}
            {{- else }}
            - name: REDIS_PASSWORD
              value: ""
            {{- end }}
            {{- if not .Values.redis.enabled }}
            - name: REDIS_INSECURE_SKIP_VERIFY
              value: "{{ .Values.externalRedis.insecureSkipVerify }}"
            - name: REDIS_DB
              value: "{{ .Values.externalRedis.db }}"
            {{- if .Values.externalRedis.connectionTimeout }}
            - name: REDIS_CONNECTION_TIMEOUT
              value: "{{ .Values.externalRedis.connectionTimeout }}"
            {{- end }}
            {{- if .Values.externalRedis.readTimeout }}
            - name: REDIS_READ_TIMEOUT
              value: "{{ .Values.externalRedis.readTimeout }}"
            {{- end }}
            {{- if .Values.externalRedis.writeTimeout }}
            - name: REDIS_WRITE_TIMEOUT
              value: "{{ .Values.externalRedis.writeTimeout }}"
            {{- end }}
            {{- if .Values.externalRedis.maxRetries }}
            - name: REDIS_MAX_RETRIES
              value: "{{ .Values.externalRedis.maxRetries }}"
            {{- end }}
            {{- if .Values.externalRedis.minRetryBackoff }}
            - name: REDIS_MIN_RETRY_BACKOFF
              value: "{{ .Values.externalRedis.minRetryBackoff }}"
            {{- end }}
            {{- if .Values.externalRedis.maxRetryBackoff }}
            - name: REDIS_MAX_RETRY_BACKOFF
              value: "{{ .Values.externalRedis.maxRetryBackoff }}"
            {{- end }}
            {{- if .Values.externalRedis.tls.enabled }}
            - name: REDIS_TLS
              value: "{{ .Values.externalRedis.tls.enabled }}"
            {{- if .Values.externalRedis.tls.caFile }}
            - name: REDIS_TLS_CA_FILE
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.fullname" . }}-secrets
                  key: redis_tls_ca_file
            {{- end }}
            {{- if .Values.externalRedis.tls.certFile }}
            - name: REDIS_TLS_CERT_FILE
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.fullname" . }}-secrets
                  key: redis_tls_cert_file
            {{- end }}
            {{- if .Values.externalRedis.tls.keyFile }}
            - name: REDIS_TLS_KEY_FILE
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.fullname" . }}-secrets
                  key: redis_tls_key_file
            {{- end }}
            {{- else }}
            - name: REDIS_TLS
              value: "false"
            {{- end }}
            {{- else }}
            - name: REDIS_INSECURE_SKIP_VERIFY
              value: "false"
            - name: REDIS_DB
              value: "0"
            {{- end }}
            {{- end }}
            
            {{- if or .Values.alert.sns.enable .Values.alert.sqs.enable }}
            {{- $aws := .Values.aws | default dict }}
            {{- if and $aws.accessKeyId $aws.secretAccessKey }}
            - name: AWS_ACCESS_KEY_ID
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.fullname" . }}-secrets
                  key: aws_access_key_id
            - name: AWS_SECRET_ACCESS_KEY
              valueFrom:
                secretKeyRef:
                  name: {{ include "versus-incident.fullname" . }}-secrets
                  key: aws_secret_access_key
            {{- end }}
            {{- if $aws.region }}
            - name: AWS_REGION
              value: "{{ $aws.region }}"
            {{- end }}
            {{- end }}

            {{- /* Operator-supplied env. The agent_sources.yaml block is
                   rendered verbatim from values, so credentials there must be
                   written as ${VAR} and supplied here (or via extraEnvFrom)
                   rather than as literals in the ConfigMap. */}}
            {{- with .Values.extraEnv }}
            {{- toYaml . | nindent 12 }}
            {{- end }}
{{- end }}

{{/*
Container volume mounts shared by the main pod and the learning worker: the
same config files from the one ConfigMap, and the writable /tmp.
*/}}
{{- define "versus-incident.appVolumeMounts" }}
            - name: config-volume
              mountPath: /app/config/config.yaml
              subPath: config.yaml
            - name: config-volume
              mountPath: /app/config/connectors.yaml
              subPath: connectors.yaml
            {{- if include "versus-incident.agentSourcesFile" . }}
            - name: config-volume
              mountPath: /app/config/agent_sources.yaml
              subPath: agent_sources.yaml
            {{- end }}
            {{- if .Values.agent.enable }}
            - name: config-volume
              mountPath: /app/config/tools.yaml
              subPath: tools.yaml
            {{- end }}
            {{- if eq (include "versus-incident.storageType" .) "file" }}
            - name: data-volume
              mountPath: /app/data
            {{- end }}
            {{- /* Writable scratch — keeps the container working with
                   readOnlyRootFilesystem=true (securityContext hardening). */}}
            - name: tmp
              mountPath: /tmp
            {{- if .Values.templates.slack }}
            - name: config-volume
              mountPath: /app/config/slack_message.tmpl
              subPath: slack_message.tmpl
            {{- end }}
            {{- if .Values.templates.telegram }}
            - name: config-volume
              mountPath: /app/config/telegram_message.tmpl
              subPath: telegram_message.tmpl
            {{- end }}
            {{- if .Values.templates.email }}
            - name: config-volume
              mountPath: /app/config/email_message.tmpl
              subPath: email_message.tmpl
            {{- end }}
            {{- if .Values.templates.msteams }}
            - name: config-volume
              mountPath: /app/config/msteams_message.tmpl
              subPath: msteams_message.tmpl
            {{- end }}
            {{- if .Values.templates.lark }}
            - name: config-volume
              mountPath: /app/config/lark_message.tmpl
              subPath: lark_message.tmpl
            {{- end }}
{{- end }}

{{/*
Pod volumes shared by the main pod and the learning worker.
*/}}
{{- define "versus-incident.appVolumes" }}
        - name: config-volume
          configMap:
            name: {{ include "versus-incident.fullname" . }}-config
        - name: tmp
          emptyDir: {}
        {{- if eq (include "versus-incident.storageType" .) "file" }}
        - name: data-volume
          {{- if .Values.storage.persistence.enabled }}
          persistentVolumeClaim:
            claimName: {{ .Values.storage.persistence.existingClaim | default (printf "%s-data" (include "versus-incident.fullname" .)) }}
          {{- else }}
          emptyDir: {}
          {{- end }}
        {{- end }}
{{- end }}
