package riverjobs

import (
	"context"
	"log/slog"
	"time"

	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/replicaset"
)

const KindReplicaSet = "openrails.replica_set"

// ReplicaSetInterval is how often the replica set's finding is settled.
const ReplicaSetInterval = time.Minute

type ReplicaSetArgs struct{}

func (ReplicaSetArgs) Kind() string { return KindReplicaSet }

func (ReplicaSetArgs) InsertOpts() river.InsertOpts { return periodPass(ReplicaSetInterval) }

// ReplicaSetWorker raises or resolves the replica-set finding of each
// merchant the live replicas declare, as their write posture stands.
type ReplicaSetWorker struct {
	WorkerDefaults[ReplicaSetArgs]
	DB  *db.DB
	Log *slog.Logger
}

func (ReplicaSetWorker) Kind() string { return KindReplicaSet }

func (w ReplicaSetWorker) Work(ctx context.Context, _ *river.Job[ReplicaSetArgs]) error {
	what, err := replicaset.Check(ctx, w.DB)
	replicaset.LogChange(ctx, w.Log, what)
	return err
}
