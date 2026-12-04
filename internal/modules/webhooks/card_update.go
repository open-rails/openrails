package webhooks

import (
	"context"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
)

// KindNMICardUpdate is NMICardUpdateArgs' River kind.
const KindNMICardUpdate = "openrails.nmi_card_update"

// NMICardUpdateArgs is one vault an Account Updater summary named, read for
// the details NMI now holds of the cards OpenRails stores on it.
type NMICardUpdateArgs struct {
	MerchantID uuid.UUID `json:"merchant_id"`
	PSPID      uuid.UUID `json:"psp_id"`
	Vault      string    `json:"vault"`
	// Notice is the summary's event id, for the log.
	Notice string `json:"notice"`
}

func (NMICardUpdateArgs) Kind() string { return KindNMICardUpdate }

// InsertOpts collapses a redelivered summary's reads of one vault.
func (NMICardUpdateArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: "billing", MaxAttempts: 10, UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: []rivertype.JobState{
		rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRunning, rivertype.JobStateRetryable, rivertype.JobStateScheduled,
	}}}
}

// NMICardUpdateApplier applies one queued NMI Account Updater vault read.
type NMICardUpdateApplier interface {
	Apply(ctx context.Context, args NMICardUpdateArgs) error
}
