package agent

import "github.com/VersusControl/versus-incident/pkg/logtemplate"

// Miner is the main agent's log template miner; see logtemplate.Miner.
type Miner = logtemplate.Miner

// MinerCluster is one learned log template plus its observation count.
type MinerCluster = logtemplate.Cluster

// NewMiner builds the main agent's miner from config. Zero values keep the
// defaults: similarity 0.4, depth 4 and 100 templates per leaf. It sets no
// global template cap and keeps the default variable rules, so the templates
// and IDs a stored catalog holds keep matching.
func NewMiner(similarityThreshold float64, depth, maxChildren int) *Miner {
	return logtemplate.New(logtemplate.Options{
		SimilarityThreshold: similarityThreshold,
		Depth:               depth,
		MaxLeafClusters:     maxChildren,
	})
}
