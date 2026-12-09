package ccbill

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/open-rails/openrails/internal/db/models"
	ccbillint "github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/railresolve"
)

// errNoDataLink: the CCBill PSP declares no DataLink login, so nothing can be
// read or written at CCBill.
var errNoDataLink = errors.New("no datalink credentials")

// dataLinkForMerchant arms the ctx merchant's CCBill DataLink client from the
// armed rail state; readOnly (the merchant's readonly write posture, or a read)
// writes nothing. Fail closed: an unarmed rail or missing datalink credentials
// (errNoDataLink) error. endpointOverride is a test seam for fake DataLink
// servers.
func dataLinkForMerchant(ctx context.Context, logger *slog.Logger, readOnly bool, src railresolve.Source, endpointOverride string, pacing ccbillint.Pacing) (*ccbillint.DataLinkClient, error) {
	if src == nil {
		return nil, errors.New("ccbill rail resolution is not configured")
	}
	proc, err := src.RailConfig(ctx, string(models.RailCCBill), "")
	if err != nil {
		return nil, err
	}
	c := proc.CCBill
	if c == nil || strings.TrimSpace(c.DataLinkUsername) == "" || strings.TrimSpace(c.DataLinkPassword) == "" {
		return nil, fmt.Errorf("%w: ccbill account %s", errNoDataLink, proc.EffectiveAccountID())
	}
	dl := ccbillint.NewDataLinkClient(logger, c)
	dl.ReadOnly = readOnly
	dl.Pacing = pacing
	if endpointOverride != "" {
		dl.BaseURL = endpointOverride
		dl.LoopbackFixture = true
	}
	return dl, nil
}
