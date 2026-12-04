package checkout

import (
	"errors"
	"strings"
	"time"

	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/internal/custodians"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/railresolve"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

func normalizeCurrency(code string) string { return ledger.NormalizeCurrency(code) }

func optionalString(s string) *string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	return &s
}

func derefStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

type MoneyService struct {
	destructiveAdmissions *destructive.Admissions
	custodians            *custodians.Registry
	hyperSwitchDeployment string
	usageRecoveryResolver railresolve.NMIClientResolver
	db                    *db.DB
	clock                 clockwork.Clock
}

// SetCustodians wires the runtime custodian capability registry.
func (s *MoneyService) SetCustodians(reg *custodians.Registry) {
	if s != nil {
		s.custodians = reg
	}
}

// SetHyperSwitchDeployment is runtime initialization, before serving or workers.
// The operator URL cannot come from merchant settings or change on a service.
func (s *MoneyService) SetHyperSwitchDeployment(apiBaseURL string) error {
	if s.hyperSwitchDeployment != "" {
		return errors.New("HyperSwitch deployment is already configured")
	}
	canonical, err := custodians.CanonicalDeploymentURL(apiBaseURL)
	if err != nil {
		return err
	}
	s.hyperSwitchDeployment = canonical
	return nil
}

func (s *MoneyService) custodiansRegistry() *custodians.Registry {
	if s != nil {
		return s.custodians
	}
	return nil
}

func NewMoneyService(database *db.DB, clocks ...clockwork.Clock) *MoneyService {
	return &MoneyService{db: database, clock: timeutil.FirstClock(clocks...)}
}

// WithDatabase derives a transaction-scoped service without losing host configuration.
func (s *MoneyService) WithDatabase(database *db.DB) *MoneyService {
	copy := *s
	copy.db = database
	return &copy
}

func (s *MoneyService) Clock() clockwork.Clock {
	return s.clock
}

func (s *MoneyService) now() time.Time { return timeutil.FirstClock(s.clock).Now() }

// SetDestructiveAdmissions wires the shared staff-command admission boundary.
func (s *MoneyService) SetDestructiveAdmissions(a *destructive.Admissions) {
	s.destructiveAdmissions = a
}
