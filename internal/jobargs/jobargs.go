// Package jobargs holds River job argument types and transaction-scoped
// enqueue helpers that sit below the domain modules, so any writer can commit
// follow-up jobs in its own transaction without importing workers or modules.
package jobargs

import "github.com/riverqueue/river/rivertype"

// Queue is the billing queue shared by core billing and reconciliation jobs.
const Queue = "billing"

// QueueConverge isolates per-subscription and per-customer converge jobs with
// bounded concurrency so bursts never starve billing workers or flood provider
// rate limiters.
const QueueConverge = "converge"

// UniqueStates is River's waiting set minus completed, so a finished job never
// absorbs the next write or wake. River requires running in the set.
var UniqueStates = []rivertype.JobState{
	rivertype.JobStateAvailable,
	rivertype.JobStatePending,
	rivertype.JobStateRetryable,
	rivertype.JobStateRunning,
	rivertype.JobStateScheduled,
}
