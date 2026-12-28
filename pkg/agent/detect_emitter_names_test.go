package agent

import "github.com/VersusControl/versus-incident/pkg/agent/detectemit"

// The emission path moved to detectemit; the tests in this package that
// check it through the worker read its names here.
var (
	deterministicFinding = detectemit.TemplatedFinding
	sampleMessages       = detectemit.SampleMessages
)

const (
	heuristicMarker    = detectemit.HeuristicMarker
	maxFindingEvidence = detectemit.MaxFindingEvidence
	maxEvidenceLines   = detectemit.MaxSummaryEvidenceLines
)
