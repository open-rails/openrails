package main

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
)

// Plan is one qualification run. Rates are usage events a second (each a
// gate decision that is then captured or released).
type Plan struct {
	DSN                 string `json:"dsn"`
	RedisURL            string `json:"redis_url"`
	ClickHouse          string `json:"clickhouse"`
	ClickHouseContainer string `json:"clickhouse_container"`
	// PostgresContainer is read for the lock waits Postgres logs.
	PostgresContainer string `json:"postgres_container"`

	// Processes is how many gate processes each world runs; every process
	// has one gate per merchant and serves every customer of it.
	Processes int `json:"processes"`
	// GateRedis has a world's gate processes share their views in Redis
	// (GateDeps.Redis), as one app's replicas.
	GateRedis bool `json:"gate_redis"`
	// Hot is the busy merchant whose rate is ramped; Normal merchants keep
	// their rate throughout. The hot merchant's active customers grow with
	// its rate, each making CustomerRate requests a second, up to all of
	// them; past that each customer is busier.
	Hot          MerchantPlan   `json:"hot"`
	Normal       []MerchantPlan `json:"normal"`
	CustomerRate float64        `json:"customer_rate"`

	// A request costs Units[0]..Units[1] units at UnitPrice native units of
	// loadCurrency a unit.
	Units     [2]int64 `json:"units"`
	UnitPrice int64    `json:"unit_price"`
	// A ticket stays open WorkMeanMS on average (exponential), LongShare of
	// them 2 to 6 seconds (agent jobs); ReleaseShare are released, not
	// captured.
	WorkMeanMS   float64 `json:"work_mean_ms"`
	LongShare    float64 `json:"long_share"`
	ReleaseShare float64 `json:"release_share"`

	// Draining customers race a small balance from every process.
	DrainCustomers int     `json:"drain_customers"`
	DrainFunding   int64   `json:"drain_funding"`
	DrainRate      float64 `json:"drain_rate"`

	TopUps   int `json:"top_ups"`
	Expiring int `json:"expiring"`

	WarmSeconds   int   `json:"warm_seconds"`
	SteadySeconds int   `json:"steady_seconds"`
	Ramp          []int `json:"ramp"`
	StepSeconds   int   `json:"step_seconds"`
	// CooldownSeconds at the base rates follow the ramp, so the faults start
	// from a settled fleet.
	CooldownSeconds int `json:"cooldown_seconds"`

	LostReplyShare  float64 `json:"lost_reply_share"`
	FaultSeconds    int     `json:"fault_seconds"`
	CrashRate       float64 `json:"crash_rate"`
	CrashCustomers  int     `json:"crash_customers"`
	OutageSeconds   int     `json:"outage_seconds"`
	RecoverySeconds int     `json:"recovery_seconds"`

	EmbeddedSteadySeconds int   `json:"embedded_steady_seconds"`
	EmbeddedRamp          []int `json:"embedded_ramp"`

	PostingCustomers int   `json:"posting_customers"`
	PostingEvents    int   `json:"posting_events"`
	HeavyRows        int64 `json:"heavy_rows"`

	// The storage world's customers each report StoragePerDay events a day
	// for StorageDays, from StorageInvokers invokers, through
	// StorageReporters concurrent reporters; it stops taking days in after
	// StorageMinutes.
	StorageCustomers int `json:"storage_customers"`
	StoragePerDay    int `json:"storage_per_day"`
	StorageDays      int `json:"storage_days"`
	StorageInvokers  int `json:"storage_invokers"`
	StorageReporters int `json:"storage_reporters"`
	StorageMinutes   int `json:"storage_minutes"`

	Scale ScalePlan `json:"scale"`

	Worlds []string `json:"worlds"`
}

// ScalePlan is the scale world: one merchant's tens of thousands of customers
// over many gate processes beside a few ordinary merchants, ramped while
// Postgres's and ClickHouse's work is measured at each step.
type ScalePlan struct {
	// Hot's active customers grow with its rate at CustomerRate requests a
	// second each, up to all of them; past that each is busier. Hot.Rate is
	// the base rate before and after the ramp.
	Hot          MerchantPlan   `json:"hot"`
	Normal       []MerchantPlan `json:"normal"`
	CustomerRate float64        `json:"customer_rate"`
	// The hot merchant runs as many gate processes as keep each at most
	// ProcessRate events/s at the last step; the normal merchants share
	// NormalProcesses of their own. GateMaxProcs is each one's GOMAXPROCS.
	ProcessRate     int   `json:"process_rate"`
	NormalProcesses int   `json:"normal_processes"`
	GateMaxProcs    int   `json:"gate_max_procs"`
	PoolConns       int32 `json:"pool_conns"`

	Ramp        []int `json:"ramp"`
	StepSeconds int   `json:"step_seconds"`
	// Reference is the step whose Postgres writes later steps are held to.
	Reference int `json:"reference"`
	// MaxBacklog stops the ramp before a step that could leave more hot
	// events unsettled: the gates hold them in memory.
	MaxBacklog int64 `json:"max_backlog"`

	DrainCustomers int `json:"drain_customers"`
	DrainSeconds   int `json:"drain_seconds"`
}

// hotProcesses is how many gate processes serve the scale world's hot
// merchant.
func (s ScalePlan) hotProcesses() int {
	top := int(s.Hot.Rate)
	for _, r := range s.Ramp {
		top = max(top, r)
	}
	return max(1, (top+s.ProcessRate-1)/s.ProcessRate)
}

func (s ScalePlan) merchants() []MerchantPlan { return append([]MerchantPlan{s.Hot}, s.Normal...) }

type MerchantPlan struct {
	Slug      string  `json:"slug"`
	Customers int     `json:"customers"`
	Rate      float64 `json:"rate"`
}

// defaultPlan is the load test's workload scaled to one 4-vCPU runner: an agent
// customer makes about 24 requests a minute.
func defaultPlan() Plan {
	return Plan{
		Processes:    4,
		Hot:          MerchantPlan{Slug: "hot", Customers: 2500, Rate: 200},
		Normal:       []MerchantPlan{{Slug: "n1", Customers: 250, Rate: 100}, {Slug: "n2", Customers: 250, Rate: 100}, {Slug: "n3", Customers: 250, Rate: 100}},
		CustomerRate: 0.4,
		Units:        [2]int64{10, 300},
		UnitPrice:    1000,
		WorkMeanMS:   300,
		LongShare:    0.05,
		ReleaseShare: 0.03,

		DrainCustomers: 10,
		DrainFunding:   10_000_000,
		DrainRate:      4,
		TopUps:         20,
		Expiring:       20,

		WarmSeconds:     15,
		SteadySeconds:   75,
		Ramp:            []int{400, 1000, 2000, 4000, 8000, 16000},
		StepSeconds:     40,
		CooldownSeconds: 20,

		LostReplyShare:  0.05,
		FaultSeconds:    30,
		CrashRate:       25,
		CrashCustomers:  100,
		OutageSeconds:   30,
		RecoverySeconds: 30,

		EmbeddedSteadySeconds: 45,
		EmbeddedRamp:          []int{400, 1000, 2000, 4000, 8000},

		PostingCustomers: 2000,
		PostingEvents:    10,
		HeavyRows:        26_000_000,

		StorageCustomers: 2000,
		StoragePerDay:    31,
		StorageDays:      24,
		StorageInvokers:  3,
		StorageReporters: 4,
		StorageMinutes:   16,

		Scale: ScalePlan{
			Hot:             MerchantPlan{Slug: "hot", Customers: 30_000, Rate: 2000},
			Normal:          []MerchantPlan{{Slug: "n1", Customers: 250, Rate: 100}, {Slug: "n2", Customers: 250, Rate: 100}, {Slug: "n3", Customers: 250, Rate: 100}, {Slug: "n4", Customers: 250, Rate: 100}},
			CustomerRate:    2,
			ProcessRate:     5000,
			NormalProcesses: 2,
			GateMaxProcs:    2,
			PoolConns:       64,
			Ramp:            []int{4000, 10_000, 40_000, 80_000, 150_000},
			StepSeconds:     40,
			Reference:       10_000,
			MaxBacklog:      12_000_000,
			DrainCustomers:  10,
			DrainSeconds:    30,
		},

		Worlds: []string{"http", "embedded", "posting"},
	}
}

func (p Plan) merchants() []MerchantPlan { return append([]MerchantPlan{p.Hot}, p.Normal...) }

func (p Plan) maxCost() int64 { return p.Units[1] * p.UnitPrice }

// active is how many of m's customers a rate keeps busy: the hot
// merchant's grow with its rate; every other merchant's are all of them.
func (p Plan) active(m MerchantPlan, rate float64) int {
	if m.Slug != p.Hot.Slug {
		return m.Customers
	}
	return activeCustomers(m.Customers, p.CustomerRate, rate)
}

// activeCustomers is how many of customers rate keeps busy at perCustomer
// requests a second each.
func activeCustomers(customers int, perCustomer, rate float64) int {
	if perCustomer <= 0 {
		return customers
	}
	return max(1, min(customers, int(rate/perCustomer+0.5)))
}

func (p Plan) validate() error {
	switch {
	case p.DSN == "" || p.ClickHouse == "":
		return fmt.Errorf("plan: dsn and clickhouse are required")
	case p.Processes < 1 || p.Hot.Customers < 1 || p.Units[0] < 1 || p.Units[1] < p.Units[0] || p.UnitPrice < 1:
		return fmt.Errorf("plan: processes, customers, units and unit price must be positive")
	case slices.Contains(p.Worlds, "scale") && (p.Scale.Hot.Customers < 1 || p.Scale.ProcessRate < 1 || p.Scale.NormalProcesses < 1 || p.Scale.StepSeconds < 8 || len(p.Scale.Ramp) == 0):
		return fmt.Errorf("plan: the scale world needs customers, a process rate, normal processes, a ramp and steps of at least 8 s")
	}
	return nil
}

func readJSON(path string, v any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, v)
}

func writeJSON(path string, v any) error {
	data, err := json.MarshalIndent(v, "", " ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

// parseInts reads "1000,2000"; empty is nil.
func parseInts(s string) ([]int, error) {
	var out []int
	for f := range strings.SplitSeq(s, ",") {
		if f = strings.TrimSpace(f); f == "" {
			continue
		}
		n, err := strconv.Atoi(f)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, nil
}
