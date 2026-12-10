package nmi

import (
	"context"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/providerposture"
)

type postureProofs struct{ db *db.DB }

// NewPostureProofs stores NMI's live posture proof on its PSP.
func NewPostureProofs(database *db.DB) nmiint.PostureProofs {
	return postureProofs{db: database}
}

func (p postureProofs) Proven(ctx context.Context, key providerposture.Key) (bool, error) {
	ctx = merchant.WithID(ctx, billing.MerchantID(key.MerchantID))
	var proven bool
	err := p.db.RunInMerchantConn(ctx, func(ctx context.Context) error {
		var err error
		proven, err = p.db.Gen(ctx).HasPSPLivePostureProof(ctx, gen.HasPSPLivePostureProofParams{
			MerchantID: key.MerchantID, ID: key.PSPID, Digest: key.Digest(),
		})
		return err
	})
	return proven, err
}

func (p postureProofs) Record(ctx context.Context, key providerposture.Key, live bool) error {
	ctx = merchant.WithID(ctx, billing.MerchantID(key.MerchantID))
	return p.db.RunInMerchantConn(ctx, func(ctx context.Context) error {
		q, digest := p.db.Gen(ctx), key.Digest()
		if live {
			return q.SetPSPLivePostureProof(ctx, gen.SetPSPLivePostureProofParams{MerchantID: key.MerchantID, ID: key.PSPID, Digest: digest})
		}
		return q.ClearPSPLivePostureProof(ctx, gen.ClearPSPLivePostureProofParams{MerchantID: key.MerchantID, ID: key.PSPID, Digest: digest})
	})
}
