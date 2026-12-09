// Package secretset provides a rotatable secret ring: one active current secret
// plus a bounded list of retiring secrets with individual expiries, safe suffix
// hints, constant-time verification, and per-entry revocation.
package secretset

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/open-rails/openrails/billing"
)

// MaxRetiring bounds how many retiring entries a ring keeps concurrently so
// rapid rotations never grow documents unboundedly.
const MaxRetiring = 10

// ErrEmptySecret refuses rotating an empty or whitespace-only secret value.
var ErrEmptySecret = errors.New("secretset: secret value must not be empty")

// Entry is one secret in a Ring. String, GoString, and LogValue redact Value so
// raw secrets never leak into logs or formatted errors.
type Entry struct {
	ID        string     `json:"id" yaml:"id"`
	Value     string     `json:"value" yaml:"value"`
	Hint      string     `json:"hint" yaml:"hint"`
	CreatedAt time.Time  `json:"created_at" yaml:"created_at"`
	ExpiresAt *time.Time `json:"expires_at,omitempty" yaml:"expires_at,omitempty"`
}

// String formats e with its raw Value redacted.
func (e Entry) String() string {
	if e.ExpiresAt != nil {
		return fmt.Sprintf("Entry{id=%q hint=%q created_at=%s expires_at=%s value=[REDACTED]}",
			e.ID, e.Hint, e.CreatedAt.UTC().Format(time.RFC3339), e.ExpiresAt.UTC().Format(time.RFC3339))
	}
	return fmt.Sprintf("Entry{id=%q hint=%q created_at=%s value=[REDACTED]}",
		e.ID, e.Hint, e.CreatedAt.UTC().Format(time.RFC3339))
}

// GoString formats e for %#v with its raw Value redacted.
func (e Entry) GoString() string { return e.String() }

// LogValue implements slog.LogValuer, omitting Value so structured logs never
// carry raw secret material.
func (e Entry) LogValue() slog.Value {
	attrs := []slog.Attr{
		slog.String("id", e.ID),
		slog.String("hint", e.Hint),
		slog.Time("created_at", e.CreatedAt.UTC()),
	}
	if e.ExpiresAt != nil {
		attrs = append(attrs, slog.Time("expires_at", e.ExpiresAt.UTC()))
	}
	return slog.GroupValue(attrs...)
}

func (e Entry) isUnexpired(now time.Time) bool {
	return e.ExpiresAt != nil && now.UTC().Before(e.ExpiresAt.UTC())
}

func (e Entry) clone() Entry {
	out := e
	if e.ExpiresAt != nil {
		t := e.ExpiresAt.UTC()
		out.ExpiresAt = &t
	}
	return out
}

func (e Entry) summary(includeValue bool) billing.SecretEntry {
	hint := e.Hint
	if hint == "" && e.Value != "" {
		hint = MaskHint(e.Value)
	}
	out := billing.SecretEntry{
		ID:        e.ID,
		Hint:      hint,
		CreatedAt: e.CreatedAt.UTC(),
	}
	if includeValue {
		out.Value = strings.TrimSpace(e.Value)
	}
	if e.ExpiresAt != nil {
		t := e.ExpiresAt.UTC()
		out.ExpiresAt = &t
	}
	return out
}

// Ring holds one active Current secret and a list of Retiring secrets with
// individual expiries.
type Ring struct {
	Current  *Entry  `json:"current,omitempty" yaml:"current,omitempty"`
	Retiring []Entry `json:"retiring,omitempty" yaml:"retiring,omitempty"`
}

// String formats r with all secret values redacted.
func (r Ring) String() string {
	current := "<nil>"
	if r.Current != nil {
		current = r.Current.String()
	}
	return fmt.Sprintf("Ring{current=%s retiring=%d}", current, len(r.Retiring))
}

// GoString formats r for %#v with all secret values redacted.
func (r Ring) GoString() string { return r.String() }

// LogValue implements slog.LogValuer with all secret values redacted.
func (r Ring) LogValue() slog.Value {
	attrs := make([]slog.Attr, 0, 2)
	if r.Current != nil {
		attrs = append(attrs, slog.Any("current", *r.Current))
	}
	attrs = append(attrs, slog.Int("retiring_count", len(r.Retiring)))
	return slog.GroupValue(attrs...)
}

// Clone returns a deep copy of r (nil if r is nil).
func (r *Ring) Clone() *Ring {
	if r == nil {
		return nil
	}
	out := &Ring{}
	if r.Current != nil {
		c := r.Current.clone()
		out.Current = &c
	}
	if len(r.Retiring) > 0 {
		out.Retiring = make([]Entry, len(r.Retiring))
		for i, e := range r.Retiring {
			out.Retiring[i] = e.clone()
		}
	}
	return out
}

// IsEmpty reports whether r holds neither a Current entry nor any Retiring
// entries.
func (r *Ring) IsEmpty() bool {
	return r == nil || (r.Current == nil && len(r.Retiring) == 0)
}

// MaskHint returns a safe display suffix ("…" + last 4 characters when the
// secret has at least 8 characters, otherwise "…").
func MaskHint(secret string) string {
	runes := []rune(secret)
	if len(runes) >= 8 {
		return "…" + string(runes[len(runes)-4:])
	}
	return "…"
}

// GenerateToken returns a cryptographically random URL-safe token encoded with
// base64.RawURLEncoding (e.g. 30 bytes -> 40 characters of [A-Za-z0-9_-]).
func GenerateToken(nBytes int) (string, error) {
	if nBytes <= 0 {
		return "", fmt.Errorf("secretset: token size must be positive, got %d", nBytes)
	}
	buf := make([]byte, nBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("secretset: generate token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// NewEntryID generates a unique identifier for a ring entry.
func NewEntryID() (string, error) {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("secretset: generate entry id: %w", err)
	}
	return "sec_" + hex.EncodeToString(buf), nil
}

// DeterministicEntryID derives a stable entry ID for a file-declared secret so
// read-only configurations report consistent IDs across reloads.
func DeterministicEntryID(scope, value string) string {
	sum := sha256.Sum256([]byte(scope + "\x00" + value))
	return "sec_" + hex.EncodeToString(sum[:8])
}

// Rotate prunes expired retiring entries, demotes the existing Current entry
// into Retiring with ExpiresAt = now + grace (when grace > 0), caps Retiring at
// MaxRetiring newest entries, and installs newValue as Current.
func (r *Ring) Rotate(newValue string, now time.Time, grace time.Duration) (Entry, error) {
	newValue = strings.TrimSpace(newValue)
	if newValue == "" {
		return Entry{}, ErrEmptySecret
	}
	now = now.UTC().Truncate(time.Microsecond)
	r.Prune(now)

	// Avoid keeping a duplicate copy of newValue in Retiring if rotating back.
	if len(r.Retiring) > 0 {
		kept := r.Retiring[:0]
		for _, e := range r.Retiring {
			if e.Value != newValue {
				kept = append(kept, e)
			}
		}
		if len(kept) == 0 {
			r.Retiring = nil
		} else {
			r.Retiring = kept
		}
	}

	if r.Current != nil && strings.TrimSpace(r.Current.Value) == newValue {
		if r.Current.Hint == "" {
			r.Current.Hint = MaskHint(newValue)
		}
		return r.Current.clone(), nil
	}

	if r.Current != nil && strings.TrimSpace(r.Current.Value) != "" && grace > 0 {
		exp := now.Add(grace).UTC().Truncate(time.Microsecond)
		demoted := r.Current.clone()
		if demoted.ID == "" {
			id, err := NewEntryID()
			if err != nil {
				return Entry{}, err
			}
			demoted.ID = id
		}
		if demoted.Hint == "" {
			demoted.Hint = MaskHint(demoted.Value)
		}
		demoted.ExpiresAt = &exp
		nextRetiring := make([]Entry, 0, min(len(r.Retiring)+1, MaxRetiring))
		nextRetiring = append(nextRetiring, demoted)
		for _, existing := range r.Retiring {
			if len(nextRetiring) >= MaxRetiring {
				break
			}
			nextRetiring = append(nextRetiring, existing)
		}
		r.Retiring = nextRetiring
	}

	id, err := NewEntryID()
	if err != nil {
		return Entry{}, err
	}
	entry := Entry{
		ID:        id,
		Value:     newValue,
		Hint:      MaskHint(newValue),
		CreatedAt: now,
	}
	r.Current = &entry
	return entry.clone(), nil
}

// Revoke prunes expired entries and removes the matching entry from Retiring.
// It never removes Current. Returns true when an entry was removed.
func (r *Ring) Revoke(id string, now time.Time) bool {
	if r == nil {
		return false
	}
	r.Prune(now)
	id = strings.TrimSpace(id)
	if id == "" || len(r.Retiring) == 0 {
		return false
	}
	removed := false
	kept := make([]Entry, 0, len(r.Retiring))
	for _, e := range r.Retiring {
		if !removed && e.ID == id {
			removed = true
			continue
		}
		kept = append(kept, e)
	}
	if !removed {
		return false
	}
	if len(kept) == 0 {
		r.Retiring = nil
	} else {
		r.Retiring = kept
	}
	return true
}

// Prune removes expired (or expiry-less) entries from Retiring.
func (r *Ring) Prune(now time.Time) {
	if r == nil || len(r.Retiring) == 0 {
		return
	}
	kept := make([]Entry, 0, len(r.Retiring))
	for _, e := range r.Retiring {
		if strings.TrimSpace(e.Value) != "" && e.isUnexpired(now) {
			kept = append(kept, e)
		}
	}
	if len(kept) == 0 {
		r.Retiring = nil
	} else {
		r.Retiring = kept
	}
}

// Verify compares candidate against Current and every unexpired Retiring entry
// using constant-time SHA-256 digest comparisons without early exit.
func (r *Ring) Verify(candidate string, now time.Time) (matchedID string, ok bool) {
	if r == nil || candidate == "" {
		return "", false
	}
	candSum := sha256.Sum256([]byte(candidate))
	check := func(e Entry) {
		if e.Value == "" {
			return
		}
		wantSum := sha256.Sum256([]byte(e.Value))
		if subtle.ConstantTimeCompare(candSum[:], wantSum[:]) == 1 && !ok {
			matchedID = e.ID
			ok = true
		}
	}
	if r.Current != nil {
		check(*r.Current)
	}
	for _, e := range r.Retiring {
		if e.isUnexpired(now) {
			check(e)
		}
	}
	return matchedID, ok
}

// VerifyFunc checks Current and every unexpired Retiring entry with fn without
// early exit, returning the first matching entry's ID.
func (r *Ring) VerifyFunc(now time.Time, fn func(secret string) bool) (matchedID string, ok bool) {
	if r == nil || fn == nil {
		return "", false
	}
	if r.Current != nil && r.Current.Value != "" {
		if fn(r.Current.Value) {
			matchedID = r.Current.ID
			ok = true
		}
	}
	for _, e := range r.Retiring {
		if e.Value != "" && e.isUnexpired(now) {
			if fn(e.Value) && !ok {
				matchedID = e.ID
				ok = true
			}
		}
	}
	return matchedID, ok
}

// ActiveValues returns Current.Value (when present) followed by all unexpired
// Retiring values.
func (r *Ring) ActiveValues(now time.Time) []string {
	if r == nil {
		return nil
	}
	var out []string
	if r.Current != nil && strings.TrimSpace(r.Current.Value) != "" {
		out = append(out, r.Current.Value)
	}
	for _, e := range r.Retiring {
		if strings.TrimSpace(e.Value) != "" && e.isUnexpired(now) {
			out = append(out, e.Value)
		}
	}
	return out
}

func (r *Ring) summary(now time.Time, includeValues bool) billing.SecretRing {
	if r == nil {
		return billing.SecretRing{}
	}
	var out billing.SecretRing
	if r.Current != nil && strings.TrimSpace(r.Current.Value) != "" {
		s := r.Current.summary(includeValues)
		s.ExpiresAt = nil
		out.Current = &s
	}
	for _, e := range r.Retiring {
		if strings.TrimSpace(e.Value) != "" && e.isUnexpired(now) {
			out.Retiring = append(out.Retiring, e.summary(includeValues))
		}
	}
	return out
}

// Summary returns secret-free metadata for Current and all unexpired Retiring
// entries.
func (r *Ring) Summary(now time.Time) billing.SecretRing {
	return r.summary(now, false)
}

// SummaryWithValues returns metadata with raw Value populated on Current and
// each unexpired Retiring entry. Use only for inbound URL tokens that merchants
// must view and paste into their provider dashboard (CCBill webhook_token).
func (r *Ring) SummaryWithValues(now time.Time) billing.SecretRing {
	return r.summary(now, true)
}
