package merchants

import (
	"bytes"
	"encoding/json"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/merchantdocs"
)

// KindSettingsFollow is SettingsFollowArgs' River kind.
const KindSettingsFollow = "openrails.settings_follow"

// SettingsFollowArgs carries one recorded change of a merchant's settings to
// the work already in flight. The change's history entry queues it in its own
// transaction: every change is followed once, by whichever replica records
// it, and a crash loses none.
type SettingsFollowArgs struct {
	MerchantID uuid.UUID `json:"merchant_id"`
	// ChangedAt is when the change was made, which its decisions are taken
	// as of, so a retry repeats none; RecordedAt the database clock when
	// history recorded it, which rows the database stamps compare with.
	ChangedAt  time.Time `json:"changed_at"`
	RecordedAt time.Time `json:"recorded_at"`
	// Before and After are the merchant document's fields as history recorded
	// them around the change; After is nil when it did not change, Before
	// when it was created.
	Before map[string]json.RawMessage `json:"before,omitempty"`
	After  map[string]json.RawMessage `json:"after,omitempty"`
	// Vaults are the custodian keys whose card settings changed.
	Vaults []string `json:"vaults,omitempty"`
}

func (SettingsFollowArgs) Kind() string { return KindSettingsFollow }

func (SettingsFollowArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: "billing", MaxAttempts: 25}
}

// vaultCardSettings are a vault's settings that decide what is done for its
// renewing cards.
var vaultCardSettings = []string{custodians.SettingAccountUpdater, custodians.SettingAccountUpdaterLookaheadDays, custodians.SettingNetworkTokens, "archived"}

// note adds one recorded document change to the follow-up: the merchant
// document's when a setting changed, a vault's when a card setting did.
func (a *SettingsFollowArgs) note(name string, before, after map[string]json.RawMessage, created bool) {
	if name == merchantdocs.MerchantDoc {
		for field := range mergedKeys(before, after) {
			if field != "display_name" && field != "notifications" && field != "event_notices" && !strings.HasPrefix(field, "alert_webhooks.") && !bytes.Equal(before[field], after[field]) {
				if !created {
					a.Before = before
				}
				a.After = after
				return
			}
		}
		return
	}
	if _, key := merchantdocs.ParseDoc(name); key != "" {
		for _, field := range vaultCardSettings {
			if !bytes.Equal(before[field], after[field]) {
				a.Vaults = append(a.Vaults, key)
				return
			}
		}
	}
}

func (a *SettingsFollowArgs) empty() bool { return a.After == nil && len(a.Vaults) == 0 }
