package guide

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
)

// RentMachine bills a customer by the hour while a machine runs.
func RentMachine(ctx context.Context, shop *openrails.Client, customer billing.CustomerID, machine string) (func(context.Context) error, error) {
	// guide:running-charge
	_, err := shop.StartRunningCharge(ctx, billing.StartRunningChargeParams{
		Reference:     "machine-" + machine, // the identity: a retry with the same terms answers the same charge
		CustomerID:    customer,
		Currency:      "USD",
		RatePerHour:   1_200_000, // $1.20 an hour, accrued per second
		MinimumAmount: 1_200_000, // refused (402) unless an hour is covered
	})
	if err != nil {
		return nil, err
	}
	stop := func(ctx context.Context) error {
		_, err := shop.StopRunningCharge(ctx, "machine-"+machine, billing.StopRunningChargeParams{})
		return err
	}
	// guide:end
	return stop, nil
}

// CastVote spends one of the customer's weekly votes exactly (the
// catalog-allowances.yaml allowance), and gives it back if the vote fails.
func CastVote(ctx context.Context, bill *openrails.Client, idempotencyKey string, customer billing.CustomerID, gallery string,
	castVote func(context.Context, billing.CustomerID, string) error, showVotesLeft func(int64, *time.Time)) error {
	// guide:allowance-consume
	vote, err := bill.Consume(ctx, idempotencyKey, billing.ConsumeParams{CustomerID: customer, Meter: "translation-votes"})
	if err != nil {
		return err
	}
	if vote.Refusal != nil {
		return errNoVotesLeft(vote.Refusal.ResetsAt) // limit_reached until the line resets, or allowance_not_granted
	}
	if err := castVote(ctx, customer, gallery); err != nil {
		_, _ = bill.ReleaseConsumption(ctx, vote.ID)
		return err
	}
	for _, line := range vote.Limits { // the customer's line on the meter, after this vote
		if line.Meter == "translation-votes" {
			showVotesLeft(line.Remaining, line.ResetsAt)
		}
	}
	return nil
	// guide:end
}

// errNoVotesLeft is a refused vote: when the votes come back, if they do.
func errNoVotesLeft(resets *time.Time) error {
	if resets == nil {
		return errors.New("no votes left")
	}
	return fmt.Errorf("no votes left until %s", resets.Format(time.RFC1123))
}
