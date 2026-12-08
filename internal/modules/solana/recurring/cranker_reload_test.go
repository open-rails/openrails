package recurring

import (
	"errors"
	"sync"
	"testing"

	solanago "github.com/gagliardetto/solana-go"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
)

func TestCrankersAtomicHotReload(t *testing.T) {
	crankers := NewCrankers(nil)
	submitter := NewSignerSubmitter(crankers, nil)
	prep := NewPrepareSubscribeService(nil, submitter, nil, nil)

	if crankers.Len() != 0 || prep.HasCrankers() {
		t.Fatal("expected initial cranker set to be empty and disarmed")
	}
	if _, _, err := crankers.Publisher(t.Context()); !errors.Is(err, ErrNoCranker) {
		t.Fatalf("expected ErrNoCranker, got %v", err)
	}

	k1, err := solanago.NewRandomPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	k2, err := solanago.NewRandomPrivateKey()
	if err != nil {
		t.Fatal(err)
	}

	next, err := BuildCrankers(billing.SolanaConfig{
		Crankers: []billing.SolanaCrankerConfig{
			{Mode: config.CrankerLocalKeypair, PrivateKey: k1.String()},
		},
	}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	crankers.Replace(next)

	if crankers.Len() != 1 || !prep.HasCrankers() {
		t.Fatal("expected crankers to be armed immediately after Replace")
	}
	_, pub, err := crankers.Publisher(t.Context())
	if err != nil || !pub.Equals(k1.PublicKey()) {
		t.Fatalf("publisher = %s (%v), want %s", pub, err, k1.PublicKey())
	}

	// Concurrent Replace + Publisher/Owner/Len under -race.
	next2, err := BuildCrankers(billing.SolanaConfig{
		Crankers: []billing.SolanaCrankerConfig{
			{Mode: config.CrankerLocalKeypair, PrivateKey: k2.String()},
			{Mode: config.CrankerLocalKeypair, PrivateKey: k1.String()},
		},
	}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				if id%2 == 0 {
					if j%2 == 0 {
						crankers.Replace(next)
					} else {
						crankers.Replace(next2)
					}
				} else {
					_ = crankers.Len()
					_, _, _ = crankers.Publisher(t.Context())
					_, _ = crankers.Owner(t.Context(), k1.PublicKey())
					_, _ = crankers.Keys(t.Context())
				}
			}
		}(i)
	}
	wg.Wait()
}
