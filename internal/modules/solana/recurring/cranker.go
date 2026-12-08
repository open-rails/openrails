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

// ErrNoCranker: the deployment lists no Solana owner or cranker, so Solana
// rebilling is off. One-time Solana payments still work.
var ErrNoCranker = errors.New("solana rebilling is off: this deployment lists no solana.crankers")

// ErrWritesReadOnly: no cranker signs for a merchant whose provider writes
// are readonly, or for a request naming no merchant: a cranker's signature
// moves money on chain.
var ErrWritesReadOnly = errors.New("the merchant's provider writes are readonly: no Solana cranker signs for it")

// ErrUnheldPlan: no listed owner or whitelisted puller holds a key authorized
// for the plan, so its renewals cannot be pulled.
var ErrUnheldPlan = errors.New("no listed Solana cranker is authorized for the plan, so its renewals cannot be pulled")

// MaxPlanPullers is the fixed on-chain Pullers[4] slot count in the
// Subscriptions Delegation Program (De1egAFMkMWZSN5rYXRj9CAdheBamobVNubTsi9avR44).
const MaxPlanPullers = 4

// Cranker is one listed Solana signer (plan owner or hot puller).
type Cranker struct {
	// Name names it without its secret (config.SolanaCrankerName).
	Name   string
	Signer solanaint.Signer
}

type crankerSet struct {
	owners  []*cranker
	pullers []*cranker
}

// Crankers are the deployment's listed Solana plan owners (solana.owners) and
// hot pullers (solana.crankers), each known by the public key it holds now.
//
// The first owner (or first puller when no owner is configured) owns newly
// published plans (create_plan) and signs update_plan to rotate Pullers[4].
// Hot pullers are whitelisted into Pullers[0..3] at create_plan and updated via
// update_plan, and sign day-to-day transfer_subscription pulls. A plan's owner
// can always pull its own plans even when Pullers[4] is empty.
//
// The underlying set is stored atomically so live deployment configuration
// reloads can swap keys without restarting the process.
type Crankers struct {
	set atomic.Pointer[crankerSet]
}

// NewCrankers lists crankers (with no separate owners: the first publishes new
// plans). Each signs only for the merchant its context names while postures
// says that merchant writes; without postures none signs.
func NewCrankers(postures controls.Reader, crankers ...Cranker) *Crankers {
	return NewCrankersWithOwners(postures, nil, crankers)
}

// NewCrankersWithOwners lists separate plan authority owners and hot puller
// crankers.
func NewCrankersWithOwners(postures controls.Reader, owners, pullers []Cranker) *Crankers {
	c := &Crankers{}
	wrap := func(in []Cranker) []*cranker {
		items := make([]*cranker, 0, len(in))
		for _, k := range in {
			items = append(items, &cranker{name: k.Name, signer: k.Signer, postures: postures})
		}
		return items
	}
	c.set.Store(&crankerSet{owners: wrap(owners), pullers: wrap(pullers)})
	return c
}

// Replace atomically swaps c's owner and puller sets with next's (or clears
// them when next is nil).
func (c *Crankers) Replace(next *Crankers) {
	if c == nil {
		return
	}
	if next == nil {
		c.set.Store(&crankerSet{})
		return
	}
	s := next.snapshot()
	c.set.Store(&crankerSet{
		owners:  append([]*cranker(nil), s.owners...),
		pullers: append([]*cranker(nil), s.pullers...),
	})
}

func (c *Crankers) snapshot() crankerSet {
	if c == nil {
		return crankerSet{}
	}
	p := c.set.Load()
	if p == nil {
		return crankerSet{}
	}
	return *p
}

// BuildCrankers builds the configured Solana plan owners and hot pullers;
// empty when neither is listed.
func BuildCrankers(cfg billing.SolanaConfig, transit solanaint.TransitClient, postures controls.Reader) (*Crankers, error) {
	owners, err := buildSignerList("solana.owners", cfg.Owners, transit)
	if err != nil {
		return nil, err
	}
	pullers, err := buildSignerList("solana.crankers", cfg.Crankers, transit)
	if err != nil {
		return nil, err
	}
	return NewCrankersWithOwners(postures, owners, pullers), nil
}

func buildSignerList(prefix string, cfgs []billing.SolanaCrankerConfig, transit solanaint.TransitClient) ([]Cranker, error) {
	out := make([]Cranker, 0, len(cfgs))
	for i, cfg := range cfgs {
		var signer solanaint.Signer
		switch strings.TrimSpace(cfg.Mode) {
		case config.CrankerVaultTransit:
			if transit == nil {
				return nil, fmt.Errorf("%s[%d]: vault_transit needs Vault Transit", prefix, i)
			}
			signer = solanaint.NewTransitSigner(transit, strings.TrimSpace(cfg.Key), 0)
		case config.CrankerLocalKeypair:
			key, err := solanago.PrivateKeyFromBase58(strings.TrimSpace(cfg.PrivateKey))
			if err != nil {
				return nil, fmt.Errorf("%s[%d].private_key is not a base58 Solana keypair", prefix, i)
			}
			signer = solanaint.NewKeypairSigner(key)
		default:
			return nil, fmt.Errorf("%s[%d].mode must be %s or %s", prefix, i, config.CrankerVaultTransit, config.CrankerLocalKeypair)
		}
		out = append(out, Cranker{Name: config.SolanaCrankerName(cfg), Signer: signer})
	}
	return out, nil
}

// Len is how many Solana signers (owners and pullers) are listed.
func (c *Crankers) Len() int {
	s := c.snapshot()
	return len(s.owners) + len(s.pullers)
}

// Publisher is the key new plans are published by: the first listed owner, or
// the first listed cranker when no owner is configured.
func (c *Crankers) Publisher(ctx context.Context) (solanaint.Signer, solanago.PublicKey, error) {
	s := c.snapshot()
	var pub *cranker
	switch {
	case len(s.owners) > 0:
		pub = s.owners[0]
	case len(s.pullers) > 0:
		pub = s.pullers[0]
	default:
		return nil, solanago.PublicKey{}, ErrNoCranker
	}
	key, err := pub.PublicKey(ctx)
	if err != nil {
		return nil, solanago.PublicKey{}, err
	}
	return pub, key, nil
}

// DesiredPullers returns the canonical Pullers[4] whitelist to set on a plan
// owned by owner: the deployment's configured solana.crankers keys in order,
// deduplicated and excluding owner itself (the on-chain program always allows
// Plan.Owner to pull without consuming a Pullers slot). Refuses more than 4
// distinct non-owner pullers.
func (c *Crankers) DesiredPullers(ctx context.Context, owner solanago.PublicKey) ([4]solanago.PublicKey, error) {
	s := c.snapshot()
	var out [4]solanago.PublicKey
	var seen []solanago.PublicKey
	for _, k := range s.pullers {
		key, err := k.PublicKey(ctx)
		if err != nil {
			return out, err
		}
		if key.IsZero() || key.Equals(owner) {
			continue
		}
		dup := false
		for _, prev := range seen {
			if prev.Equals(key) {
				dup = true
				break
			}
		}
		if dup {
			continue
		}
		if len(seen) >= MaxPlanPullers {
			return out, fmt.Errorf("solana.crankers lists more than %d distinct puller keys; the on-chain Plan.Pullers array holds at most %d", MaxPlanPullers, MaxPlanPullers)
		}
		out[len(seen)] = key
		seen = append(seen, key)
	}
	return out, nil
}

// Owner is the listed signer (owner or cranker) holding key now.
// ErrUnheldPlan when every configured signer answered and none does; a signer
// that cannot answer is reported instead, since it may be the key.
func (c *Crankers) Owner(ctx context.Context, owner solanago.PublicKey) (solanaint.Signer, error) {
	s := c.snapshot()
	if len(s.owners) == 0 && len(s.pullers) == 0 {
		return nil, ErrNoCranker
	}
	var errs []error
	for _, group := range [][]*cranker{s.owners, s.pullers} {
		for _, k := range group {
			key, err := k.PublicKey(ctx)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if key.Equals(owner) {
				return k, nil
			}
		}
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return nil, fmt.Errorf("%w (owner %s)", ErrUnheldPlan, owner)
}

// Puller returns the preferred configured signer authorized to pull a plan
// whose on-chain owner is owner and whose Pullers[4] whitelist is
// onChainPullers. Hot pullers listed in solana.crankers and present in
// onChainPullers are chosen first, followed by a cranker matching owner, then
// an explicit owner key matching owner (for legacy plans with empty Pullers).
func (c *Crankers) Puller(ctx context.Context, owner solanago.PublicKey, onChainPullers [4]solanago.PublicKey) (solanaint.Signer, solanago.PublicKey, error) {
	s := c.snapshot()
	if len(s.owners) == 0 && len(s.pullers) == 0 {
		return nil, solanago.PublicKey{}, ErrNoCranker
	}
	isWhitelisted := func(key solanago.PublicKey) bool {
		if key.IsZero() {
			return false
		}
		for _, p := range onChainPullers {
			if !p.IsZero() && p.Equals(key) {
				return true
			}
		}
		return false
	}
	var errs []error
	var ownerInPullers *cranker
	for _, k := range s.pullers {
		key, err := k.PublicKey(ctx)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if isWhitelisted(key) {
			return k, key, nil
		}
		if ownerInPullers == nil && key.Equals(owner) {
			ownerInPullers = k
		}
	}
	if ownerInPullers != nil {
		return ownerInPullers, owner, nil
	}
	for _, k := range s.owners {
		key, err := k.PublicKey(ctx)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if key.Equals(owner) {
			return k, key, nil
		}
	}
	if len(errs) > 0 {
		return nil, solanago.PublicKey{}, errors.Join(errs...)
	}
	return nil, solanago.PublicKey{}, fmt.Errorf("%w (owner %s)", ErrUnheldPlan, owner)
}

// Keys are the deduplicated public keys of every listed owner and cranker that
// answers, with what the others said.
func (c *Crankers) Keys(ctx context.Context) ([]solanago.PublicKey, error) {
	s := c.snapshot()
	if len(s.owners) == 0 && len(s.pullers) == 0 {
		return nil, nil
	}
	var keys []solanago.PublicKey
	var errs []error
	add := func(list []*cranker) {
		for _, k := range list {
			key, err := k.PublicKey(ctx)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			dup := false
			for _, existing := range keys {
				if existing.Equals(key) {
					dup = true
					break
				}
			}
			if !dup {
				keys = append(keys, key)
			}
		}
	}
	add(s.owners)
	add(s.pullers)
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
