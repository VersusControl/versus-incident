package snapshot

import (
	"context"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

// Current returns the unit's latest generation as the store's own
// organization committed it, row for row (tags as stored, policy entries,
// trails and settings included), with how many settings its read found not
// set. ok is false when the organization holds no generation of the unit.
// A collector that re-reads a few named resources of a unit merges them
// into this generation and commits the result.
func (store *Store) Current(ctx context.Context, unit model.Unit) (Generation, int, bool, error) {
	if !store.ready() {
		return Generation{}, 0, false, ErrNoStorage
	}
	if ctx == nil {
		ctx = context.Background()
	}
	view, err := store.inventory.AWSAccountView(ctx, store.scope, unit.Account, time.Time{})
	if err != nil {
		return Generation{}, 0, false, err
	}
	write := store.scope.Normalized().Write
	for _, status := range view.Units {
		if status.Generation == nil || status.Org != write || modelUnit(status.Unit).Key() != unit.Key() {
			continue
		}
		generations := accountGenerations(view, map[string]storage.AWSUnitStatus{unit.Key(): status})
		notSet := 0
		if status.Sync.NotSet != nil {
			notSet = *status.Sync.NotSet
		}
		return *generations[unit.Key()], notSet, true, nil
	}
	return Generation{}, 0, false, nil
}
