package main

import (
	"testing"

	"github.com/VersusControl/versus-incident/pkg/httpserver"
	"github.com/VersusControl/versus-incident/pkg/services"
)

// Whatever clients do, Versus stays within its container, of which 512 MiB is
// the smallest. Whoever raises a limit on connections, bodies or waiting alerts
// has to find the memory for it.
func TestLimitsFitIntoTheContainer(t *testing.T) {
	const (
		mib    = 1 << 20
		atRest = 36 * mib // measured, without a request or an alert
	)
	for _, container := range []int64{512, 640, 768, 1024} {
		requests, others := httpserver.MemoryLimits(container * mib)
		if needs := int64(atRest + services.MaxAlertMemory); needs > others {
			t.Errorf("alerts and the process at rest need %d MiB, and %d are set aside", needs/mib, others/mib)
		}
		t.Logf("%d MiB: %d for requests and connections, %d for the rest", container, requests/mib, others/mib)
		if requests+others > container*mib {
			t.Errorf("the limits allow %d MiB in a container of %d", (requests+others)/mib, container)
		}
	}
}
