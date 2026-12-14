package agent

import (
	"context"
	"sort"
	"testing"

	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

// TestWorker_MeasurementCaptureIsNotRegisteredAsService drives a whole tick
// (log brain grouping, then service registration) rather than Extract alone. A
// line whose first capture is a duration or size is filed under the service a
// later pattern finds, a line with only a measurement stays unattributed, and
// real names that carry digits still register.
func TestWorker_MeasurementCaptureIsNotRegisteredAsService(t *testing.T) {
	cat, err := LoadCatalog(storage.NewMemory())
	if err != nil {
		t.Fatalf("LoadCatalog: %v", err)
	}
	m, errs := NewRegexMatcher(config.AgentRegexConfig{DefaultPattern: ".*"})
	if len(errs) > 0 {
		t.Fatalf("NewRegexMatcher: %v", errs)
	}
	// A bracket rule ahead of a key rule, so a bracketed timing field is the
	// first capture the matcher sees on the line.
	svc, errs := NewServiceMatcher([]string{
		`\[([^\] ]+)\]`,
		`(?i)\b(?:service|svc|app|component)\s*=\s*"?([A-Za-z0-9._-]+)`,
	})
	if len(errs) > 0 {
		t.Fatalf("NewServiceMatcher: %v", errs)
	}
	src := &batchSource{name: "es", signals: []core.Signal{
		{Message: "[0.011s] service=order-service GET /orders 200"},
		{Message: "[512KiB] upload stored for component=media-store tenant default"},
		{Message: "[250ms] request done"},
		{Message: "[k8s] watch restarted after a connection reset by peer"},
		{Message: "[s3] put object failed bucket archive key report retry scheduled now"},
		{Message: "[api-v2] ready"},
	}}
	w, err := NewWorker(WorkerOptions{
		Cfg:      config.AgentConfig{Mode: "training"},
		Sources:  []core.SignalSource{src},
		Matcher:  m,
		Miner:    NewMiner(0.4, 4, 100),
		Catalog:  cat,
		Services: svc,
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	w.tickSource(context.Background(), src, "training")

	got := make([]string, 0)
	for name := range cat.AllServices() {
		got = append(got, name)
	}
	sort.Strings(got)
	want := []string{"api-v2", "k8s", "media-store", "order-service", "s3"}
	if len(got) != len(want) {
		t.Fatalf("registered services = %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("registered services = %q, want %q", got, want)
		}
	}
}
