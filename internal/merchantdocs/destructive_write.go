package merchantdocs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/history"
	"github.com/open-rails/openrails/internal/logx"
)

// SetDestructiveAdmissions binds the shared admission owner and the stable
// Vault fingerprint key. Configuration credentials are never unkeyed hashes.
func (c *Cache) SetDestructiveAdmissions(a *destructive.Admissions, key []byte) error {
	if a == nil || len(key) != 32 {
		return errors.New("configuration admission and stable fingerprint key are required")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.admissions = a
	c.fingerprintKey = append([]byte(nil), key...)
	return nil
}

type configurationOriginKey struct{}

// WithAutonomousWrites is only for explicitly named startup/reconciliation
// code. Admission rejects a verified staff/host identity on this path.
func WithAutonomousWrites(ctx context.Context, source string) context.Context {
	return context.WithValue(ctx, configurationOriginKey{}, source)
}

type configurationEditKey struct{}
type configurationEdit struct {
	digest   string
	action   *destructive.Action
	noEffect bool
	retryCAS bool
	owner    bool // only the caller that started the action may release it after a CAS miss
}

// BeginEdit preserves one logical request through known CAS races. Its terms
// live only for this call and are immediately reduced to a keyed digest. The
// returned cleanup releases only a positively known no-effect reservation.
func (c *Cache) BeginEdit(ctx context.Context, terms any) (context.Context, func(), error) {
	c.mu.Lock()
	key := append([]byte(nil), c.fingerprintKey...)
	admissions := c.admissions
	c.mu.Unlock()
	digest, err := configurationFingerprint(key, terms)
	if err != nil {
		return ctx, nil, err
	}
	edit := &configurationEdit{digest: digest, noEffect: true}
	return context.WithValue(ctx, configurationEditKey{}, edit), func() {
		if edit.action == nil || !edit.owner || !edit.noEffect || admissions == nil {
			return
		}
		finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if err := admissions.Finish(finish, edit.action.MerchantID, edit.action.ID, destructive.OutcomeNoEffect, ""); err != nil {
			c.Log.WarnContext(ctx, "configuration edit: retaining reservation after no-effect finalization failure", logx.Err(err))
		}
	}, nil
}

// ErrWriteUncertain keeps a lost-response write reserved until source readback
// can prove its result. It never rebases an uncertain write onto a newer CAS.
var ErrWriteUncertain = errors.New("configuration write outcome is uncertain; reconcile its original revision before another edit")

// documentValue is document name as the source holds it, with its
// revision; one that does not decode has none but its revision.
func documentValue(set Set, name string) (any, int64) {
	if name == MessagesDoc {
		if !set.HasMessages {
			return nil, set.RefusedRevisions[name]
		}
		return set.Messages.Value, set.Messages.Revision
	}
	if name == MerchantDoc {
		if !set.HasMerchant {
			return nil, set.RefusedRevisions[name]
		}
		return set.Merchant.Value, set.Merchant.Revision
	}
	if tpKey, ok := ParseTaxProviderDoc(name); ok {
		if d, ok := set.TaxProviders[tpKey]; ok {
			return d.Value, d.Revision
		}
		return nil, set.RefusedRevisions[name]
	}
	if spKey, ok := ParseShippingProviderDoc(name); ok {
		if d, ok := set.ShippingProviders[spKey]; ok {
			return d.Value, d.Revision
		}
		return nil, set.RefusedRevisions[name]
	}
	psp, custodian := ParseDoc(name)
	if psp != "" {
		if d, ok := set.PSPs[psp]; ok {
			return d.Value, d.Revision
		}
		return nil, set.RefusedRevisions[name]
	}
	if d, ok := set.Custodians[custodian]; ok {
		return d.Value, d.Revision
	}
	return nil, set.RefusedRevisions[name]
}

func configurationRevision(key string) (int64, error) {
	// Keys have the source revision before the first attempted write. Targets and
	// request digests remain separate fields in the audit.
	n, _, ok := strings.Cut(key, ":")
	if !ok {
		return 0, ErrWriteUncertain
	}
	return strconv.ParseInt(n, 10, 64)
}

// admittedWrite writes next as document name at revision cas: write is the
// source write, given a context bounded by sourceWait.
func (c *Cache) admittedWrite(ctx context.Context, id billing.MerchantID, name string, next any, cas int64, write func(context.Context) (int64, error)) (WriteResult, error) {
	return c.admittedWriteWithRollback(ctx, id, name, next, cas, write, nil)
}

func (c *Cache) admittedWriteWithRollback(ctx context.Context, id billing.MerchantID, name string, next any, cas int64, write func(context.Context) (int64, error), rollback func(WriteResult) bool) (WriteResult, error) {
	if !c.Writable() {
		return WriteResult{}, ErrReadOnly
	}
	if err := c.held(); err != nil {
		return WriteResult{}, err
	}
	c.mu.Lock()
	admissions := c.admissions
	key := append([]byte(nil), c.fingerprintKey...)
	c.mu.Unlock()
	edit, _ := ctx.Value(configurationEditKey{}).(*configurationEdit)
	if edit == nil {
		terms := next
		if terms == nil {
			terms = struct{ Delete string }{name}
		}
		ctx, finish, err := c.BeginEdit(ctx, terms)
		if err != nil {
			return WriteResult{}, err
		}
		defer finish()
		return c.admittedWriteWithRollback(ctx, id, name, next, cas, write, rollback)
	}
	digest := edit.digest
	if psp, _ := ParseDoc(name); psp != "" && admissions != nil {
		generation, err := admissions.ConfigurationDeleteGeneration(ctx, id, name)
		if err != nil {
			return WriteResult{}, err
		}
		if generation != 0 {
			// Deleting PSP metadata resets its source revision. Keep replays
			// within the generation that admitted them.
			digest, err = configurationFingerprint(key, struct {
				Generation int64
				Request    string
			}{generation, edit.digest})
			if err != nil {
				return WriteResult{}, err
			}
		}
	}
	// Read the durable source, never an old cached value, before deciding this is
	// cosmetic, a replay, or a new admission.
	before, err := waitOnSource(ctx, func(ctx context.Context) (Set, error) { return c.source.Load(ctx, id) })
	if err != nil {
		return WriteResult{}, err
	}
	current, revision := documentValue(before, name)
	finishWrite := func(outcome destructive.Outcome, result string) {
		finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if err := admissions.Finish(finish, id.UUID(), edit.action.ID, outcome, result); err != nil {
			c.Log.WarnContext(ctx, "configuration edit: recording the write outcome failed", logx.Err(err), "merchant_id", id.String(), "action_id", edit.action.ID)
		}
	}
	var evidence string
	var repeat bool // a started delete repeated at its admitted revision keeps its recorded evidence
	var writtenRevision int64
	var attempted, acknowledged bool
	put := func() error {
		err := c.recorded(ctx, id, name, before, next, func() (int64, error) {
			if evidence != "" && !repeat {
				if err := admissions.RememberConfigurationAttempt(ctx, *edit.action, evidence); err != nil {
					return 0, err
				}
			}
			attempted = true
			var err error
			writtenRevision, err = waitOnSource(ctx, write)
			acknowledged = err == nil
			if evidence != "" && !repeat && errors.Is(err, ErrRevisionMismatch) {
				if clearErr := admissions.RememberConfigurationAttempt(ctx, *edit.action, ""); clearErr != nil {
					return 0, clearErr
				}
			}
			return writtenRevision, err
		})
		if acknowledged && err != nil {
			c.Log.WarnContext(ctx, "configuration edit: recording an acknowledged write failed", logx.Err(err))
		}
		return err
	}
	changes, err := configurationChanges(key, name, current, next)
	if err != nil {
		return WriteResult{}, err
	}
	actor, actorErr := destructive.ActorFromContext(ctx)
	origin, _ := ctx.Value(configurationOriginKey{}).(string)
	if origin != "" {
		if actorErr == nil {
			return WriteResult{}, errors.New("verified configuration command cannot become autonomous")
		}
		actor = destructive.Actor{Issuer: "openrails:automation", ID: origin}
		actorErr = nil
	}
	if admissions != nil && actorErr == nil && edit.action == nil {
		pending, found, err := admissions.FindPending(ctx, id.UUID(), name, actor, digest)
		if err != nil {
			return WriteResult{}, err
		}
		if found {
			edit.action = &pending
		}
	}
	if admissions != nil && !edit.retryCAS {
		pending, err := admissions.HasConfigurationAttempts(ctx, id.UUID(), name)
		if err != nil {
			return WriteResult{}, err
		}
		if pending || edit.action != nil && edit.action.Result != "" {
			set, err := c.Reload(ctx, id)
			if err != nil {
				return WriteResult{}, err
			}
			if edit.action != nil {
				action, err := admissions.GetAction(ctx, id.UUID(), edit.action.ID)
				if err != nil {
					return WriteResult{}, err
				}
				switch action.State {
				case destructive.StateSucceeded:
					var written int64
					if action.Result != "deleted" {
						written, err = strconv.ParseInt(strings.TrimPrefix(action.Result, "revision:"), 10, 64)
						if err != nil {
							return WriteResult{}, err
						}
					}
					return writeResult(set, name, written), nil
				case destructive.StateNoEffect:
					return WriteResult{}, ErrRevisionMismatch
				default:
					// A delete whose document is still at its admitted
					// revision is repeated below; any other attempt stays
					// uncertain until its version proves it.
					original, err := configurationRevision(action.Key)
					if err != nil {
						return WriteResult{}, err
					}
					if next != nil || revision != original {
						return WriteResult{}, ErrWriteUncertain
					}
					edit.action = &action
				}
			}
		}
	}
	// Cosmetic writes and exact no-ops never borrow a destructive reservation.
	// Look up a prior unresolved request first so readback can finish it.
	if len(changes) == 0 && (edit.action == nil || edit.retryCAS) {
		if revision != cas {
			return WriteResult{}, ErrRevisionMismatch
		}
		if current != nil {
			equal, err := configurationFingerprint(key, current)
			if err != nil {
				return WriteResult{}, err
			}
			desired, err := configurationFingerprint(key, next)
			if err != nil {
				return WriteResult{}, err
			}
			if equal == desired {
				set, err := c.Reload(ctx, id)
				return writeResult(set, name, revision), err
			}
		}
	}
	if len(changes) > 0 || edit.action != nil {
		if admissions == nil {
			return WriteResult{}, errors.New("configuration destructive admission is not wired")
		}
		if actorErr != nil {
			return WriteResult{}, actorErr
		}
	}

	if edit.action != nil && !edit.retryCAS {
		original, err := configurationRevision(edit.action.Key)
		if err != nil {
			return WriteResult{}, err
		}
		if next == nil && revision == original && edit.action.State != destructive.StateReserved {
			// A started delete that left the document at the revision it was
			// admitted at is repeated; it still removes only that revision.
			edit.retryCAS = true
		} else if revision != original || edit.action.State != destructive.StateReserved {
			return WriteResult{}, ErrWriteUncertain
		}
	}
	if revision != cas {
		return WriteResult{}, ErrRevisionMismatch
	}
	if len(changes) == 0 && (edit.action == nil || edit.retryCAS) {
		if err := c.held(); err != nil {
			return WriteResult{}, err
		}
		if err := put(); !acknowledged {
			if attempted && !errors.Is(err, ErrRevisionMismatch) {
				err = errors.Join(ErrWriteUncertain, err)
			}
			return WriteResult{}, err
		}
		return c.readAfterWrite(ctx, id, name, writtenRevision), nil
	}
	candidate, err := configurationFingerprint(key, next)
	if err != nil {
		return WriteResult{}, err
	}
	provenance, err := json.Marshal(struct {
		history.Provenance
		Rollback bool
	}{history.ProvenanceAt(ctx, time.Time{}), rollback != nil})
	if err != nil {
		return WriteResult{}, err
	}
	evidence = configurationResult(next, cas+1) + ":" + candidate + ":" + string(provenance)
	if edit.action == nil {
		command := destructive.Command{MerchantID: id.UUID(), Kind: destructive.ConfigurationChange, Target: name,
			Key: fmt.Sprintf("%d:%s:%s", cas, name, digest), Digest: digest, Units: int64(len(changes)), Actor: actor}
		var action destructive.Action
		if origin != "" {
			action, err = admissions.AdmitAutonomous(ctx, command, origin)
		} else {
			action, err = admissions.Admit(ctx, command)
		}

		if err != nil {
			return WriteResult{}, err
		}
		edit.action = &action
	} else if int64(len(changes)) > edit.action.Units {
		return WriteResult{}, ErrWriteUncertain
	}
	start := admissions.Start
	if edit.retryCAS {
		start = admissions.StartPending
		repeat = edit.action.State == destructive.StateUncertain
		if repeat {
			evidence = edit.action.Result
		}
	}
	action, err := start(ctx, id.UUID(), edit.action.ID)
	if err != nil {
		return WriteResult{}, err
	}
	if action.Replayed && !edit.retryCAS {
		// Only the caller that starts the shared action can attempt its CAS.
		edit.owner = false
		return WriteResult{}, ErrWriteUncertain
	}
	edit.owner = true
	edit.noEffect = false
	edit.retryCAS = false
	putErr := put()
	if acknowledged {
		if putErr != nil {
			finishWrite(destructive.OutcomeUncertain, evidence)
		} else if rollback == nil {
			finishWrite(destructive.OutcomeSucceeded, configurationResult(next, writtenRevision))
		}
		result := c.readAfterWrite(ctx, id, name, writtenRevision)
		if rollback != nil && result.Status == billing.ConfigurationRefused && rollback(result) {
			finishWrite(destructive.OutcomeNoEffect, "")
		} else if rollback != nil && putErr == nil {
			finishWrite(destructive.OutcomeSucceeded, configurationResult(next, writtenRevision))
		}
		return result, nil
	}
	if !attempted || errors.Is(putErr, ErrRevisionMismatch) {
		edit.noEffect = true
		edit.retryCAS = true
		return WriteResult{}, putErr
	}
	finishWrite(destructive.OutcomeUncertain, evidence)
	return WriteResult{}, errors.Join(ErrWriteUncertain, putErr)
}

func configurationResult(next any, revision int64) string {
	if next == nil {
		return "deleted"
	}
	return fmt.Sprintf("revision:%d", revision)
}

// ConfigurationVersion returns the history projection and keyed digest of the exact Vault revision.
func (c *Cache) ConfigurationVersion(ctx context.Context, id billing.MerchantID, name string, revision int64) (Document, string, bool, bool, error) {
	source, ok := c.source.(*VaultSource)
	if !ok {
		return Document{}, "", false, false, ErrWriteUncertain
	}
	value, found, unavailable, err := source.readVersion(ctx, id, name, revision)
	if err != nil || value == nil {
		return Document{}, "", found, unavailable, err
	}
	c.mu.Lock()
	key := c.fingerprintKey
	c.mu.Unlock()
	if len(key) == 0 {
		key, err = source.FingerprintKey(ctx)
		if err != nil {
			return Document{}, "", true, false, err
		}
	}
	digest, err := configurationFingerprint(key, value)
	return DocumentOf(name, value, revision), digest, true, false, err
}

// ConfigurationDeleted reports whether a PSP's version metadata still exists.
func (c *Cache) ConfigurationDeleted(ctx context.Context, id billing.MerchantID, name string) (bool, error) {
	source, ok := c.source.(*VaultSource)
	if !ok {
		return false, nil // only Vault keeps the version metadata that proves it
	}
	meta, err := source.kv.ReadDocumentMetadata(ctx, source.MerchantPath(id)+"/"+name)
	return meta.CurrentVersion == 0, err
}
