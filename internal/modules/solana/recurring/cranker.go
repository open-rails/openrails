package recurring

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"

	solanago "github.com/gagliardetto/solana-go"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/controls"
	solanaint "github.com/open-rails/openrails/internal/integrations/solana"
	"github.com/open-rails/openrails/internal/merchant"
)

// ErrNoCranker: the deployment lists no Solana cranker, so Solana rebilling
// is off. One-time Solana payments still work.
var ErrNoCranker = errors.New("solana rebilling is off: this deployment lists no solana.crankers")

// ErrWritesReadOnly: no cranker signs for a merchant whose provider writes
// are readonly, or for a request naming no merchant: a cranker's signature
// moves money on chain.
var ErrWritesReadOnly = errors.New("the merchant's provider writes are readonly: no Solana cranker signs for it")

// ErrUnheldPlan: no listed cranker holds the key that owns the plan, so its
// renewals cannot be pulled.
var ErrUnheldPlan = errors.New("no listed Solana cranker owns the plan, so its renewals cannot be pulled")

// Cranker is one listed cranker.
type Cranker struct {
	// Name names it without its secret (billing.SolanaCrankerConfig.Name).
	Name   string
	Signer solanaint.Signer
}

// Crankers are the deployment's listed crankers in order, each known by the
// key it holds now. The first publishes new plans; each pulls the plans its
// key owns. A plan's owner is fixed when it is published: a cranker whose key
// changed (a rotated Transit key) owns none of the plans the old key did, so
// they wait until a listed cranker holds that key again.
//
// The underlying slice is stored atomically so live deployment configuration
// reloads can swap crankers without restarting the process.
type Crankers struct {
	list atomic.Pointer[[]*cranker]
}

// NewCrankers lists crankers. Each signs only for the merchant its context
// names while postures says that merchant writes; without postures none
// signs.
func NewCrankers(postures controls.Reader, crankers ...Cranker) *Crankers {
	c := &Crankers{}
	items := make([]*cranker, 0, len(crankers))
	for _, k := range crankers {
		items = append(items, &cranker{name: k.Name, signer: k.Signer, postures: postures})
	}
	c.list.Store(&items)
	return c
}

// Replace atomically swaps c's cranker list with next's (or clears it when
// next is nil).
func (c *Crankers) Replace(next *Crankers) {
	if c == nil {
		return
	}
	if next == nil {
		empty := []*cranker{}
		c.list.Store(&empty)
		return
	}
	items := next.snapshot()
	copied := append([]*cranker(nil), items...)
	c.list.Store(&copied)
}

func (c *Crankers) snapshot() []*cranker {
	if c == nil {
		return nil
	}
	p := c.list.Load()
	if p == nil {
		return nil
	}
	return *p
}

// BuildCrankers builds the configured crankers; none when none is listed.
func BuildCrankers(cfgs []billing.SolanaCrankerConfig, transit solanaint.TransitClient, postures controls.Reader) (*Crankers, error) {
	crankers := make([]Cranker, 0, len(cfgs))
	for i, cfg := range cfgs {
		var signer solanaint.Signer
		switch strings.TrimSpace(cfg.Mode) {
		case config.CrankerVaultTransit:
			if transit == nil {
				return nil, fmt.Errorf("solana.crankers[%d]: vault_transit needs Vault Transit", i)
			}
			signer = solanaint.NewTransitSigner(transit, strings.TrimSpace(cfg.Key), 0)
		case config.CrankerLocalKeypair:
			key, err := solanago.PrivateKeyFromBase58(strings.TrimSpace(cfg.PrivateKey))
			if err != nil {
				return nil, fmt.Errorf("solana.crankers[%d].private_key is not a base58 Solana keypair", i)
			}
			signer = solanaint.NewKeypairSigner(key)
		default:
			return nil, fmt.Errorf("solana.crankers[%d].mode must be %s or %s", i, config.CrankerVaultTransit, config.CrankerLocalKeypair)
		}
		crankers = append(crankers, Cranker{Name: config.SolanaCrankerName(cfg), Signer: signer})
	}
	return NewCrankers(postures, crankers...), nil
}

// Len is how many crankers are listed.
func (c *Crankers) Len() int {
	return len(c.snapshot())
}

// Publisher is the first cranker: the one new plans are published by.
func (c *Crankers) Publisher(ctx context.Context) (solanaint.Signer, solanago.PublicKey, error) {
	list := c.snapshot()
	if len(list) == 0 {
		return nil, solanago.PublicKey{}, ErrNoCranker
	}
	key, err := list[0].PublicKey(ctx)
	if err != nil {
		return nil, solanago.PublicKey{}, err
	}
	return list[0], key, nil
}

// Owner is the listed cranker holding owner's key now. ErrUnheldPlan when
// every cranker answered and none does; a cranker that cannot answer is
// reported instead, since it may be the owner.
func (c *Crankers) Owner(ctx context.Context, owner solanago.PublicKey) (solanaint.Signer, error) {
	list := c.snapshot()
	if len(list) == 0 {
		return nil, ErrNoCranker
	}
	var errs []error
	for _, k := range list {
		key, err := k.PublicKey(ctx)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if key.Equals(owner) {
			return k, nil
		}
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return nil, fmt.Errorf("%w (owner %s)", ErrUnheldPlan, owner)
}

// Keys are the keys of the crankers that answer, with what the others said.
func (c *Crankers) Keys(ctx context.Context) ([]solanago.PublicKey, error) {
	list := c.snapshot()
	if len(list) == 0 {
		return nil, nil
	}
	var keys []solanago.PublicKey
	var errs []error
	for _, k := range list {
		key, err := k.PublicKey(ctx)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		keys = append(keys, key)
	}
	return keys, errors.Join(errs...)
}

// cranker signs, as the key its signer holds now, only for a merchant whose
// writes are not readonly.
type cranker struct {
	name     string
	signer   solanaint.Signer
	postures controls.Reader
}

func (p *cranker) PublicKey(ctx context.Context) (solanago.PublicKey, error) {
	key, err := p.signer.PublicKey(ctx)
	if err != nil {
		return solanago.PublicKey{}, fmt.Errorf("solana cranker %s: %w", p.name, err)
	}
	return key, nil
}

func (p *cranker) SignMessage(ctx context.Context, message []byte) (solanago.Signature, error) {
	mid, named := merchant.FromContext(ctx)
	if !named || mid.IsZero() || p.postures == nil {
		return solanago.Signature{}, ErrWritesReadOnly
	}
	if posture := p.postures.Posture(ctx, mid.UUID()); posture.ReadOnly() {
		return solanago.Signature{}, fmt.Errorf("%w: %s", ErrWritesReadOnly, posture.Reason)
	}
	key, err := p.PublicKey(ctx)
	if err != nil {
		return solanago.Signature{}, err
	}
	sig, err := p.signer.SignMessage(ctx, message)
	if err != nil {
		return solanago.Signature{}, err
	}
	// A key rotated since it was read signs as another key: that signature is
	// never handed out.
	if !sig.Verify(key, message) {
		return solanago.Signature{}, fmt.Errorf("%w: solana cranker %s no longer signs as %s", ErrUnheldPlan, p.name, key)
	}
	return sig, nil
}

// Treasury is the address the merchant's Solana PSP is paid into: every
// plan's only destination.
type Treasury func(ctx context.Context, merchantID billing.MerchantID) (solanago.PublicKey, error)

// planPaysInto refuses a plan whose destinations do not name treasury. A plan
// naming none (published before treasuries) pays wherever its owner pulls.
func planPaysInto(plan solanago.PublicKey, destinations [4]solanago.PublicKey, treasury solanago.PublicKey) error {
	named := false
	for _, d := range destinations {
		if d.IsZero() {
			continue
		}
		if d.Equals(treasury) {
			return nil
		}
		named = true
	}
	if !named {
		return nil
	}
	return fmt.Errorf("recurring: plan %s pays into %s, not the merchant's treasury %s; a plan's destination is immutable, so a new treasury takes new prices", plan, destinations[0], treasury)
}
