package storage

import (
	"maps"
	"slices"
	"time"
)

// IncidentDelivery is what became of the notifications of a stored incident.
// A nil part is left as it is.
type IncidentDelivery struct {
	Channels *ChannelDelivery
	OnCall   *OnCallDelivery
	// ResolvedAt resolves the incident. One that is resolved already keeps its
	// earlier time.
	ResolvedAt *time.Time
}

// ChannelDelivery is the outcome of the alert channels.
type ChannelDelivery struct {
	Enabled, Notified []string
	Status, Error     string
	// Notes see IncidentRecord.NotifyNotes.
	Notes map[string]string
}

// OnCallDelivery is the outcome of starting on-call.
type OnCallDelivery struct {
	Triggered bool
	Error     string
}

// IncidentDeliveryStore is an optional capability that writes a delivery
// result onto an incident in one step. It changes nothing else, so an
// acknowledgement, an assignment or a resolve made while the alert was being
// sent is kept, and the content of the incident is neither read nor written.
type IncidentDeliveryStore interface {
	RecordIncidentDelivery(id string, delivery IncidentDelivery) error
}

// IncidentAssigner is an optional capability that writes who an incident is
// assigned to and nothing else.
type IncidentAssigner interface {
	AssignIncident(id, teamID string, memberIDs []string) error
}

func assign(teamID string, memberIDs []string) func(*IncidentRecord) {
	return func(rec *IncidentRecord) {
		rec.AssignedTeamID, rec.AssignedMemberIDs = teamID, slices.Clone(memberIDs)
	}
}

// ackIncident notes the first acknowledgement.
func ackIncident(rec *IncidentRecord, at time.Time) {
	if rec.AckedAt == nil {
		at = at.UTC()
		rec.AckedAt = &at
	}
}

// Apply writes the delivery onto rec.
func (d IncidentDelivery) Apply(rec *IncidentRecord) {
	if d.Channels != nil {
		rec.ChannelsEnabled = slices.Clone(d.Channels.Enabled)
		rec.ChannelsNotified = slices.Clone(d.Channels.Notified)
		rec.NotifyStatus, rec.NotifyError, rec.NotifyNotes = d.Channels.Status, d.Channels.Error, maps.Clone(d.Channels.Notes)
	}
	if d.OnCall != nil {
		rec.OnCallTriggered, rec.OnCallError = d.OnCall.Triggered, d.OnCall.Error
	}
	if d.ResolvedAt != nil && !rec.Resolved {
		at := d.ResolvedAt.UTC()
		rec.Resolved, rec.ResolvedAt = true, &at
	}
}

func (p *fileProvider) RecordIncidentDelivery(id string, delivery IncidentDelivery) error {
	return p.updateIncident(id, delivery.Apply)
}

func (p *fileProvider) AssignIncident(id, teamID string, memberIDs []string) error {
	return p.updateIncident(id, assign(teamID, memberIDs))
}

func (m *memoryProvider) RecordIncidentDelivery(id string, delivery IncidentDelivery) error {
	return m.updateIncident(id, delivery.Apply)
}

func (m *memoryProvider) AssignIncident(id, teamID string, memberIDs []string) error {
	return m.updateIncident(id, assign(teamID, memberIDs))
}

func (m *memoryProvider) updateIncident(id string, change func(*IncidentRecord)) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, rec := range m.incidents {
		if rec.ID == id {
			change(rec)
			return nil
		}
	}
	return ErrNotFound
}
