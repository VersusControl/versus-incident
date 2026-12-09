package fakeaws

import (
	"net/http"
	"sort"
	"strings"
	"time"
)

// The state the activity rules judge and the change events that say who
// changed it: trails logging or stopped, Config recorders recording or
// stopped, a KMS key pending deletion that a volume uses, and events a
// test adds to the feed (AddEvent), failed attempts included.
//
// The world's trail logs and its one recorder records, unless a test stops
// them. The estate: the organization trail refuses its status to members
// (TrailNotFoundException), as AWS does; the workloads audit trail logs
// (it was stopped and started again last week, when a test adds those
// events); the data account's writes trail is stopped; the hub's recorder
// records and the data account's is stopped; the data account holds a
// customer key pending deletion that one of its detached volumes uses.

func init() {
	worldHandlers["cloudtrail:GetTrailStatus"] = (*Server).worldTrailStatus
	worldHandlers["config:DescribeConfigurationRecorderStatus"] = (*Server).worldRecorderStatus
	worldHandlers["iam:GetUserPolicy"] = (*Server).worldInlinePolicy
	worldHandlers["iam:GetRolePolicy"] = (*Server).worldInlinePolicy
	sizingHandlers["kms:DescribeKey"] = (*Server).sizingDescribeKey
	registerEstate(map[string]estateHandler{
		"cloudtrail:LookupEvents":                    (*Server).estateLookupEvents,
		"cloudtrail:GetTrailStatus":                  (*Server).estateTrailStatus,
		"config:DescribeConfigurationRecorderStatus": (*Server).estateRecorderStatus,
	})
}

// activityState is what a test switched.
type activityState struct {
	trailStopped bool
	// trailDenied refuses the trail's status.
	trailDenied     bool
	recorderStopped bool
	// volumesEndless answers every encrypted volume page with a further
	// page to read, as a Region with more volumes than a reader pages.
	volumesEndless bool
	events         []Event
	// inline are the inline policy documents by "<user or role>/<policy>";
	// inlineDenied refuses every inline policy read.
	inline       map[string]string
	inlineDenied bool
}

// Event is one change-feed event a test adds: from Principal (an ARN; a
// role ARN is served as an assumed-role session of it), with UserAgent,
// the event's request parameters and, for a failed attempt, its error
// code. Account and Region limit it to one account and Region when set.
type Event struct {
	Account, Region   string
	Name, Source      string
	At                time.Time
	Principal         string
	UserAgent         string
	RequestParameters map[string]any
	ErrorCode         string
	Resources         []string
}

// AddEvent makes CloudTrail serve one more event from now on.
func (s *Server) AddEvent(event Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.activity.events = append(s.activity.events, event)
}

// SetInlinePolicy serves document as the inline policy policy of the user
// or role named principal.
func (s *Server) SetInlinePolicy(principal, policy, document string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.activity.inline == nil {
		s.activity.inline = map[string]string{}
	}
	s.activity.inline[principal+"/"+policy] = document
}

// SetInlinePolicyDenied refuses (or allows again) every inline policy read.
func (s *Server) SetInlinePolicyDenied(denied bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.activity.inlineDenied = denied
}

func (s *Server) worldInlinePolicy(writer http.ResponseWriter, request awsRequest, _ world) {
	s.mu.Lock()
	denied := s.activity.inlineDenied
	principal := request.params.Get("UserName") + request.params.Get("RoleName")
	policy := request.params.Get("PolicyName")
	document, ok := s.activity.inline[principal+"/"+policy]
	s.mu.Unlock()
	action := request.params.Get("Action")
	switch {
	case denied:
		iamError(writer, http.StatusForbidden, "AccessDenied")
	case !ok:
		iamError(writer, http.StatusNotFound, "NoSuchEntity")
	case action == "GetUserPolicy":
		writeQuery(writer, action, xmlText("UserName", principal)+xmlText("PolicyName", policy)+xmlText("PolicyDocument", policyEncode(document)))
	default:
		writeQuery(writer, action, xmlText("RoleName", principal)+xmlText("PolicyName", policy)+xmlText("PolicyDocument", policyEncode(document)))
	}
}

// SetTrailStopped stops (or starts again) the world's trail.
func (s *Server) SetTrailStopped(stopped bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.activity.trailStopped = stopped
}

// SetTrailStatusDenied refuses (or answers again) the world trail's status.
func (s *Server) SetTrailStatusDenied(denied bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.activity.trailDenied = denied
}

// SetRecorderStopped stops (or starts again) the world's Config recorder.
func (s *Server) SetRecorderStopped(stopped bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.activity.recorderStopped = stopped
}

// SetVolumesEndless makes every volume page say more follow (or stops).
func (s *Server) SetVolumesEndless(endless bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.activity.volumesEndless = endless
}

func (s *Server) activityNow() activityState {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.activity
	state.events = append([]Event(nil), s.activity.events...)
	return state
}

// addedEvents are the events tests added that the account and Region see,
// as the trail serves them.
func (s *Server) addedEvents(account, region string) []trailEvent {
	var out []trailEvent
	for index, event := range s.activityNow().events {
		if (event.Account != "" && event.Account != account) || (event.Region != "" && event.Region != region) {
			continue
		}
		identity := map[string]any{"type": "IAMUser", "arn": event.Principal}
		if strings.Contains(event.Principal, ":role/") {
			parts := strings.SplitN(event.Principal, ":", 6)
			role := strings.TrimPrefix(parts[5], "role/")
			identity = assumedRole(parts[4], role, "session-"+itoa(index))
		}
		document := map[string]any{"userIdentity": identity, "userAgent": event.UserAgent, "requestParameters": event.RequestParameters,
			"awsRegion": region}
		if event.ErrorCode != "" {
			document["errorCode"] = event.ErrorCode
		}
		out = append(out, trailEvent{id: "added-" + itoa(index) + "-" + strings.ToLower(event.Name), exactID: true, name: event.Name, source: event.Source,
			at: event.At.UTC().Truncate(time.Second), resources: event.Resources, document: document})
	}
	sort.Slice(out, func(left, right int) bool { return out[left].at.After(out[right].at) })
	return out
}

func (s *Server) worldTrailStatus(writer http.ResponseWriter, request awsRequest, _ world) {
	state := s.activityNow()
	if state.trailDenied {
		writeErrorFor(writer, request, http.StatusBadRequest, "AccessDeniedException", "User is not authorized to perform: cloudtrail:GetTrailStatus")
		return
	}
	writeJSONBody(writer, mustJSON(map[string]any{"IsLogging": !state.trailStopped}))
}

func (s *Server) worldRecorderStatus(writer http.ResponseWriter, _ awsRequest, w world) {
	writeJSONBody(writer, mustJSON(map[string]any{"ConfigurationRecordersStatus": []any{map[string]any{
		"name": "default", "arn": "arn:aws:config:" + w.region + ":" + w.account + ":configuration-recorder/default/0a1b2c3d",
		"recording": !s.activityNow().recorderStopped, "lastStatus": "SUCCESS"}}}))
}

func (s *Server) sizingDescribeKey(writer http.ResponseWriter, request awsRequest, w world) {
	id := jsonString(jsonBody(request), "KeyId")
	writeJSONBody(writer, mustJSON(map[string]any{"KeyMetadata": map[string]any{"AWSAccountId": w.account, "KeyId": id,
		"Arn": w.arn("kms", "key/"+id), "KeyManager": "CUSTOMER", "KeyState": "Enabled", "Enabled": true}}))
}

// EstatePendingKeyID is the data account's customer key pending deletion,
// EstatePendingKeyVolume the detached volume it encrypts and
// EstatePendingKeyAttached an attached one.
const (
	EstatePendingKeyID       = "0f0f0f0f-2222-4333-8444-555555555555"
	EstatePendingKeyVolume   = "vol-0dat0pendingkey01"
	EstatePendingKeyAttached = "vol-1dat0pendingkey02"
)

// estateLookupEvents serves the events tests added for the estate
// account; the estate has no history of its own.
func (s *Server) estateLookupEvents(writer http.ResponseWriter, call estateCall) {
	s.serveLookupEvents(writer, call.request, s.worldFor(call.request), estatePeopleTrail(call))
}

func (s *Server) estateTrailStatus(writer http.ResponseWriter, call estateCall) {
	name := jsonString(jsonBody(call.request), "Name")
	switch {
	case name == EstateOrgTrailARN:
		// A member may not read the status of the organization trail.
		estateError(writer, call, http.StatusBadRequest, "TrailNotFoundException", "Unknown trail for this account.")
	case strings.HasSuffix(name, "/"+EstateWritesTrail):
		writeJSONBody(writer, mustJSON(map[string]any{"IsLogging": false}))
	default:
		writeJSONBody(writer, mustJSON(map[string]any{"IsLogging": true}))
	}
}

func (s *Server) estateRecorderStatus(writer http.ResponseWriter, call estateCall) {
	recorders := []any{}
	if call.home() && (call.account == EstateHub || call.account == EstateData) {
		recorders = append(recorders, map[string]any{"name": "default",
			"arn":       call.arn("config", "configuration-recorder/default/0e0e0e0e"),
			"recording": call.account == EstateHub, "lastStatus": "SUCCESS"})
	}
	writeJSONBody(writer, mustJSON(map[string]any{"ConfigurationRecordersStatus": recorders}))
}
