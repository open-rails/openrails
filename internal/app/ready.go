package app

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/retry"
)

// ReadinessDependency is one dependency reported by Runtime.Ready.
type ReadinessDependency struct {
	// Name identifies the dependency (e.g. "postgres", "river", "redis", "vault").
	Name string
	// Available is true when the dependency is usable.
	Available bool
	// Optional dependencies never fail readiness; while unavailable only the
	// features that need them answer 503.
	Optional bool
	// Err is nil when Available; otherwise the reason.
	Err error
}

// Ready is the readiness shared by the standalone /readyz and embedded
// Runtime.Ready. Postgres, the merchants service and, in a process that
// started its workers, OpenRails' River running are required. Redis, ClickHouse,
// Vault, PSP posture and what the configuration does not serve (Refusals) are
// reported from cached state as optional (degraded) entries; Ready never
// contacts them.
func (r *Runtime) Ready(ctx context.Context) ([]ReadinessDependency, error) {
	if r == nil || r.riverClosed.Load() {
		dep := ReadinessDependency{Name: "runtime", Err: fmt.Errorf("not initialized")}
		return []ReadinessDependency{dep}, fmt.Errorf("readiness: %s: %w", dep.Name, dep.Err)
	}

	var deps []ReadinessDependency
	add := func(name string, optional bool, err error) {
		deps = append(deps, ReadinessDependency{Name: name, Available: err == nil, Optional: optional, Err: err})
	}

	var pgErr error
	if r.DB == nil || r.DB.Pool() == nil {
		pgErr = fmt.Errorf("not configured")
	} else {
		pgErr = r.DB.Pool().Ping(ctx)
	}
	add("postgres", false, pgErr)

	var merchantsErr error
	if r.Merchants == nil {
		merchantsErr = fmt.Errorf("merchants service not armed")
	}
	add("merchants", false, merchantsErr)

	// River is this process's to run once Start bound it; a process that
	// only serves queues through the producer New bound.
	if r.RiverBound() {
		var riverErr error
		if !r.workerConsumerRunning.Load() {
			riverErr = fmt.Errorf("OpenRails' River is bound but not running")
		}
		add("river", false, riverErr)
	}

	// A declared Redis that does not answer is degraded: abuse state is in
	// this process's memory meanwhile.
	if r.AbuseState.UsesRedis() {
		add("redis", true, r.AbuseState.RedisErr())
	}
	if r.UsesVault() {
		add("vault", true, r.Vault.State())
	}
	for _, d := range r.hostDependencies() {
		add(d.name, true, d.state())
	}
	add("psp_posture", true, r.postureState())
	add("configuration", true, r.RefusalState())

	for _, d := range deps {
		if !d.Available && !d.Optional {
			return deps, fmt.Errorf("readiness: %s: %w", d.Name, d.Err)
		}
	}
	return deps, nil
}

// UsesVault reports whether this runtime reads Vault.
func (r *Runtime) UsesVault() bool {
	return r != nil && r.Vault != nil && (r.Vault.KV != nil || r.Vault.PlatformKV != nil || r.Vault.Err != nil)
}

// hostDependency is a dependency the host supervises, reported by Ready.
type hostDependency struct {
	name  string
	state func() error
}

// ReportDependency adds a host-supervised dependency to Ready, as optional:
// state is its cached health, nil while usable, and never contacts it.
func (r *Runtime) ReportDependency(name string, state func() error) {
	r.hostDepsMu.Lock()
	defer r.hostDepsMu.Unlock()
	r.hostDeps = append(r.hostDeps, hostDependency{name: name, state: state})
}

func (r *Runtime) hostDependencies() []hostDependency {
	r.hostDepsMu.Lock()
	defer r.hostDepsMu.Unlock()
	return slices.Clone(r.hostDeps)
}

// PostureState is the cached PSP posture: nil when every loaded PSP is
// verified and armed. It never contacts a provider.
func (r *Runtime) PostureState() error {
	if r == nil {
		return nil
	}
	return r.postureState()
}

// startRedisMonitor observes optional Redis health without delaying startup:
// a request that finds Redis failing leaves it for memory, and this loop
// hears it answer again. The runtime waits for it to stop before closing
// Redis.
func (r *Runtime) startRedisMonitor() {
	if r.AbuseState.UsesRedis() {
		r.monitorDependency("redis", nil, r.AbuseState.Probe)
	}
}

// startBalanceChecks runs the balance checks this replica's usage syncs
// hand it, off their requests.
func (r *Runtime) startBalanceChecks() {
	if r.LedgerService != nil {
		r.Go("usage balance checks", r.LedgerService.BalanceChecks())
	}
}

func (r *Runtime) startEventStoreMonitor() {
	store := r.EventStore
	if store == nil {
		return
	}
	r.ReportDependency("clickhouse", store.Availability)
	reportedDown := false
	r.monitorDependency("clickhouse", store.DownSignal(), func(ctx context.Context) error {
		err := store.ProbeAvailability(ctx)
		if ctx.Err() == context.Canceled {
			return err
		}
		switch {
		case !reportedDown && err != nil:
			reportedDown = true
			r.Log.WarnContext(ctx, "ClickHouse unavailable. Usage requests will ask callers to retry", logx.Err(err))
		case reportedDown && err == nil:
			reportedDown = false
			r.Log.InfoContext(ctx, "ClickHouse recovered")
		}
		return err
	})
}

func (r *Runtime) monitorDependency(name string, wake <-chan struct{}, probe func(context.Context) error) {
	r.Go(name+" health", func(ctx context.Context) {
		for attempt := 0; ; {
			pingCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			err := probe(pingCtx)
			cancel()
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				if !retry.Sleep(ctx, retry.Backoff(attempt, retry.Base, retry.Max)) {
					return
				}
				attempt++
				continue
			}
			attempt = 0
			if !sleepOrWake(ctx, 10*time.Second, wake) {
				return
			}
		}
	})
}

func sleepOrWake(ctx context.Context, d time.Duration, wake <-chan struct{}) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-wake:
		return true
	case <-t.C:
		return true
	}
}
