package services

import (
	"context"
	"time"

	"github.com/VersusControl/versus-incident/pkg/storage"
)

type scopedEpisodeStore struct {
	storage.ScopedDetectionEpisodeStore
	org string
}

func (s scopedEpisodeStore) RecordDetectionOccurrence(o storage.DetectionOccurrence) (storage.DetectionEpisodeDecision, error) {
	return s.RecordDetectionOccurrenceForOrg(s.org, o)
}
func (s scopedEpisodeStore) RenewDetectionNotificationClaim(r storage.DetectionNotificationRenewal) error {
	return s.RenewDetectionNotificationClaimForOrg(s.org, r)
}
func (s scopedEpisodeStore) CompleteDetectionNotification(c storage.DetectionNotificationCompletion) error {
	return s.CompleteDetectionNotificationForOrg(s.org, c)
}
func (s scopedEpisodeStore) CloseDetectionEpisodeByIncident(id string, at time.Time) error {
	return s.CloseDetectionEpisodeByIncidentForOrg(s.org, id, at)
}

// RecordDetectionOccurrenceContext claims under ctx when the org-scoped
// store can.
func (s scopedEpisodeStore) RecordDetectionOccurrenceContext(ctx context.Context, o storage.DetectionOccurrence) (storage.DetectionEpisodeDecision, error) {
	if contextual, ok := s.ScopedDetectionEpisodeStore.(storage.ScopedDetectionEpisodeContextStore); ok {
		return contextual.RecordDetectionOccurrenceForOrgContext(ctx, s.org, o)
	}
	if err := ctx.Err(); err != nil {
		return storage.DetectionEpisodeDecision{}, err
	}
	return s.RecordDetectionOccurrenceForOrg(s.org, o)
}

// CompleteDetectionNotificationContext completes under ctx when the
// org-scoped store can.
func (s scopedEpisodeStore) CompleteDetectionNotificationContext(ctx context.Context, c storage.DetectionNotificationCompletion) error {
	if contextual, ok := s.ScopedDetectionEpisodeStore.(storage.ScopedDetectionEpisodeContextStore); ok {
		return contextual.CompleteDetectionNotificationForOrgContext(ctx, s.org, c)
	}
	return s.CompleteDetectionNotificationForOrg(s.org, c)
}
