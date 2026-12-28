package agent

import "github.com/VersusControl/versus-incident/pkg/agent/detectemit"

// The emission path lives in detectemit, which imports nothing that can act
// on a system or call an analyze tool. These names keep it reachable from
// this package for existing callers.
type (
	// DetectAudit receives one audit record per emission attempt. *DetectLog
	// satisfies it.
	DetectAudit = detectemit.DetectAudit
	// DetectEmitter turns one decided finding into an incident; see
	// detectemit.DetectEmitter.
	DetectEmitter = detectemit.DetectEmitter
	// DetectRequest is one decided finding handed to DetectEmitter.Emit.
	DetectRequest = detectemit.DetectRequest
)

// DetectAI returns the detect analyzer, result cache and rate limiter the
// emission path reads, so a bundle can be passed as DetectEmitter.AI.
func (b AIBundle) DetectAI() detectemit.AI {
	return detectemit.AI{Detect: b.Detect, Cache: b.Cache, Rate: b.Rate}
}
