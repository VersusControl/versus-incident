// Package detectemit is the one emission path for every agent: a decided
// finding becomes an incident, enriched by the detect model when it is on
// and as a templated finding otherwise. It imports nothing that can act on
// a system or call an analyze tool, so a process that only detects can link
// it without those paths.
package detectemit
