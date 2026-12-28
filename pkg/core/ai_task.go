package core

import (
	"context"
	"time"
)

// AITaskKind identifies what an AIAgent is being asked to do.
//
// The dispatcher uses the kind to pick the right agent, cache, and
// rate limiter. New kinds are added by extending this enum and the
// router's wiring.
type AITaskKind string

const (
	// AITaskDetect is a cheap, tool-free, single-call classification of
	// an unknown or spiking log pattern. The output is an AIFinding
	// emitted as an incident through services.CreateIncidentFromFinding.
	AITaskDetect AITaskKind = "detect"

	// AITaskAnalyze is an operator-triggered, tool-using investigation
	// of a single incident. The output is an AIFinding persisted to the
	// analyses storage blob. Analyze NEVER fans out to notification
	// channels.
	AITaskAnalyze AITaskKind = "analyze"

	// AITaskChat is an operator-triggered conversational DevOps/SRE turn.
	// Its markdown result is persisted in a chat session and is never cached.
	AITaskChat AITaskKind = "chat"
)

// AITask is the input to an AIAgent.Run call. Each concrete task type
// carries the inputs needed by its kind and exposes a CacheKey() the
// router uses for memoisation. An empty CacheKey disables caching for
// that call.
type AITask interface {
	Kind() AITaskKind
	CacheKey() string
}

// DetectTask wraps an AgentResult for detect-mode classification.
type DetectTask struct {
	Result AgentResult

	// Explanation and Evidence are what the detector itself measured, already
	// redacted: its own sentence and the values behind it. The model is shown
	// them as data. Both empty leaves the prompt as it is without them.
	Explanation string
	Evidence    []EvidenceItem
	// Measured says the detection states what was measured, so its template is
	// a sentence with names from the monitored system: the model is shown it
	// quoted, as data.
	Measured bool
	// Service names the service of a detection that has no sample signals to
	// take it from.
	Service string
}

// Kind implements AITask.
func (DetectTask) Kind() AITaskKind { return AITaskDetect }

// CacheKey implements AITask. Detect memoisation is keyed by pattern
// id; an empty pattern id (unknown pattern not yet stored) disables
// caching for that call.
func (t DetectTask) CacheKey() string { return t.Result.PatternID }

// AnalyzeTask wraps an on-demand analysis request. The snapshot
// carries the incident payload the agent inspects; richer context
// (related logs, pattern history) is fetched via the agent's
// read-only tools at run time, not pre-loaded here.
type AnalyzeTask struct {
	Snapshot AnalyzeIncidentSnapshot
}

// Kind implements AITask.
func (AnalyzeTask) Kind() AITaskKind { return AITaskAnalyze }

// CacheKey implements AITask. Empty disables caching — operators
// expect a fresh tool walk on every analyze request.
func (t AnalyzeTask) CacheKey() string { return "" }

// ChatTimeRange is an absolute half-open interval attached to a chat turn.
// Natural-language date arithmetic is resolved before the model is called.
type ChatTimeRange struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
}

// ChatIncidentContext is the bounded, redacted incident context that may be
// attached to a turn. Raw incident payloads are deliberately absent.
type ChatIncidentContext struct {
	ID       string    `json:"id"`
	Title    string    `json:"title,omitempty"`
	Service  string    `json:"service,omitempty"`
	Severity string    `json:"severity,omitempty"`
	Status   string    `json:"status,omitempty"`
	Created  time.Time `json:"created,omitempty"`
}

type ChatResourceRef struct {
	Provider       string             `json:"provider"`
	Cluster        string             `json:"cluster"`
	ResourceID     string             `json:"resource_id"`
	Namespace      string             `json:"namespace,omitempty"`
	Name           string             `json:"name"`
	UID            string             `json:"uid,omitempty"`
	IncludeChanges bool               `json:"include_changes,omitempty"`
	Break          *ChatResourceBreak `json:"break,omitempty"`
}

type ChatResourceChange struct {
	Kind        string                    `json:"kind"`
	Namespace   string                    `json:"namespace,omitempty"`
	Name        string                    `json:"name"`
	Type        string                    `json:"type"`
	At          time.Time                 `json:"at"`
	Relation    string                    `json:"relation"`
	LeadSeconds int64                     `json:"lead_seconds"`
	Fields      []ChatResourceChangeField `json:"fields,omitempty"`
}

type ChatResourceChangeField struct {
	Path string `json:"path"`
	From string `json:"from"`
	To   string `json:"to"`
}
type ChatResourceTermination struct {
	Reason   string    `json:"reason"`
	ExitCode int32     `json:"exit_code"`
	Signal   string    `json:"signal,omitempty"`
	ExitHint string    `json:"exit_hint,omitempty"`
	Count    int       `json:"count"`
	Restarts int       `json:"restarts,omitempty"`
	Init     bool      `json:"init,omitempty"`
	Last     time.Time `json:"last"`
}
type ChatResourceWaiting struct {
	Reason string `json:"reason"`
	Count  int    `json:"count"`
	Init   bool   `json:"init,omitempty"`
}
type ChatResourceReasonCount struct {
	Reason string `json:"reason"`
	Count  int    `json:"count"`
}
type ChatResourceConditionReason struct {
	Type   string `json:"type"`
	Reason string `json:"reason"`
}
type ChatResourceEvidence struct {
	Terminations   []ChatResourceTermination     `json:"terminations,omitempty"`
	Waiting        []ChatResourceWaiting         `json:"waiting,omitempty"`
	PodReasons     []ChatResourceReasonCount     `json:"pod_reasons,omitempty"`
	Nodes          []ChatResourceReasonCount     `json:"nodes,omitempty"`
	Conditions     []ChatResourceConditionReason `json:"conditions,omitempty"`
	WarningReasons []ChatResourceReasonCount     `json:"warning_reasons,omitempty"`
	Warnings       int                           `json:"warning_events"`
	Restarts       int                           `json:"restarts,omitempty"`
	Partial        bool                          `json:"partial,omitempty"`
	From           time.Time                     `json:"from"`
	To             time.Time                     `json:"to"`
}
type ChatResourceBreak struct {
	BrokeAtSource string                `json:"broke_at_source,omitempty"`
	Rule          string                `json:"rule"`
	Severity      string                `json:"severity"`
	BrokeAt       *time.Time            `json:"broke_at,omitempty"`
	Count         int                   `json:"count"`
	Of            int                   `json:"of,omitempty"`
	Changes       []ChatResourceChange  `json:"changes"`
	MoreChanges   int                   `json:"more_changes,omitempty"`
	Evidence      *ChatResourceEvidence `json:"evidence,omitempty"`
	History       string                `json:"history"`
	Rebuilt       []string              `json:"rebuilt,omitempty"`
	Untracked     []string              `json:"untracked,omitempty"`
	Partial       bool                  `json:"partial,omitempty"`
}

// ChatAttachment grounds a turn without restricting the conversation to that
// context. Each field is optional and validated by the chat service.
type ChatAttachment struct {
	Incident *ChatIncidentContext `json:"incident,omitempty"`
	Service  string               `json:"service,omitempty"`
	Time     *ChatTimeRange       `json:"time_range,omitempty"`
	Resource *ChatResourceRef     `json:"resource,omitempty"`
}

// ChatTask is one user turn in a durable chat session.
type ChatTask struct {
	SessionID  string          `json:"session_id"`
	Message    string          `json:"message"`
	Attachment *ChatAttachment `json:"attachment,omitempty"`
}

// Kind implements AITask.
func (ChatTask) Kind() AITaskKind { return AITaskChat }

// CacheKey implements AITask. Conversational turns are never replayable.
func (ChatTask) CacheKey() string { return "" }

// ChatCitation identifies evidence used by a conversational answer.
type ChatCitation struct {
	Tool    string `json:"tool"`
	Label   string `json:"label,omitempty"`
	Locator string `json:"locator,omitempty"`
}

// ChatTurnResult is the markdown-native result of one chat turn. It is
// intentionally separate from AICallResult so chat is never coerced into an
// incident finding.
type ChatTurnResult struct {
	Markdown   string          `json:"markdown"`
	Citations  []ChatCitation  `json:"citations,omitempty"`
	ToolCalls  []ToolCallTrace `json:"tool_calls,omitempty"`
	DurationMs int64           `json:"duration_ms,omitempty"`
	Model      string          `json:"model,omitempty"`
}

// AIAgent is one concrete model + prompt + (optional) tool wiring,
// dedicated to a single AITaskKind. Implementations live under
// pkg/agent/ai (e.g. detect, analyze).
//
// Run is expected to be self-contained: it owns the model call, but
// the router handles cache / rate-limit / persistence around it.
type AIAgent interface {
	Name() string
	Kind() AITaskKind
	Run(ctx context.Context, task AITask) (*AICallResult, error)
}

// ChatTurnAgent is the narrow execution contract implemented by the ADK chat
// agent. Its streaming, markdown-native result does not fit AIAgent.Run.
type ChatTurnAgent interface {
	Name() string
	Kind() AITaskKind
	RunChatTurn(ctx context.Context, task ChatTask) (*ChatTurnResult, error)
}
