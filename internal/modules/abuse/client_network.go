package abuse

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/shared/iputil"
)

// networkKeyTTL keeps a day's key through the day after it: long enough for
// every signal comparing a day's networks, short enough that a stored hash
// names nothing once it goes.
const (
	networkKeyTTL       = 48 * time.Hour
	networkKeyCacheTTL  = time.Minute
	networkKeyCacheSize = 4096
)

type networkKeyCacheEntry struct {
	day  string
	key  []byte
	read time.Time
}

// Network is the keyed hash an attempt records for the client network ip
// belongs to (an IPv6 /64, an IPv4 /24): HMAC-SHA256 under a random key per
// merchant and UTC day, kept in the abuse state and never in PostgreSQL. Two
// attempts from one network on one day record the same hash; no address can
// be read back from it. Empty when the address is unknown or the ledger is
// off.
func (l *FailureLedger) Network(ctx context.Context, merchantID uuid.UUID, ip string) string {
	network := iputil.Network(ip)
	if l == nil || merchantID == uuid.Nil || network == "" {
		return ""
	}
	key := l.networkKey(ctx, merchantID)
	if len(key) == 0 {
		return ""
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(network))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil)[:16])
}

func (l *FailureLedger) networkKey(ctx context.Context, merchantID uuid.UUID) []byte {
	now := l.clock.Now().UTC()
	day := now.Format(time.DateOnly)
	l.netKeysMu.Lock()
	e, ok := l.netKeys[merchantID]
	l.netKeysMu.Unlock()
	if ok && e.day == day && len(e.key) > 0 && !now.Before(e.read) && now.Sub(e.read) <= networkKeyCacheTTL {
		return e.key
	}
	fresh := make([]byte, 32)
	if _, err := rand.Read(fresh); err != nil {
		return nil
	}
	key := l.state.Keep(ctx, "client_network_key:{"+merchantID.String()+"}:"+day, fresh, networkKeyTTL)
	l.netKeysMu.Lock()
	if l.netKeys == nil {
		l.netKeys = map[uuid.UUID]networkKeyCacheEntry{}
	}
	if len(l.netKeys) >= networkKeyCacheSize {
		for id, entry := range l.netKeys {
			if entry.day != day {
				delete(l.netKeys, id)
			}
		}
		if len(l.netKeys) >= networkKeyCacheSize {
			clear(l.netKeys)
		}
	}
	l.netKeys[merchantID] = networkKeyCacheEntry{day: day, key: key, read: now}
	l.netKeysMu.Unlock()
	return key
}
