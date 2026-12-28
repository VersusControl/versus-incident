package services

import "github.com/VersusControl/versus-incident/pkg/storage"

// storedIncidents returns every stored incident in full, newest first. The
// list read leaves the content out, so each one is read by its ID.
func storedIncidents(store storage.Provider) ([]*storage.IncidentRecord, error) {
	listed, err := store.ListIncidents(0)
	if err != nil {
		return nil, err
	}
	full := make([]*storage.IncidentRecord, 0, len(listed))
	for _, row := range listed {
		rec, err := store.GetIncident(row.ID)
		if err != nil {
			return nil, err
		}
		full = append(full, rec)
	}
	return full, nil
}
