package checkout

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/cardguard"
)

func TestDirectCardFingerprintsDistinguishCardsAndTerms(t *testing.T) {
	visa, err := cardguard.NewCard("4000000000000366", 12, 2035, "123")
	require.NoError(t, err)
	defer visa.Zero()

	visaSame, err := cardguard.NewCard("4000000000000366", 12, 2035, "123")
	require.NoError(t, err)
	defer visaSame.Zero()

	visaDiffExp, err := cardguard.NewCard("4000000000000366", 11, 2036, "123")
	require.NoError(t, err)
	defer visaDiffExp.Zero()

	amex, err := cardguard.NewCard("378282246310005", 12, 2035, "8473")
	require.NoError(t, err)
	defer amex.Zero()

	id := uuid.New()
	psp := uuid.New()
	yes, no := true, false

	base := InvoicePayInput{
		Key: "pay:idem-1",
		Card: &InvoiceCard{
			Card:     visa,
			PSPID:    psp,
			Reusable: &yes,
		},
	}
	same := InvoicePayInput{
		Key: "pay:idem-1",
		Card: &InvoiceCard{
			Card:     visaSame,
			PSPID:    psp,
			Reusable: &yes,
		},
	}
	diffCard := InvoicePayInput{
		Key: "pay:idem-1",
		Card: &InvoiceCard{
			Card:     amex,
			PSPID:    psp,
			Reusable: &yes,
		},
	}
	diffExp := InvoicePayInput{
		Key: "pay:idem-1",
		Card: &InvoiceCard{
			Card:     visaDiffExp,
			PSPID:    psp,
			Reusable: &yes,
		},
	}
	diffReusable := InvoicePayInput{
		Key: "pay:idem-1",
		Card: &InvoiceCard{
			Card:     visa,
			PSPID:    psp,
			Reusable: &no,
		},
	}
	diffKeepDefault := InvoicePayInput{
		Key:         "pay:idem-1",
		KeepDefault: true,
		Card: &InvoiceCard{
			Card:     visa,
			PSPID:    psp,
			Reusable: &yes,
		},
	}

	fpBase := invoiceSaleFingerprint(id, base, base.Key)
	require.Equal(t, fpBase, invoiceSaleFingerprint(id, same, same.Key))
	require.NotEqual(t, fpBase, invoiceSaleFingerprint(id, diffCard, diffCard.Key))
	require.NotEqual(t, fpBase, invoiceSaleFingerprint(id, diffExp, diffExp.Key))
	require.NotEqual(t, fpBase, invoiceSaleFingerprint(id, diffReusable, diffReusable.Key))
	require.NotEqual(t, fpBase, invoiceSaleFingerprint(id, diffKeepDefault, diffKeepDefault.Key))

	csBase, err := checkoutCardFingerprint(id, base)
	require.NoError(t, err)
	csSame, err := checkoutCardFingerprint(id, same)
	require.NoError(t, err)
	csDiffCard, err := checkoutCardFingerprint(id, diffCard)
	require.NoError(t, err)
	csDiffExp, err := checkoutCardFingerprint(id, diffExp)
	require.NoError(t, err)
	csDiffReusable, err := checkoutCardFingerprint(id, diffReusable)
	require.NoError(t, err)
	csDiffKeepDefault, err := checkoutCardFingerprint(id, diffKeepDefault)
	require.NoError(t, err)

	require.Equal(t, csBase, csSame)
	require.NotEqual(t, csBase, csDiffCard)
	require.NotEqual(t, csBase, csDiffExp)
	require.NotEqual(t, csBase, csDiffReusable)
	require.NotEqual(t, csBase, csDiffKeepDefault)
}
