package collect

import (
	"context"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
)

// DailyBudget is one account's daily call budget as the backstop sees it.
type DailyBudget struct {
	// Counted is the account's calls of the 24 hours to now that the cap
	// counts: every call but the account's first read and its first day's
	// catch-up, the same count the backstop weighs.
	Counted int64
	// Budget is the backstop's hold on the account, in the Coverage page's
	// budget codes: snapshot.CoverageBudget while it holds the reads at the
	// budget, snapshot.CoverageBudgetFloors when the reads it never holds
	// alone run over it, empty when it does not hold the account.
	Budget string
	// Limits is set while the budget slows the account's reads: the pacing
	// governor holds its change feeds at their page floor, or the backstop
	// holds the account. A capped change feed's Coverage row then names the
	// budget.
	Limits bool
}

// DailyBudgets reads, for each account, the calls of the 24 hours to now
// the daily call cap counts, and whether the backstop holds the account
// as of its latest pass. ok is false when the scheduler keeps no cap (no
// call ledger or no daily target). It reads the ledger and the scheduler's
// state only, and the ledger afresh: a request between passes leaves the
// pass's reads as they are. Each ledger window is read once per request,
// whatever the number of accounts: every account's count comes from the
// same deployment-wide 24-hour read, and the first-day windows, which
// start or end at a whole hour, are shared by the accounts connected in
// the same hour.
func (scheduler *Scheduler) DailyBudgets(ctx context.Context, accounts []string, now time.Time) (budgets map[string]DailyBudget, ok bool, err error) {
	if scheduler == nil || scheduler.callTarget == nil || scheduler.callWindow == nil || scheduler.callTarget() <= 0 {
		return nil, false, nil
	}
	budgets = make(map[string]DailyBudget, len(accounts))
	reads := requestReads{scheduler: scheduler, held: map[paceRead]map[string]int64{}}
	for _, account := range accounts {
		calls, err := scheduler.capCount(ctx, account, now.Add(-24*time.Hour), now, reads.read, scheduler.callFirst)
		if err != nil {
			return nil, true, err
		}
		budget := ""
		switch scheduler.backstopCause(account) {
		case snapshot.BudgetFloorsCause:
			budget = snapshot.CoverageBudgetFloors
		case snapshot.BudgetReachedCause:
			budget = snapshot.CoverageBudget
		}
		scheduler.mu.Lock()
		_, live := scheduler.pacingOf(account)
		limits := budgetSlowsFeeds(live, scheduler.budgets[account])
		scheduler.mu.Unlock()
		budgets[account] = DailyBudget{Counted: calls[account], Budget: budget, Limits: limits || budget != ""}
	}
	return budgets, true, nil
}

// requestReads is one request's ledger reads: the ledger itself, read
// afresh, each window once for the request. It is the request's own and
// dropped with it, so a request never grows or reuses the pass's reads,
// and it is used by one goroutine, so it holds no lock.
type requestReads struct {
	scheduler *Scheduler
	held      map[paceRead]map[string]int64
}

// read is windowRead over the request's reads instead of the pass's.
func (reads *requestReads) read(ctx context.Context, steady bool, from, to time.Time) (map[string]int64, error) {
	key := paceRead{steady: steady, from: from, to: to}
	if got, ok := reads.held[key]; ok {
		return got, nil
	}
	read := reads.scheduler.callWindow
	if steady {
		read = reads.scheduler.steadyWindow
	}
	got, err := read(ctx, from, to)
	if err != nil {
		return nil, err
	}
	reads.held[key] = got
	return got, nil
}
