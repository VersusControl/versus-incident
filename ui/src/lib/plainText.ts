/**
 * The one place where codes sent by the API become text a person can read.
 *
 * Every map below turns a code into what is happening and, when something can
 * be done, what to do. A code no map knows is never shown as it came: callers
 * get a readable sentence (`sentenceFor`) or a readable label (`readableLabel`)
 * instead. The code itself stays in the API's own fields.
 */

/** Requests to the Versus API and to the services it talks to. */
const requestCodes: Record<string, string> = {
  unauthorized: "The sign-in was not accepted. Sign in again.",
  forbidden: "Access was denied. Ask an admin for access.",
  permission_required: "Your role doesn't allow this. Ask an admin for access.",
  not_found: "This item no longer exists.",
  timeout: "This took too long to answer. Try again.",
  server_timeout: "This took too long to answer. Try again.",
  request_timeout: "This took too long to answer. Try again.",
  rate_limited: "Too many requests. Wait a moment, then try again.",
  run_throttled: "Versus reached its limit of AI requests for this hour. Try again in the next hour.",
  run_failed: "The agent could not finish. Try again.",
  unavailable: "This is not available right now. Try again in a moment.",
  storage_unavailable: "The Versus database did not answer. Try again in a moment.",
  invalid_request: "Some values are not valid. Check them and try again.",
  invalid_arguments: "Some values are not valid. Check them and try again.",
  invalid_argument: "Some values are not valid. Check them and try again.",
  invalid_body: "Some values are not valid. Check them and try again.",
  bad_request: "Some values are not valid. Check them and try again.",
  internal_server_error: "Versus could not finish this. Try again, and check the server log if it continues.",
  internal_error: "Versus could not finish this. Try again, and check the server log if it continues.",
  service_not_found: "This service no longer exists.",
  ai_off: "AI is off, or it has no usable API key. Check the AI settings, then try again.",
  agent_disabled: "The agent is off. Turn it on in the Versus configuration, then restart Versus.",
  invalid_mapping: "The field names are not valid. Check them and try again.",
  invalid_cursor: "This list changed since you opened it. Reload it.",
  cursor_expired: "This list changed since you opened it. Reload it.",
  metrics_not_served: "Metrics Server was not found in this cluster. Install it, then turn Metrics on.",
  // Codes chat providers answer an alert with.
  invalid_auth: "The channel refused the token. Check the token in Alert channels.",
  not_authed: "The channel refused the token. Check the token in Alert channels.",
  token_revoked: "The channel's token was revoked. Save a new token in Alert channels.",
  token_expired: "The channel's token expired. Save a new token in Alert channels.",
  missing_scope: "The token may not post messages. Give it that permission, then try again.",
  channel_not_found: "The channel was not found. Check its ID in Alert channels.",
  not_in_channel: "The bot is not in this channel. Invite it, then try again.",
  is_archived: "The channel is archived. Choose another one in Alert channels.",
};

/** Why a kind of Kubernetes resource could not be read. */
const clusterReadCodes: Record<string, string> = {
  record_rejected: "Some objects could not be read. Everything else is up to date.",
  record_limit: "There are too many objects to read them all.",
  incomplete_pages: "The cluster did not return the full list.",
  commit_conflict: "The cluster credentials changed during the sync. Versus is trying again.",
  forbidden: "The connector has no permission to read this.",
  unauthorized: "The cluster credentials are missing or were rejected.",
  credential_unavailable: "The cluster credentials are missing or were rejected.",
  proof_unreachable: "Versus can't reach the cloud sign-in service to confirm the cluster credentials. Check the outbound network access.",
  proof_unavailable: "The cloud sign-in service couldn't confirm the cluster credentials. Check the server clock and the connector's permissions.",
  proof_host_not_allowed: "The cloud sign-in address is not one Versus trusts for this cloud. Check the connector's cloud setting.",
  token_endpoint_unreachable: "Versus can't reach the cloud sign-in service to get the cluster credentials. Check DNS, the proxy and outbound access. Versus keeps trying.",
  publication_failed: "The latest data could not be prepared for display.",
  storage_unavailable: "The history database did not answer, so the latest data could not be saved.",
  storage_rejected: "The history database refused to save the latest data.",
  timeout: "The cluster is slow to answer or is limiting reads.",
  throttled: "The cluster is slow to answer or is limiting reads.",
  unavailable: "The cluster could not be read.",
  read_failed: "The cluster could not be read.",
  internal_error: "Reading this cluster stopped on an internal error. Versus tries again on its own. If this repeats, report it with the server log.",
  budget_exhausted: "This sync ran out of time. The rest is read in the next one.",
  namespace_scope: "The connector can read this only in some namespaces.",
  unsupported: "The cluster does not offer this data.",
  syncing: "Still being read for the first time.",
  authority_pending: "Permissions changed, so access is being checked again.",
};

/** Why the logs of a Pod cannot be shown. */
const podLogCodes: Record<string, string> = {
  invalid_arguments: "This Pod has no container with that name. Pick a container and retry.",
  forbidden: "Permission to read these logs was denied.",
  cluster_permission_denied: "Permission to read these logs was denied.",
  unauthorized: "Cluster credentials are unavailable or were rejected.",
  credential_unavailable: "Cluster credentials are unavailable or were rejected.",
  previous_unavailable: "The container has not restarted, so it has no earlier logs.",
  log_stream_busy: "Too many log views are open right now. Close one to continue.",
  upstream_unavailable: "The node serving these logs could not be reached.",
  inventory_not_ready: "The cluster is still being read for the first time. Try again shortly.",
  not_found: "This Pod or container no longer exists.",
  timeout: "The cluster took too long to answer.",
};

/** Why some logs around a break are missing. */
const breakLogCodes: Record<string, string> = {
  restarted_since: "The container restarted more than once since the break, and Kubernetes keeps only the logs from before the last restart.",
  pod_deleted: "The Pod was deleted before Versus could save its logs.",
  capture_late: "Kubernetes no longer had the older logs when Versus read them.",
  rotated: "The node had already removed the older logs.",
  forbidden: "The connector has no permission to read Pod logs.",
  budget: "Versus was reading many logs at once and has not reached these yet.",
  no_logs: "The linked log source has no matching logs for this time.",
};

/** How much of the logs around a break Versus has. */
const breakLogCoverage: Record<string, string> = {
  complete: "All logs in this window were read.",
  partial: "Some logs in this window are missing.",
  none: "No logs could be read for this window.",
  pending: "Logs for this window are still being read.",
};

/** Why a linked data source did not answer. */
const linkedSourceCodes: Record<string, string> = {
  timeout: "It took too long to answer. Check its load.",
  canceled: "It took too long to answer. Check its load.",
  unreachable: "Check its address and that it is running.",
  unavailable: "Check its address and that it is running.",
  unauthorized: "It rejected the credentials. Check them in the data source.",
  "credential rejected": "It rejected the credentials. Check them in the data source.",
  forbidden: "It refused access. Check the permissions of the credentials.",
  "rate limited": "It is limiting requests. Check its rate limits.",
  "backend failed": "It answered with an error. Check its log.",
  "query rejected": "It rejected the query. Check the type of the data source.",
  "invalid request": "It rejected the query. Check the type of the data source.",
  redirected: "It sent Versus to another address. Check the address of the data source.",
  "invalid response": "Its answer could not be read. Check the address and type of the data source.",
  "response too large": "Its answer is too large.",
  "invalid config": "Its settings have a mistake. Check the data source.",
};

/** Why a finding was listed without sending an alert. */
const listedOnlyCodes: Record<string, string> = {
  agent_mode: "The agent is not in Detect mode, so it sends no alerts.",
  layer_in_shadow: "Alerts are off for findings like this one.",
  first_grace: "Found while Versus was still learning this cluster, so no alert was sent.",
  covered_by_data_source: "A linked data source already watches this.",
  notify_pending: "The alert is waiting to be sent.",
  other: "No alert was sent for this finding.",
};

/** Every map, by what its codes describe. */
export const codeText = {
  request: requestCodes,
  clusterRead: clusterReadCodes,
  podLog: podLogCodes,
  breakLog: breakLogCodes,
  breakLogCoverage,
  linkedSource: linkedSourceCodes,
  listedOnly: listedOnlyCodes,
} as const;

const unknownProblem = "Something went wrong. Try again, and check the Versus server log if it continues.";

/** The sentence for a code, or `fallback` for a code the map does not hold. Only own keys count, so "constructor" is not a known code. */
export function sentenceFor(topic: keyof typeof codeText, code: string | null | undefined, fallback: string = unknownProblem): string {
  const map: Record<string, string> = codeText[topic];
  return code && Object.hasOwn(map, code) ? map[code] : fallback;
}

/** Names that are not written as an ordinary word. */
const properNames: Record<string, string> = {
  ai: "AI", api: "API", k8s: "Kubernetes", gitops: "GitOps", helm: "Helm", cpu: "CPU", http: "HTTP", id: "ID", ids: "IDs", ip: "IP", ips: "IPs", url: "URL", p95: "P95", p99: "P99", dns: "DNS",
  otel: "OpenTelemetry", "otel-collector": "OpenTelemetry Collector", signoz: "SigNoz", opentelemetry: "OpenTelemetry", graylog: "Graylog", cloudwatch: "CloudWatch", argocd: "Argo CD", flux: "Flux",
};

/** A code as a label: "pending_review" is "Pending review" and "cpu_usage" is "CPU usage". For a value that has no better name. */
export function readableLabel(code: string): string {
  const words = code.replace(/[_:]+|(?<=[a-z])\.(?=[a-z])/g, " ").trim().split(/\s+/).filter(Boolean)
    .map((word) => Object.hasOwn(properNames, word.toLowerCase()) ? properNames[word.toLowerCase()] : word);
  return capitalized(words.join(" "));
}

/** The kind of problem the AI names, in its own word: "dependency" is "Dependency" and "third_party" is "Third party". */
export function categoryLabel(category: string): string {
  if (isBareCode(category)) return readableLabel(category);
  const text = category.replace(/_+/g, " ").trim();
  return text.charAt(0).toUpperCase() + text.slice(1);
}

/** Whether an AI analysis finished: "ok" and "error" in words. */
export function analysisStatusLabel(status: string): string {
  return status === "ok" ? "Done" : status === "error" ? "Failed" : readableLabel(status);
}

/** A lone lower-case token such as "join_truncated", "logs.streams" or "timeout": a code, not a message. */
export function isBareCode(text: string): boolean {
  return /^[a-z][a-z0-9]*(?:[_.:-][a-z0-9]+)*$/.test(text);
}

function capitalized(text: string): string {
  // A first word that is a key, a path or a URL is copied as it is.
  return /^[a-z][a-z']*(?=[\s,;:.!?]\s|\s|$|[,.;:]$)/.test(text) ? text[0].toUpperCase() + text.slice(1) : text;
}

const checkValues = requestCodes.invalid_request;
const setUpStorage = "Set up storage for Versus to use this.";
const turnOnAgent = "Turn on the agent to use this.";
const reloadTools = "The tool settings could not be read. Reload the page.";

/** Short phrases the server answers with that do not say what to do. */
const serverPhrases: Record<string, string> = {
  "invalid json": checkValues,
  "invalid settings body": checkValues,
  "invalid multipart form": checkValues,
  "invalid input": checkValues,
  "empty body": checkValues,
  "name is required": "Enter a name.",
  "name too long": "Choose a shorter name.",
  "service already exists": "A service with this name already exists. Choose another name.",
  "target service already exists": "A service with this name already exists. Choose another name.",
  "unknown target service; create it first": "Create this service first, then try again.",
  "service has override rules that target it; remove them first": "Remove the rules that send logs to this service, then delete it.",
  "only manually-created services can be renamed": "Versus found this service itself. You can rename only services you added.",
  "only manually-created services can be deleted": "Versus found this service itself. You can delete only services you added.",
  "incident not found": "This incident no longer exists.",
  "runbook not found": "This runbook no longer exists.",
  "unknown team_id": "This team no longer exists. Choose another one.",
  "storage not configured": setUpStorage,
  "incident storage not configured": setUpStorage,
  "teams store not configured": setUpStorage,
  "runbooks unavailable: no storage backend configured": setUpStorage,
  "search not supported by the configured storage backend": "Use Postgres storage to search incidents.",
  "shadow log not enabled": turnOnAgent,
  "detect log not enabled": turnOnAgent,
  "service overrides not enabled": turnOnAgent,
  "analyze agent not enabled": "Turn on AI analysis to use this.",
  "chat not enabled": "Turn on chat to use this.",
  "on-call is not enabled": "Turn on on-call to use this.",
  "tool settings unavailable": reloadTools,
  "toolset settings unavailable": reloadTools,
  "service health unavailable": "Service health could not be read. Try again in a moment.",
  "service health settings unavailable": "Service health settings could not be read. Try again in a moment.",
  "session has an active run": "The agent is still answering. Wait for it to finish, or stop it.",
  "no active run": "The agent has already finished.",
  "invalid request origin": "This request came from another site. Open Versus and try again.",
  "invalid resource attachment": "This resource could not be attached. Choose it again.",
  "resource attachment does not match a readable kubernetes resource": "This resource could not be attached. Choose it again.",
  "resource uid is required for related changes": "This resource could not be attached. Choose it again.",
  "kubernetes cluster is not available to this organization": "Choose a cluster you can open.",
  "kubernetes cluster is unavailable": "The cluster did not respond. Try again in a moment.",
  "kubernetes resource discovery unavailable": "The cluster did not list its resource types. Try again in a moment.",
  "no enabled channel resolved for this report": "Turn on an alert channel for this report.",
  "no enabled channel resolved": "Turn on an alert channel for this report.",
  "report feature disabled": "Turn on reports first.",
  "feature disabled": "Turn on reports first.",
  "report renderer not available": "The report could not be drawn. Check the Versus server log.",
  "no renderer configured": "The report could not be drawn. Check the Versus server log.",
  "rate limited": requestCodes.rate_limited,
  "ack link expired": "This link has expired. Open the incident in Versus instead.",
  "invalid ack link": "This link is not valid. Open the incident in Versus instead.",
};

/** The phrase without a package name before it or a period after it: "report: rate limited" is "rate limited". */
function serverPhrase(words: string): string | undefined {
  const phrase = words.toLowerCase().replace(/\.$/, "");
  for (const key of [phrase, phrase.replace(/^[a-z]+: /, "")]) if (Object.hasOwn(serverPhrases, key)) return serverPhrases[key];
  return undefined;
}

const slowAnswer = /context deadline exceeded|i\/o timeout|Client\.Timeout|net\/http: (?:TLS handshake|request canceled)/;
const noConnection = /\bdial (?:tcp|udp|unix)\b|connection (?:refused|reset by peer)|no such host|no route to host|network is unreachable/;

/**
 * Text the server sent, ready to show. A code becomes its sentence, a raw
 * network error becomes what it means, and a sentence is kept with a capital
 * first letter. With nothing usable the caller's `fallback` is shown.
 */
export function serverText(text: unknown, fallback: string = unknownProblem): string {
  if (typeof text !== "string" || !text.trim()) return fallback;
  const words = text.trim();
  if (isBareCode(words)) return sentenceFor("request", words, fallback);
  // A known code written with spaces, such as "invalid arguments", says no more than the code.
  const spaced = words.toLowerCase().replace(/ /g, "_");
  if (Object.hasOwn(requestCodes, spaced)) return requestCodes[spaced];
  const phrase = serverPhrase(words);
  if (phrase) return phrase;
  if (slowAnswer.test(words)) return requestCodes.timeout;
  if (noConnection.test(words)) return "Could not connect. Check the address and the network, then try again.";
  return capitalized(words);
}

/** Signs of an error written for a developer: a package prefix, a parser or database fault, a setting key, a field name, a bare status, an options list. */
const developerWords = [
  /^(?:kubernetes|report|storage|agent|teams|json|strconv|sql|pq|pgx|postgres|redis|yaml|tls|x509|eino|openai|config|intake|crypto|runbooks?|incidents?|net\/http|http2?)(?:\.[A-Za-z]+)?: /i,
  /\b(?:cannot unmarshal|invalid character|unexpected end of JSON|unexpected EOF|SQLSTATE|no such file or directory|nil pointer|panic:|parsing "|runtime error)|^EOF$/,
  /\b[A-Za-z][A-Za-z0-9]*(?:_[A-Za-z0-9]+)+\b/,
  /\b(?:connectors|agent|logs|metrics|storage|alert|oncall|gateway|proxy|incidents|ai|auth)\.(?!(?:yaml|yml|json|md|io|com)\b)[a-z][a-z_]+/,
  /\b(?:HTTP|status(?: code)?:?) [1-5]\d\d\b/i,
  /\((?:want|expected) /,
];

function forDevelopers(text: string): boolean {
  // A quoted name is the user's own.
  const own = text.replace(/"[^"]*"|'[^']*'|`[^`]*`/g, "");
  return developerWords.some((sign) => sign.test(own)) || developerWords[1].test(text);
}

/**
 * Why a request or a run failed, ready to show: like `serverText`, and an
 * error written for a developer becomes `fallback`. Not for text that quotes
 * a log line or an event, whose words are the user's own.
 */
export function serverError(text: unknown, fallback: string = unknownProblem): string {
  const words = serverText(text, fallback);
  return words !== fallback && forDevelopers(words) ? fallback : words;
}

/** What to do about a Kubernetes connector fault, for the actions the server words with setting keys. */
const connectorActions: Record<string, string> = {
  connector_configuration_invalid: "Check the cluster's address and sign-in settings in connectors.yaml, then restart Versus.",
  connector_endpoint_refused: "Allow this address in the cluster's network settings in connectors.yaml, then restart Versus.",
  credential_unavailable: "Set how Versus signs in to the cluster in connectors.yaml, then restart Versus.",
  request_timeout: "Check the network between Versus and the cluster's API server.",
  tls_verification_failed: "Check the cluster's certificate settings in connectors.yaml.",
  dns_resolution_failed: "Check the cluster's address in connectors.yaml, and that Versus can look up its name.",
};

/** The server's advice for a failed Kubernetes read, with no setting key in it. Empty when it sent none. */
export function connectorAction(code: string | undefined, action: unknown): string {
  if (typeof action !== "string" || !action.trim()) return "";
  const own = code && Object.hasOwn(connectorActions, code) ? connectorActions[code] : "Check the cluster's settings in connectors.yaml, then restart Versus.";
  return serverError(action, own);
}

const statusSentences: Record<number, string> = {
  400: requestCodes.invalid_request,
  401: "You are signed out. Sign in again.",
  402: "This needs a Versus Enterprise license.",
  403: requestCodes.permission_required,
  404: requestCodes.not_found,
  408: requestCodes.timeout,
  409: "This changed since you opened it. Reload, then try again.",
  413: "This is too large to send. Make it smaller, then try again.",
  429: requestCodes.rate_limited,
  502: "Versus is not available right now. Try again in a moment.",
  503: "Versus is not available right now. Try again in a moment.",
  504: requestCodes.timeout,
};

/** What a failed request means when the server gave no reason of its own. */
export function statusSentence(status: number): string {
  return statusSentences[status] ?? "Versus could not finish this. Try again, and check the server log if it continues.";
}

/** The server's own sentence when its answer names a code; `own` for an older server, whose text says less. */
export function codedSentence(error: unknown, own: string): string {
  const body = error instanceof Error && "body" in error ? error.body : undefined;
  return body && typeof body === "object" && "code" in body && typeof body.code === "string" ? errorSentence(error, own) : own;
}

/** What went wrong, ready to show: a browser that could not reach Versus, or the error's own message through `serverError`. */
export function errorSentence(error: unknown, fallback: string = unknownProblem): string {
  if (!(error instanceof Error)) return typeof error === "string" ? serverError(error, fallback) : fallback;
  if (error instanceof TypeError || /failed to fetch|load failed|networkerror/i.test(error.message)) {
    return /fetch|load|network/i.test(error.message) ? "Could not reach Versus. Check your connection, then try again." : fallback;
  }
  return serverError(error.message, fallback);
}
