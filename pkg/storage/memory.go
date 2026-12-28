package storage

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/VersusControl/versus-incident/pkg/tenancy"
	"github.com/google/uuid"
)

// memoryProvider is an in-memory backend used by tests. It is concurrency-safe
// and never returns transport errors. Not exposed as a config option.
type memoryProvider struct {
	*memoryTables
	evidenceMu        sync.Mutex
	localEvidence     *localEvidence
	mu                sync.RWMutex
	blobs             map[string][]byte
	blobNames         []string
	blobAt            map[string]time.Time // per-blob updated_at, for Lifecycle purge
	incidents         []*IncidentRecord
	deliveries        localDeliveries
	analyses          []*AnalysisRecord
	episodes          map[string]*memoryDetectionEpisode
	activeEpisodes    map[string]string
	maxClosedEpisodes int
	// inventories holds each cluster's Kubernetes inventory. It is guarded
	// by mu, the lock the inventory lease blob is written under.
	inventories map[KubernetesInventoryScope]*kubernetesInventoryImage
	// breakLogs holds each cluster's Kubernetes break logs. It is guarded by
	// mu, the lock the capture lease blob is written under.
	breakLogs map[KubernetesBreakLogScope]*kubernetesBreakLogImage
	// kubernetesPruneClock is the time a removed-cluster prune judges
	// against; nil means the wall clock.
	kubernetesPruneClock func() time.Time
}

type memoryDetectionEpisode struct {
	Identity                DetectionIdentity
	Fingerprint             string
	EpisodeID               string
	IncidentID              string
	OccurrenceCount         int64
	FirstSeen               time.Time
	LastSeen                time.Time
	HighestObservedSeverity string
	HighestHandledSeverity  string
	HighestNotifiedSeverity string
	ClosedAt                *time.Time
	PendingKind             DetectionNotificationKind
	PendingSeverity         string
	PendingToken            string
	PendingOwner            string
	PendingExpiresAt        time.Time
	LastCompletedToken      string
	LastNotificationOutcome string
	// HandledNotifications counts the notifications that came to an end.
	HandledNotifications int64 `json:",omitempty"`
}

// NewMemory returns a Provider that keeps all state in memory. Intended
// for tests; never select via the config factory.
func NewMemory() Provider {
	return &memoryProvider{
		memoryTables:      newMemoryTables(),
		blobs:             make(map[string][]byte),
		deliveries:        newLocalDeliveries(),
		blobAt:            make(map[string]time.Time),
		episodes:          make(map[string]*memoryDetectionEpisode),
		activeEpisodes:    make(map[string]string),
		maxClosedEpisodes: MaxClosedDetectionEpisodesDefault,
	}
}

// NewMemoryWithKubernetesPruneClock returns a memory Provider whose
// removed-cluster prune judges how long a cluster has been idle against
// clock instead of the wall clock, so a test can make stored state old
// without waiting.
func NewMemoryWithKubernetesPruneClock(clock func() time.Time) Provider {
	provider := NewMemory().(*memoryProvider)
	provider.kubernetesPruneClock = clock
	return provider
}

func (m *memoryProvider) RecordDetectionOccurrence(occurrence DetectionOccurrence) (DetectionEpisodeDecision, error) {
	return m.RecordDetectionOccurrenceContext(context.Background(), occurrence)
}

// RecordDetectionOccurrenceContext implements DetectionEpisodeContextStore.
// The episode lock is held only for in-memory work; a context that ends
// while the call waits for it is seen once the lock is taken, before
// anything changes.
func (m *memoryProvider) RecordDetectionOccurrenceContext(ctx context.Context, occurrence DetectionOccurrence) (DetectionEpisodeDecision, error) {
	if err := ctx.Err(); err != nil {
		return DetectionEpisodeDecision{}, err
	}
	fingerprint, err := DetectionIdentityFingerprint(occurrence.Identity)
	if err != nil || occurrence.Frequency <= 0 {
		return DetectionEpisodeDecision{}, ErrInvalidDetectionOccurrence
	}
	now := occurrence.ReceivedAt.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	quietPeriod := occurrence.QuietPeriod
	if quietPeriod <= 0 {
		quietPeriod = DefaultDetectionEpisodeQuietPeriod
	}
	lease := occurrence.ClaimLease
	if lease <= 0 {
		lease = DefaultDetectionNotificationLease
	}
	severity := canonicalDetectionSeverity(occurrence.Severity)

	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return DetectionEpisodeDecision{}, err
	}
	// The guard runs under the lock every episode write takes and before
	// anything changes, so its refusal leaves the episodes as they were.
	if occurrence.Guard != nil {
		if err := occurrence.Guard(ctx, nil); err != nil {
			return DetectionEpisodeDecision{}, fmt.Errorf("%w: %w", ErrDetectionClaimFenced, err)
		}
	}
	defer m.pruneClosedDetectionEpisodesLocked()

	episode := m.activeDetectionEpisode(fingerprint, normalizeDetectionIdentity(occurrence.Identity))
	if occurrence.ExistingOnly && episode == nil {
		return DetectionEpisodeDecision{}, ErrNotFound
	}
	reopened := episode != nil
	if !reopened {
		for _, previous := range m.episodes {
			if previous.Fingerprint == fingerprint {
				reopened = true
				break
			}
		}
	}
	if episode != nil {
		if exists, resolved := m.incidentStateLocked(episode.IncidentID); exists && resolved {
			closed := now
			episode.ClosedAt = &closed
			delete(m.activeEpisodes, episode.Fingerprint)
			episode = nil
			reopened = true
		}
	}
	if episode != nil && episode.PendingToken == "" && detectionNotificationDelivered(episode.LastNotificationOutcome) && !m.incidentExistsLocked(episode.IncidentID) {
		closed := now
		episode.ClosedAt = &closed
		delete(m.activeEpisodes, fingerprint)
		episode = nil
		reopened = true
	}
	if episode != nil && (episode.ClosedAt != nil || !now.Before(episode.LastSeen.Add(quietPeriod))) {
		closed := now
		episode.ClosedAt = &closed
		delete(m.activeEpisodes, fingerprint)
		episode = nil
	}
	if episode == nil {
		if occurrence.ExistingOnly {
			return DetectionEpisodeDecision{}, ErrNotFound
		}
		episode = &memoryDetectionEpisode{
			Identity:                normalizeDetectionIdentity(occurrence.Identity),
			Fingerprint:             fingerprint,
			EpisodeID:               uuid.NewString(),
			IncidentID:              uuid.NewString(),
			OccurrenceCount:         occurrence.Frequency,
			FirstSeen:               now,
			LastSeen:                now,
			HighestObservedSeverity: severity,
		}
		m.episodes[episode.EpisodeID] = episode
		m.activeEpisodes[fingerprint] = episode.EpisodeID
		decision := m.claimDetectionNotification(episode, occurrence, now, lease, DetectionNotificationInitial)
		if reopened {
			decision.Action = DetectionEpisodeReopened
		} else {
			decision.Action = DetectionEpisodeOpened
		}
		decision.OccurrenceDelta = occurrence.Frequency
		return decision, nil
	}

	episode.OccurrenceCount += occurrence.Frequency
	episode.LastSeen = now
	if detectionSeverityHigher(severity, episode.HighestObservedSeverity) {
		episode.HighestObservedSeverity = severity
	}
	if occurrence.ExistingOnly {
		m.updateIncidentFromEpisodeLocked(episode)
		decision := m.detectionEpisodeDecision(episode)
		decision.Action = DetectionEpisodeCoalesced
		decision.OccurrenceDelta = occurrence.Frequency
		return decision, nil
	}
	action := DetectionEpisodeCoalesced
	claimKind := DetectionNotificationKind("")
	if episode.PendingToken != "" && !now.Before(episode.PendingExpiresAt) {
		claimKind = episode.PendingKind
		if claimKind == DetectionNotificationEscalation {
			action = DetectionEpisodeEscalated
		}
		episode.PendingToken = ""
		episode.PendingOwner = ""
		episode.PendingExpiresAt = time.Time{}
	} else if episode.PendingToken == "" {
		switch {
		case episode.HighestHandledSeverity == "":
			claimKind = DetectionNotificationInitial
		case detectionSeverityHigher(episode.HighestObservedSeverity, episode.HighestHandledSeverity):
			claimKind = DetectionNotificationEscalation
			action = DetectionEpisodeEscalated
		}
	}

	decision := m.detectionEpisodeDecision(episode)
	decision.Action = action
	decision.OccurrenceDelta = occurrence.Frequency
	if claimKind != "" {
		decision = m.claimDetectionNotification(episode, occurrence, now, lease, claimKind)
		decision.Action = action
		decision.OccurrenceDelta = occurrence.Frequency
	}
	return decision, nil
}

// ListOpenDetectionEpisodes implements OpenDetectionEpisodeReader.
func (m *memoryProvider) ListOpenDetectionEpisodes(ctx context.Context, query OpenDetectionEpisodeQuery) ([]OpenDetectionEpisode, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := validateOpenDetectionEpisodeQuery(query); err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.openDetectionEpisodesLocked(query), nil
}

// openDetectionEpisodesLocked filters and orders the open episodes the way
// the Postgres read does. The caller holds the lock guarding the episodes.
func (m *memoryProvider) openDetectionEpisodesLocked(query OpenDetectionEpisodeQuery) []OpenDetectionEpisode {
	orgs := map[string]bool{}
	for _, org := range query.Orgs {
		orgs[NormalizeOrgID(org)] = true
	}
	if len(orgs) == 0 {
		orgs[DefaultOrgID] = true
	}
	agentKinds, signalKinds := normalizedKinds(query.AgentKinds), normalizedKinds(query.SignalKinds)
	excluded := normalizedKinds(query.ExcludeSourcePrefixes)
	var episodes []OpenDetectionEpisode
	for _, episode := range m.episodes {
		if episode.ClosedAt != nil {
			continue
		}
		identity := normalizeDetectionIdentity(episode.Identity)
		org := NormalizeOrgID(identity.OrgID)
		switch {
		case !orgs[org],
			episode.LastSeen.Before(query.Since),
			len(agentKinds) > 0 && !slices.Contains(agentKinds, identity.AgentKind),
			len(signalKinds) > 0 && !slices.Contains(signalKinds, identity.SignalKind),
			slices.ContainsFunc(excluded, func(prefix string) bool { return strings.HasPrefix(identity.Source, prefix) }):
			continue
		}
		episodes = append(episodes, OpenDetectionEpisode{
			OrgID: org, EpisodeID: episode.EpisodeID, AgentKind: identity.AgentKind,
			Source: identity.Source, Service: identity.Service, SignalKind: identity.SignalKind,
			ConditionKey: identity.ConditionKey, FirstSeen: episode.FirstSeen.UTC(), LastSeen: episode.LastSeen.UTC(),
		})
	}
	sort.Slice(episodes, func(i, j int) bool {
		if !episodes[i].LastSeen.Equal(episodes[j].LastSeen) {
			return episodes[i].LastSeen.After(episodes[j].LastSeen)
		}
		return episodes[i].EpisodeID < episodes[j].EpisodeID
	})
	if limit := openDetectionEpisodeLimit(query.Limit); len(episodes) > limit {
		episodes = episodes[:limit]
	}
	return episodes
}

func (m *memoryProvider) activeDetectionEpisode(fingerprint string, identity DetectionIdentity) *memoryDetectionEpisode {
	if episode := m.episodes[m.activeEpisodes[fingerprint]]; episode != nil {
		return episode
	}
	for legacyFingerprint, episodeID := range m.activeEpisodes {
		episode := m.episodes[episodeID]
		if episode == nil || normalizeDetectionIdentity(episode.Identity) != identity {
			continue
		}
		delete(m.activeEpisodes, legacyFingerprint)
		m.activeEpisodes[fingerprint] = episodeID
		episode.Identity = identity
		episode.Fingerprint = fingerprint
		return episode
	}
	return nil
}

func (m *memoryProvider) claimDetectionNotification(episode *memoryDetectionEpisode, occurrence DetectionOccurrence, now time.Time, lease time.Duration, kind DetectionNotificationKind) DetectionEpisodeDecision {
	owner := strings.TrimSpace(occurrence.ClaimOwner)
	if owner == "" {
		owner = uuid.NewString()
	}
	if supersededBySeverity(episode.PendingSeverity, episode.HighestObservedSeverity) {
		episode.HandledNotifications = nextNotificationSequence(episode.HandledNotifications, episode.HighestHandledSeverity)
	}
	episode.PendingKind = kind
	episode.PendingSeverity = episode.HighestObservedSeverity
	episode.PendingToken = uuid.NewString()
	episode.PendingOwner = owner
	episode.PendingExpiresAt = now.Add(lease)
	decision := m.detectionEpisodeDecision(episode)
	decision.NotificationClaimed = true
	decision.NotificationKind = kind
	decision.ClaimToken = episode.PendingToken
	decision.ClaimExpiresAt = episode.PendingExpiresAt
	decision.NotificationSequence = nextNotificationSequence(episode.HandledNotifications, episode.HighestHandledSeverity)
	return decision
}

func (m *memoryProvider) detectionEpisodeDecision(episode *memoryDetectionEpisode) DetectionEpisodeDecision {
	return DetectionEpisodeDecision{
		Fingerprint:             episode.Fingerprint,
		EpisodeID:               episode.EpisodeID,
		IncidentID:              episode.IncidentID,
		OccurrenceCount:         episode.OccurrenceCount,
		FirstSeen:               episode.FirstSeen,
		LastSeen:                episode.LastSeen,
		HighestObservedSeverity: episode.HighestObservedSeverity,
		HighestNotifiedSeverity: episode.HighestNotifiedSeverity,
	}
}

func (m *memoryProvider) RenewDetectionNotificationClaim(renewal DetectionNotificationRenewal) error {
	now := renewal.RenewedAt.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	lease := renewal.ClaimLease
	if lease <= 0 {
		lease = DefaultDetectionNotificationLease
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	episode := m.episodes[renewal.EpisodeID]
	if episode == nil {
		return ErrNotFound
	}
	if renewal.ClaimToken == "" || renewal.ClaimToken != episode.PendingToken || !now.Before(episode.PendingExpiresAt) {
		return ErrDetectionClaimLost
	}
	episode.PendingExpiresAt = now.Add(lease)
	return nil
}

func (m *memoryProvider) CompleteDetectionNotification(completion DetectionNotificationCompletion) error {
	return m.CompleteDetectionNotificationContext(context.Background(), completion)
}

// CompleteDetectionNotificationContext implements
// DetectionEpisodeContextStore.
func (m *memoryProvider) CompleteDetectionNotificationContext(ctx context.Context, completion DetectionNotificationCompletion) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	episode := m.episodes[completion.EpisodeID]
	if episode == nil {
		return ErrNotFound
	}
	if episode.LastCompletedToken == completion.ClaimToken && completion.ClaimToken != "" {
		return nil
	}
	if completion.ClaimToken == "" || completion.ClaimToken != episode.PendingToken {
		return ErrDetectionClaimLost
	}
	if detectionNotificationTerminal(completion.Outcome) {
		episode.HandledNotifications = nextNotificationSequence(episode.HandledNotifications, episode.HighestHandledSeverity)
		episode.HighestHandledSeverity = episode.PendingSeverity
		if detectionNotificationDelivered(completion.Outcome) {
			episode.HighestNotifiedSeverity = episode.PendingSeverity
		}
	}
	episode.LastCompletedToken = completion.ClaimToken
	episode.LastNotificationOutcome = completion.Outcome
	episode.PendingKind = ""
	if detectionNotificationTerminal(completion.Outcome) {
		// An unfinished notification keeps the severity it was attempted
		// with, so a retry at a higher severity is numbered anew.
		episode.PendingSeverity = ""
	}
	episode.PendingToken = ""
	episode.PendingOwner = ""
	episode.PendingExpiresAt = time.Time{}
	for _, incident := range m.incidents {
		if incident.ID != episode.IncidentID {
			continue
		}
		applyDetectionEpisodeDecision(incident, m.detectionEpisodeDecision(episode))
		break
	}
	return nil
}

func (m *memoryProvider) incidentExistsLocked(incidentID string) bool {
	exists, _ := m.incidentStateLocked(incidentID)
	return exists
}

func (m *memoryProvider) incidentStateLocked(incidentID string) (bool, bool) {
	for _, incident := range m.incidents {
		if incident.ID == incidentID {
			return true, incident.Resolved
		}
	}
	return false, false
}

func (m *memoryProvider) updateIncidentFromEpisodeLocked(episode *memoryDetectionEpisode) {
	for _, incident := range m.incidents {
		if incident.ID != episode.IncidentID {
			continue
		}
		applyDetectionEpisodeDecision(incident, m.detectionEpisodeDecision(episode))
		return
	}
}

func (m *memoryProvider) CloseDetectionEpisodeByIncident(incidentID string, closedAt time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	defer m.pruneClosedDetectionEpisodesLocked()
	for _, episode := range m.episodes {
		if episode.IncidentID != incidentID || episode.ClosedAt != nil {
			continue
		}
		closed := closedAt.UTC()
		if closed.IsZero() {
			closed = time.Now().UTC()
		}
		episode.ClosedAt = &closed
		delete(m.activeEpisodes, episode.Fingerprint)
		return nil
	}
	return ErrNotFound
}

func (m *memoryProvider) pruneClosedDetectionEpisodesLocked() {
	limit := m.maxClosedEpisodes
	if limit <= 0 {
		limit = MaxClosedDetectionEpisodesDefault
	}
	closed := make([]*memoryDetectionEpisode, 0)
	for _, episode := range m.episodes {
		if episode.ClosedAt != nil {
			closed = append(closed, episode)
		}
	}
	if len(closed) <= limit {
		return
	}
	sort.Slice(closed, func(left, right int) bool {
		return closed[left].ClosedAt.Before(*closed[right].ClosedAt)
	})
	for _, episode := range closed[:len(closed)-limit] {
		delete(m.episodes, episode.EpisodeID)
	}
}

func (m *memoryProvider) ReadBlob(name string) ([]byte, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if data, ok := m.blobs[name]; ok {
		// return a copy so callers can't mutate state through the slice
		out := make([]byte, len(data))
		copy(out, data)
		return out, nil
	}
	return nil, nil
}

func (m *memoryProvider) WriteBlob(name string, data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if isLocalEvidenceKey(name) {
		index, err := m.evidenceIndex()
		if err != nil {
			return err
		}
		if _, err = index.swap(context.Background(), name, nil, data, true); err != nil {
			return localEvidenceError(err)
		}
	}
	cp := make([]byte, len(data))
	copy(cp, data)
	if _, exists := m.blobs[name]; !exists {
		m.addBlobName(name)
	}
	m.blobs[name] = cp
	m.blobAt[name] = time.Now().UTC()
	return nil
}

// CreateBlobIfAbsent implements the optional storage.BlobCreator capability.
// The write is atomic under the provider mutex, so N concurrent
// creators serialize and exactly one observes written==true; every other
// caller observes written==false and reads the survivor's bytes via
// ReadBlob. An existing key (created here or via WriteBlob) is left
// untouched.
func (m *memoryProvider) CreateBlobIfAbsent(name string, data []byte) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.blobs[name]; ok {
		return false, nil
	}
	if isLocalEvidenceKey(name) {
		index, err := m.evidenceIndex()
		if err != nil {
			return false, err
		}
		won, err := index.swap(context.Background(), name, nil, data, false)
		if err != nil || !won {
			return won, localEvidenceError(err)
		}
	}
	cp := make([]byte, len(data))
	copy(cp, data)
	m.blobs[name] = cp
	m.addBlobName(name)
	m.blobAt[name] = time.Now().UTC()
	return true, nil
}

func (m *memoryProvider) CompareAndSwapBlob(name string, expected, replacement []byte) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	current, exists := m.blobs[name]
	if expected == nil {
		if exists {
			return false, nil
		}
	} else if !exists || !bytes.Equal(current, expected) {
		return false, nil
	}
	if isLocalEvidenceKey(name) {
		index, err := m.evidenceIndex()
		if err != nil {
			return false, err
		}
		won, err := index.swap(context.Background(), name, expected, replacement, false)
		if err != nil || !won {
			return won, localEvidenceError(err)
		}
	}
	if replacement == nil {
		if !exists {
			return false, nil
		}
		delete(m.blobs, name)
		delete(m.blobAt, name)
		m.removeBlobName(name)
		return true, nil
	}
	stored := append([]byte(nil), replacement...)
	if !exists {
		m.addBlobName(name)
	}
	m.blobs[name] = stored
	m.blobAt[name] = time.Now().UTC()
	return true, nil
}

func (m *memoryProvider) ListBlobs(prefix string) ([]Blob, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]Blob, 0)
	for name, data := range m.blobs {
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		// Return a copy so callers can't mutate state through the slice.
		cp := make([]byte, len(data))
		copy(cp, data)
		out = append(out, Blob{Name: name, Data: cp})
	}
	return out, nil
}

func (m *memoryProvider) ListBlobsPage(ctx context.Context, prefix, cursor string, limit int) ([]Blob, error) {
	page, err := m.ListBlobsPageBounded(ctx, prefix, cursor, limit)
	return page.Blobs, err
}

func (m *memoryProvider) ListBlobsPageBounded(ctx context.Context, prefix, cursor string, limit int) (BlobPage, error) {
	if err := ctx.Err(); err != nil {
		return BlobPage{}, err
	}
	if limit <= 0 {
		return BlobPage{Done: true}, nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	start := sort.SearchStrings(m.blobNames, cursor)
	for start < len(m.blobNames) && m.blobNames[start] <= cursor {
		start++
	}
	names := make([]string, 0, limit)
	for index := start; index < len(m.blobNames) && len(names) < limit; index++ {
		name := m.blobNames[index]
		if name < prefix {
			continue
		}
		if !strings.HasPrefix(name, prefix) {
			break
		}
		names = append(names, name)
	}
	out := make([]Blob, 0, len(names))
	var bytesRead int64
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return BlobPage{}, err
		}
		data := append([]byte(nil), m.blobs[name]...)
		bytesRead += int64(len(data))
		out = append(out, Blob{Name: name, Data: data})
	}
	next := cursor
	if len(names) > 0 {
		next = names[len(names)-1]
	}
	done := len(names) < limit
	return BlobPage{Blobs: out, Next: next, Scanned: len(names), Bytes: bytesRead, Done: done}, nil
}

func (m *memoryProvider) addBlobName(name string) {
	index := sort.SearchStrings(m.blobNames, name)
	if index < len(m.blobNames) && m.blobNames[index] == name {
		return
	}
	m.blobNames = append(m.blobNames, "")
	copy(m.blobNames[index+1:], m.blobNames[index:])
	m.blobNames[index] = name
}

func (m *memoryProvider) removeBlobName(name string) {
	index := sort.SearchStrings(m.blobNames, name)
	if index >= len(m.blobNames) || m.blobNames[index] != name {
		return
	}
	m.blobNames = append(m.blobNames[:index], m.blobNames[index+1:]...)
}

func (m *memoryProvider) SaveIncident(rec *IncidentRecord) error {
	rec.OrgID = NormalizeOrgID(rec.OrgID)
	stored := CloneIncidentRecord(rec)
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, existing := range m.incidents {
		if existing.ID == rec.ID {
			mergeDetectionIncident(existing, stored)
			m.incidents[i] = stored
			return nil
		}
	}
	m.incidents = append(m.incidents, stored)
	return nil
}

func (m *memoryProvider) SaveDetectionIncident(rec *IncidentRecord) error {
	if rec == nil || rec.ID == "" {
		return ErrInvalidDetectionOccurrence
	}
	rec.OrgID = NormalizeOrgID(rec.OrgID)
	m.mu.Lock()
	defer m.mu.Unlock()
	for index, existing := range m.incidents {
		if existing.ID == rec.ID {
			m.incidents[index] = detectionIncidentUpdate(existing, rec)
			return nil
		}
	}
	m.incidents = append(m.incidents, CloneIncidentRecord(rec))
	return nil
}

func (m *memoryProvider) UpdateIncidentAck(id string, ackedAt time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, rec := range m.incidents {
		if rec.ID == id {
			ackIncident(rec, ackedAt)
			return nil
		}
	}
	return ErrNotFound
}

func (m *memoryProvider) GetIncident(id string) (*IncidentRecord, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, rec := range m.incidents {
		if rec.ID == id {
			return CloneIncidentRecord(rec), nil
		}
	}
	return nil, ErrNotFound
}

func (m *memoryProvider) ListIncidents(limit int) ([]*IncidentRecord, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	n := len(m.incidents)
	if n == 0 {
		return nil, nil
	}
	out := make([]*IncidentRecord, 0, n)
	for i := n - 1; i >= 0; i-- {
		out = append(out, ListedIncident(m.incidents[i]))
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

// CountIncidents implements the optional storage.IncidentPager capability.
// The in-memory history is already capped, so a linear tally is cheap.
// Counts reflect open work: resolved incidents are skipped so the tally
// matches the unresolved-only counts the SQL backend returns. Legacy rows
// are classified via EffectiveOrigin, matching the SQL backend.
func (m *memoryProvider) CountIncidents() (IncidentCounts, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var c IncidentCounts
	for _, rec := range m.incidents {
		if rec.Resolved {
			continue
		}
		if rec.EffectiveOrigin() == OriginAIDetect {
			c.AIDetect++
		} else {
			c.Webhook++
		}
	}
	c.Total = c.AIDetect + c.Webhook
	return c, nil
}

// CountIncidentsByStatus implements the optional storage.IncidentPager
// capability. The in-memory history is already capped, so a single pass over
// the slice is cheap; the shared StatusCountsOf helper classifies each row via
// EffectiveOrigin and buckets it by stored status, matching the SQL backend
// exactly.
func (m *memoryProvider) CountIncidentsByStatus() (IncidentStatusCounts, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return StatusCountsOf(m.incidents), nil
}

// CountIncidentsByStatusSince implements storage.IncidentWindowCounter over the
// same single pass, dropping rows older than the window.
func (m *memoryProvider) CountIncidentsByStatusSince(since time.Time) (IncidentStatusCounts, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return StatusCountsSince(m.incidents, since), nil
}

func (m *memoryProvider) CountIncidentsByServiceSince(orgID, service string, since time.Time) (int, map[string]int, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	count := 0
	severities := make(map[string]int)
	for _, rec := range m.incidents {
		if NormalizeOrgID(rec.OrgID) != NormalizeOrgID(orgID) || rec.ServiceLabel() != service || rec.CreatedAt.Before(since) {
			continue
		}
		count++
		severities[listedSeverity(rec)]++
	}
	return count, severities, nil
}

func (m *memoryProvider) ListIncidentsByServiceSince(orgID, service string, since time.Time, limit int) ([]*IncidentRecord, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*IncidentRecord, 0)
	for _, rec := range m.incidents {
		if NormalizeOrgID(rec.OrgID) != NormalizeOrgID(orgID) || rec.ServiceLabel() != service || rec.CreatedAt.Before(since) {
			continue
		}
		out = append(out, ListedIncident(rec))
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// ListIncidentsPage implements the optional storage.IncidentPager
// capability: one bounded, newest-first page over the in-memory slice,
// skipping offset matches and returning at most limit rows. The origin
// filter is applied while walking so a filtered page stays bounded.
func (m *memoryProvider) ListIncidentsPage(origin string, offset, limit int) ([]*IncidentRecord, error) {
	if limit <= 0 {
		limit = DefaultIncidentPageSize
	}
	if offset < 0 {
		offset = 0
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	filtered := origin == OriginAIDetect || origin == OriginWebhook
	out := make([]*IncidentRecord, 0, limit)
	skipped := 0
	for i := len(m.incidents) - 1; i >= 0; i-- {
		rec := m.incidents[i]
		if filtered && rec.EffectiveOrigin() != origin {
			continue
		}
		if skipped < offset {
			skipped++
			continue
		}
		out = append(out, ListedIncident(rec))
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (m *memoryProvider) Close() error {
	m.evidenceMu.Lock()
	defer m.evidenceMu.Unlock()
	if m.localEvidence != nil {
		return m.localEvidence.db.Close()
	}
	return nil
}

func (m *memoryProvider) SaveAnalysis(rec *AnalysisRecord) error {
	if rec == nil || rec.ID == "" {
		return ErrNotFound
	}
	stored := CloneAnalysisRecord(rec)
	stored.OrgID = NormalizeOrgID(stored.OrgID)
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, existing := range m.analyses {
		if existing.ID == rec.ID {
			m.analyses[i] = stored
			return nil
		}
	}
	m.analyses = append(m.analyses, stored)
	return nil
}

func (m *memoryProvider) GetAnalysis(id string) (*AnalysisRecord, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, rec := range m.analyses {
		if rec.ID == id {
			return CloneAnalysisRecord(rec), nil
		}
	}
	return nil, ErrNotFound
}

func (m *memoryProvider) ListAnalysesByIncident(incidentID string, limit int) ([]*AnalysisRecord, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	n := len(m.analyses)
	if n == 0 {
		return nil, nil
	}
	out := make([]*AnalysisRecord, 0)
	for i := n - 1; i >= 0; i-- {
		if m.analyses[i].IncidentID != incidentID {
			continue
		}
		out = append(out, CloneAnalysisRecord(m.analyses[i]))
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (m *memoryProvider) ListAnalyses(limit int) ([]*AnalysisRecord, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	n := len(m.analyses)
	if n == 0 {
		return nil, nil
	}
	out := make([]*AnalysisRecord, 0, n)
	for i := n - 1; i >= 0; i-- {
		out = append(out, CloneAnalysisRecord(m.analyses[i]))
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

// CountAnalyses implements the optional storage.AnalysisPager capability. The
// in-memory history is small, so a len() is the whole count.
func (m *memoryProvider) CountAnalyses() (int, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.analyses), nil
}

// ListAnalysesPage implements the optional storage.AnalysisPager capability:
// one bounded, newest-first page over the in-memory slice, skipping offset
// rows and returning at most limit rows.
func (m *memoryProvider) ListAnalysesPage(offset, limit int) ([]*AnalysisRecord, error) {
	if limit <= 0 {
		limit = DefaultAnalysisPageSize
	}
	if offset < 0 {
		offset = 0
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*AnalysisRecord, 0, limit)
	skipped := 0
	for i := len(m.analyses) - 1; i >= 0; i-- {
		if skipped < offset {
			skipped++
			continue
		}
		out = append(out, CloneAnalysisRecord(m.analyses[i]))
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (m *memoryProvider) DeleteAnalysis(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, rec := range m.analyses {
		if rec.ID == id {
			m.analyses = append(m.analyses[:i], m.analyses[i+1:]...)
			return nil
		}
	}
	return ErrNotFound
}

// ---------------------------------------------------------------------------
// Lifecycle (implements the optional storage.Lifecycle capability)
// ---------------------------------------------------------------------------

func (m *memoryProvider) PurgeOlderThan(domain string, cutoff time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch domain {
	case DomainIncidents:
		kept := make([]*IncidentRecord, 0, len(m.incidents))
		n := 0
		for _, rec := range m.incidents {
			if rec.CreatedAt.Before(cutoff) {
				n++
				continue
			}
			kept = append(kept, rec)
		}
		m.incidents = kept
		return n, nil
	case DomainAnalyses:
		kept := make([]*AnalysisRecord, 0, len(m.analyses))
		n := 0
		for _, rec := range m.analyses {
			if rec.RequestedAt.Before(cutoff) {
				n++
				continue
			}
			kept = append(kept, rec)
		}
		m.analyses = kept
		return n, nil
	case DomainBlobs:
		n := 0
		for name, at := range m.blobAt {
			if at.Before(cutoff) {
				if isLocalEvidenceKey(name) {
					index, err := m.evidenceIndex()
					if err != nil {
						return n, err
					}
					won, err := index.swap(context.Background(), name, m.blobs[name], nil, false)
					if err != nil {
						return n, err
					}
					if !won {
						return n, ErrEvidenceConflict
					}
				}
				delete(m.blobs, name)
				delete(m.blobAt, name)
				m.removeBlobName(name)
				n++
			}
		}
		return n, nil
	default:
		return 0, ErrUnknownDomain
	}
}

func (m *memoryProvider) DeleteByID(domain, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch domain {
	case DomainIncidents:
		for i, rec := range m.incidents {
			if rec.ID == id {
				m.incidents = append(m.incidents[:i], m.incidents[i+1:]...)
				return nil
			}
		}
		return ErrNotFound
	case DomainAnalyses:
		for i, rec := range m.analyses {
			if rec.ID == id {
				m.analyses = append(m.analyses[:i], m.analyses[i+1:]...)
				return nil
			}
		}
		return ErrNotFound
	case DomainBlobs:
		if _, ok := m.blobs[id]; !ok {
			return ErrNotFound
		}
		if isLocalEvidenceKey(id) {
			index, err := m.evidenceIndex()
			if err != nil {
				return err
			}
			won, err := index.swap(context.Background(), id, m.blobs[id], nil, false)
			if err != nil {
				return err
			}
			if !won {
				return ErrEvidenceConflict
			}
		}
		delete(m.blobs, id)
		delete(m.blobAt, id)
		m.removeBlobName(id)
		return nil
	default:
		return ErrUnknownDomain
	}
}

// RegisterAWSPending records every unit that has no sync state yet as
// pending under one lock, so a reader during a first sync sees the plan's
// fixed total from the start. Units that already have a state are left
// alone, and a fenced guard refuses the whole plan before anything changes.
func (m *memoryProvider) RegisterAWSPending(_ context.Context, scope tenancy.OrgScope, units []AWSUnit, guard *uint64) error {
	for _, unit := range units {
		if !validAWSUnit(unit) {
			return ErrInvalidAWSInventory
		}
	}
	scope = inventoryScope(scope)
	m.memoryTables.mu.Lock()
	defer m.memoryTables.mu.Unlock()
	for _, unit := range units {
		if err := m.checkGuard(scope.Write, unit.Account, guard); err != nil {
			return err
		}
	}
	for _, unit := range units {
		key := memoryUnitKey{org: scope.Write, unit: unit}
		if m.units[key] != nil {
			continue
		}
		m.units[key] = &memoryUnit{sync: AWSSyncState{State: AWSSyncPending}}
	}
	return nil
}

// CommitAWSUnit commits one unit's generation. A candidate time that falls
// before the current generation's start is clamped to it under the same lock
// as the commit, so a clock behind the last writer cannot close a row before
// it begins.
func (m *memoryProvider) CommitAWSUnit(_ context.Context, scope tenancy.OrgScope, unit AWSUnit, candidate AWSCandidate, guard *uint64) (AWSCommit, error) {
	rows, err := prepareAWSCommit(unit, candidate)
	if err != nil {
		return AWSCommit{}, err
	}
	scope = inventoryScope(scope)
	m.memoryTables.mu.Lock()
	defer m.memoryTables.mu.Unlock()
	if err := m.checkGuard(scope.Write, unit.Account, guard); err != nil {
		return AWSCommit{}, err
	}
	key := memoryUnitKey{org: scope.Write, unit: unit}
	entry := m.units[key]
	if entry == nil {
		entry = &memoryUnit{}
		m.units[key] = entry
	}
	current := -1
	for index := range entry.generations {
		if !entry.generations[index].closed {
			current = index
		}
	}
	if candidate.ExpectSeq != 0 && (current < 0 || entry.generations[current].row.Seq != candidate.ExpectSeq) {
		return AWSCommit{}, ErrAWSGenerationMoved
	}
	at := rows.at
	if current >= 0 && entry.generations[current].from.After(at) {
		at = entry.generations[current].from
	}
	commitState := func(seq uint64) {
		entry.sync = AWSSyncState{State: AWSSyncOK, Generation: seq, LastGoodAt: at, AttemptedAt: at, VerifiedAt: at, Gaps: cloneTableJSON(rows.gaps),
			NotSet: countOf(rows.notSet)}
	}
	if current >= 0 && entry.generations[current].row.Digest == candidate.Digest {
		entry.generations[current].row.VerifiedAt = at
		commitState(entry.generations[current].row.Seq)
		generation := entry.generations[current].row
		generation.Gaps = cloneTableJSON(generation.Gaps)
		return AWSCommit{Generation: generation, Unchanged: true}, nil
	}
	seq := entry.sync.Generation
	if current >= 0 {
		if entry.generations[current].row.Seq > seq {
			seq = entry.generations[current].row.Seq
		}
		entry.generations[current].closed, entry.generations[current].to = true, at
	}
	seq++
	generation := AWSGeneration{Seq: seq, Digest: candidate.Digest, CommittedAt: at, VerifiedAt: at, Count: len(rows.resources), Gaps: cloneTableJSON(rows.gaps)}
	entry.generations = append(entry.generations, memoryVersion[AWSGeneration]{row: generation, from: at})
	entry.resources = swapMemoryRows(entry.resources, rows.resources, rows.digests[0], at)
	entry.health = swapMemoryRows(entry.health, rows.health, rows.digests[1], at)
	entry.flags = swapMemoryRows(entry.flags, rows.flags, rows.digests[2], at)
	commitState(seq)
	generation.Gaps = cloneTableJSON(generation.Gaps)
	return AWSCommit{Generation: generation}, nil
}

// AWSAccountView reads one account's units and rows under one lock, so a
// concurrent commit or purge cannot pair two generations. An unreadable view
// is an error, never a mixed answer.
func (m *memoryProvider) AWSAccountView(_ context.Context, scope tenancy.OrgScope, account string, asOf time.Time) (AWSSnapshotView, error) {
	scope = inventoryScope(scope)
	asOf = tableTime(asOf)
	m.memoryTables.mu.RLock()
	defer m.memoryTables.mu.RUnlock()
	views := make([]AWSSnapshotView, 0, len(scope.Read))
	bounds := make([]map[AWSUnit]awsGenerationBounds, 0, len(scope.Read))
	for _, orgScope := range singleOrgScopes(scope) {
		views = append(views, m.accountViewLocked(orgScope, account, asOf))
		bounds = append(bounds, m.generationBoundsLocked(orgScope.Write, func(unit AWSUnit) bool { return unit.Account == account }))
	}
	if len(views) == 1 {
		return views[0], nil
	}
	return mergeAccountViews(scope.Read, views, bounds, asOf), nil
}

// accountViewLocked reads one account's units and rows for one
// organization; the caller holds the read lock.
func (m *memoryProvider) accountViewLocked(scope tenancy.OrgScope, account string, asOf time.Time) AWSSnapshotView {
	view := AWSSnapshotView{Units: make([]AWSUnitStatus, 0), Resources: make([]AWSResource, 0), Health: make([]AWSHealth, 0), Flags: make([]AWSSecurityFlag, 0)}
	for _, key := range m.visibleUnits(scope) {
		if key.unit.Account != account {
			continue
		}
		entry := m.units[key]
		status := AWSUnitStatus{Org: key.org, Unit: key.unit, Sync: entry.sync}
		status.Sync.Gaps = cloneTableJSON(status.Sync.Gaps)
		status.Sync.NotSet = cloneCount(status.Sync.NotSet)
		for _, version := range entry.generations {
			if version.at(asOf) {
				generation := version.row
				generation.Gaps = cloneTableJSON(generation.Gaps)
				status.Generation = &generation
			}
		}
		view.Units = append(view.Units, status)
		for _, version := range entry.resources {
			if version.at(asOf) {
				view.Resources = append(view.Resources, copyAWSResource(version.row))
			}
		}
		for _, version := range entry.health {
			if !version.at(asOf) {
				continue
			}
			row := version.row
			if row.Children != nil {
				row.Children = append([]string(nil), row.Children...)
			}
			row.Detail = cloneTableJSON(row.Detail)
			view.Health = append(view.Health, row)
		}
		for _, version := range entry.flags {
			if !version.at(asOf) {
				continue
			}
			row := version.row
			row.Detail = cloneTableJSON(row.Detail)
			view.Flags = append(view.Flags, row)
		}
	}
	sort.SliceStable(view.Resources, func(left, right int) bool {
		a, b := view.Resources[left], view.Resources[right]
		if a.Account != b.Account || a.Region != b.Region || a.Service != b.Service {
			return lessAWSUnit(AWSUnit{a.Account, a.Region, a.Service}, AWSUnit{b.Account, b.Region, b.Service})
		}
		return a.ARN < b.ARN
	})
	sort.SliceStable(view.Health, func(left, right int) bool {
		a, b := view.Health[left], view.Health[right]
		for _, pair := range [][2]string{{a.Account, b.Account}, {a.Region, b.Region}, {a.Service, b.Service}, {a.ARN, b.ARN}, {a.Kind, b.Kind}, {a.Ref, b.Ref}} {
			if pair[0] != pair[1] {
				return pair[0] < pair[1]
			}
		}
		return false
	})
	sort.SliceStable(view.Flags, func(left, right int) bool {
		a, b := view.Flags[left], view.Flags[right]
		for _, pair := range [][2]string{{a.Account, b.Account}, {a.Region, b.Region}, {a.Service, b.Service}, {a.ARN, b.ARN}, {a.Flag, b.Flag}} {
			if pair[0] != pair[1] {
				return pair[0] < pair[1]
			}
		}
		return false
	})
	return view
}

// SnapshotMemory returns how to take the incidents of a memory store and their
// deliveries back to what they are now, as a database does that lost its last
// writes. Tests use it.
func SnapshotMemory(provider Provider) (restore func()) {
	m := provider.(*memoryProvider)
	incidents, deliveries := m.copyIncidents()
	return func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.incidents, m.deliveries = incidents, deliveries
	}
}

func (m *memoryProvider) copyIncidents() ([]*IncidentRecord, localDeliveries) {
	m.mu.Lock()
	defer m.mu.Unlock()
	incidents, deliveries := make([]*IncidentRecord, len(m.incidents)), newLocalDeliveries()
	for i, rec := range m.incidents {
		incidents[i] = CloneIncidentRecord(rec)
	}
	for _, d := range m.deliveries.byID {
		deliveries.put(d)
	}
	*deliveries.watch = *m.deliveries.watch
	return incidents, deliveries
}
