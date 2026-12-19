package core_test

import (
	"errors"
	"io"
	"log/slog"
	"strconv"
	"testing"
	"time"

	"github.com/wolffseb/cli-cpms/internal/clocktest"
	"github.com/wolffseb/cli-cpms/internal/config"
	"github.com/wolffseb/cli-cpms/internal/core"
	"github.com/wolffseb/cli-cpms/internal/state"
	"github.com/wolffseb/cli-cpms/internal/statetest"
)

// cdrConfig is sessionConfig with everything a CdrLocation needs, and a
// tariff: 0.35 per kWh (steps of 10 Wh), 2.40 per hour (steps of 60 s), a
// 0.50 start fee, 19 % VAT.
func cdrConfig() *config.Config {
	cfg := sessionConfig()
	cfg.OCPI.CountryCode, cfg.OCPI.PartyID = "DE", "EXA"
	cfg.Location.Name, cfg.Location.Address, cfg.Location.City = "Example Site", "Example Street 1", "Berlin"
	cfg.Location.PostalCode, cfg.Location.Country = "10115", "DEU"
	cfg.Location.Coordinates = config.Coordinates{Latitude: "52.520000", Longitude: "13.405000"}
	for i := range cfg.Location.EVSEs {
		e := &cfg.Location.EVSEs[i]
		e.EVSEID = "DE*EXA*E00" + strconv.Itoa(i+1)
		e.Connectors = []config.Connector{{ID: "1", Standard: "IEC_62196_T2", Format: "CABLE", PowerType: "AC_3_PHASE"}}
	}
	cfg.OCPI.Tariff = &config.Tariff{
		ID: "STATIC-1", EnergyPrice: config.NewDecimal(3500), TimePrice: config.NewDecimal(24000),
		FlatFee: config.NewDecimal(5000), VAT: config.NewDecimal(190000), EnergyStepSize: 10, TimeStepSize: 60,
	}
	return cfg
}

func newCDRRig(t *testing.T, store *statetest.Store, tune ...func(*config.Config)) *sessionRig {
	t.Helper()
	cfg := cdrConfig()
	for _, f := range tune {
		f(cfg)
	}
	return newSessionRigWithConfig(t, store, cfg)
}

// finishedSession runs a session of three readings (1.2345 kWh would not be
// possible, the register is whole Wh) and stops it after 25 minutes with 7.3
// kWh, the way the station does.
func (r *sessionRig) finishedSession(id string, tag string) {
	r.svc.GrantAuthorization(core.Authorization{IDTag: tag, Token: emspToken, Method: core.AuthCommand, Reference: "ref-" + id}, time.Minute)
	r.start(id, 1, tag, 10000)
	r.reading(id, 1, 10*time.Minute, 12500, func(m *core.MeterReading) { w := 11000.0; m.PowerW = &w })
	r.reading(id, 1, 20*time.Minute, 15000)
	r.clk.Advance(25*time.Minute + 123*time.Millisecond)
	r.svc.StopTransaction(testCP, id, 17300, "Local", r.clk.Now())
}

func (r *sessionRig) cdr(t *testing.T, id string) core.CDR {
	t.Helper()
	c, ok := r.svc.CDR(id)
	if !ok {
		t.Fatalf("no CDR %q; have %+v", id, r.svc.CDRs())
	}
	return c
}

// When a session completes, core seals its CDR, from the session record.
// mod_cdrs.asciidoc, CDR Object, field by field; the quotes are in the checks.
func TestCDRIsSealedWhenTheSessionCompletes(t *testing.T) {
	t.Parallel()
	r := newCDRRig(t, statetest.New(t))

	r.finishedSession("17", "TAG-A")
	se, c := r.session(t, "17"), r.cdr(t, "17")

	// "id: Uniquely identifies the CDR ... Normal (non-credit) CDRs SHALL only
	// have an ID with a maximum length of 36."
	if c.ID != "17" || c.SessionID != se.ID || c.CountryCode != "DE" || c.PartyID != "EXA" {
		t.Errorf("identity = %q %q %q %q", c.ID, c.SessionID, c.CountryCode, c.PartyID)
	}
	// session_id, cdr_token, auth_method, authorization_reference and the
	// times are the session's.
	if c.Token != *se.Token || c.AuthMethod != core.AuthCommand || c.AuthorizationReference != "ref-17" ||
		!c.StartedAt.Equal(se.StartedAt) || !c.EndedAt.Equal(se.EndedAt.Truncate(time.Millisecond)) {
		t.Errorf("session fields: %+v vs %+v", c, se)
	}
	// "cdr_location: ... including only the relevant EVSE and Connector",
	// every required CdrLocation field.
	want := core.CDRLocation{
		ID: "SITE-01", Name: "Example Site", Address: "Example Street 1", City: "Berlin", PostalCode: "10115",
		Country: "DEU", Latitude: "52.520000", Longitude: "13.405000", EVSEUID: "EVSE-1", EVSEID: "DE*EXA*E001",
		ConnectorID: "1", ConnectorStandard: "IEC_62196_T2", ConnectorFormat: "CABLE", ConnectorPowerType: "AC_3_PHASE",
	}
	if c.Location != want {
		t.Errorf("cdr_location = %+v, want %+v", c.Location, want)
	}
	if c.Currency != "EUR" || c.Credit || c.CreditReferenceID != "" || c.LastUpdated.IsZero() {
		t.Errorf("currency/credit/last_updated = %q %v %q %v", c.Currency, c.Credit, c.CreditReferenceID, c.LastUpdated)
	}
	if c.Send.State != core.CDRPending || c.Send.Attempts != 0 {
		t.Errorf("send = %+v, want pending", c.Send)
	}

	// total_energy: "Total energy charged, in kWh." It is the session's final
	// kwh, and the periods' ENERGY adds up to it.
	var sum int
	for _, p := range c.Periods {
		sum += p.EnergyWh
	}
	if c.TotalEnergyWh != 7300 || c.TotalEnergyWh != se.EnergyWh || sum != c.TotalEnergyWh {
		t.Errorf("total_energy = %d Wh, periods %d, session %d; want 7300", c.TotalEnergyWh, sum, se.EnergyWh)
	}
	// "charging_periods: List of Charging Periods" (at least one), with the
	// tariff, in step with the session's, and only dimensions a CDR may carry.
	if len(c.Periods) != len(se.Periods) || len(c.Periods) != 3 {
		t.Fatalf("periods = %+v, session has %d", c.Periods, len(se.Periods))
	}
	for i, p := range c.Periods {
		if !p.Start.Equal(se.Periods[i].Start) {
			t.Errorf("period %d starts %v, session's %v", i, p.Start, se.Periods[i].Start)
		}
	}
	// total_time: "Total duration of the charging session ... in hours": end
	// minus start, 25 min 0.123 s = 0.4167 h; and the TIME of the periods
	// adds up to it exactly.
	if c.TotalTimeE4 != 4167 {
		t.Errorf("total_time = %d, want 4167 (ten-thousandths of an hour)", c.TotalTimeE4)
	}
	var timeSum int64
	for _, p := range c.Periods {
		timeSum += p.TimeE4
	}
	if timeSum != c.TotalTimeE4 {
		t.Errorf("TIME of the periods adds up to %d, total_time is %d", timeSum, c.TotalTimeE4)
	}

	// total_cost: energy 0.35 * 7.3 kWh (steps of 10 Wh: 7300 exactly) = 2.555,
	// time 2.40/h * 26 steps of 60 s (25 min 0.123 s -> 26 min) = 1.04, fee 0.50:
	// 4.095 before taxes, VAT 19 % = 0.7781 (0.77805 rounds half up).
	if c.TotalEnergy == nil || c.TotalEnergy.BeforeTaxes != 25550 ||
		c.TotalTime == nil || c.TotalTime.BeforeTaxes != 10400 ||
		c.TotalFixedCost == nil || c.TotalFixedCost.BeforeTaxes != 5000 {
		t.Fatalf("components: energy %+v, time %+v, fixed %+v", c.TotalEnergy, c.TotalTime, c.TotalFixedCost)
	}
	if c.TotalCost.BeforeTaxes != 40950 || len(c.TotalCost.Taxes) != 1 ||
		c.TotalCost.Taxes[0] != (core.Tax{Name: "VAT", Percentage: 190000, Amount: 7781}) {
		t.Errorf("total_cost = %+v", c.TotalCost)
	}
	// The tariff is sealed with the CDR.
	if c.Tariff.ID != "STATIC-1" || c.Tariff.EnergyPrice != 3500 || c.Tariff.VAT != 190000 ||
		!c.Tariff.LastUpdated.Equal(c.StartedAt) {
		t.Errorf("tariff = %+v", c.Tariff)
	}
}

// Without a configured tariff, charging is free: OCPI's Free of Charge tariff,
// and a total_cost of zero.
// mod_tariffs.asciidoc, Tariff Object: "To define a Free of Charge tariff ...
// one Price Component with type = FLAT and price = 0.00"; mod_cdrs.asciidoc,
// tariffs: "a Free of Charge tariff should also be in this list".
func TestCDRWithoutATariffIsFree(t *testing.T) {
	t.Parallel()
	r := newCDRRig(t, statetest.New(t), func(c *config.Config) { c.OCPI.Tariff = nil })
	r.finishedSession("1", "TAG-A")
	c := r.cdr(t, "1")
	if c.Tariff.ID != core.FreeTariffID || !c.Tariff.Free() {
		t.Errorf("tariff = %+v, want Free of Charge", c.Tariff)
	}
	if c.TotalCost.BeforeTaxes != 0 || len(c.TotalCost.Taxes) != 0 || c.TotalEnergy != nil || c.TotalTime != nil || c.TotalFixedCost != nil {
		t.Errorf("a free session costs %+v, energy %+v", c.TotalCost, c.TotalEnergy)
	}
	for _, p := range c.Periods {
		if p.TimeE4 != 0 {
			t.Errorf("period %+v carries TIME with no time price", p)
		}
	}
	if c.TotalEnergyWh != 7300 {
		t.Errorf("total_energy = %d", c.TotalEnergyWh)
	}
}

// A tariff that prices energy only has no TIME dimension in its periods.
func TestCDRCarriesTimeOnlyWhenTimeIsPriced(t *testing.T) {
	t.Parallel()
	r := newCDRRig(t, statetest.New(t), func(c *config.Config) {
		c.OCPI.Tariff = &config.Tariff{ID: "E", EnergyPrice: config.NewDecimal(3000), EnergyStepSize: 1, TimeStepSize: 1}
	})
	r.finishedSession("1", "TAG-A")
	c := r.cdr(t, "1")
	for _, p := range c.Periods {
		if p.TimeE4 != 0 {
			t.Errorf("period %+v carries TIME", p)
		}
	}
	if c.TotalTime != nil || c.TotalFixedCost != nil || c.TotalEnergy == nil || c.TotalEnergy.BeforeTaxes != 21900 || len(c.TotalCost.Taxes) != 0 {
		t.Errorf("costs: %+v energy %+v", c.TotalCost, c.TotalEnergy)
	}
}

// A session without an eMSP token cannot have a CDR: cdr_token needs five
// fields that cannot be made up.
func TestNoCDRForASessionWithoutAToken(t *testing.T) {
	t.Parallel()
	r := newCDRRig(t, statetest.New(t))
	r.start("1", 1, "04A1B2C3D4", 0)
	r.svc.StopTransaction(testCP, "1", 500, "Local", r.clk.Now())
	if got := r.svc.CDRs(); len(got) != 0 {
		t.Errorf("CDRs = %+v, want none", got)
	}
}

// A session that ends because another started on its connector gets its CDR
// too.
func TestSupersededSessionGetsACDR(t *testing.T) {
	t.Parallel()
	r := newCDRRig(t, statetest.New(t))
	r.svc.GrantAuthorization(core.Authorization{IDTag: "TAG-A", Token: emspToken, Method: core.AuthCommand}, time.Minute)
	r.start("1", 1, "TAG-A", 0)
	r.reading("1", 1, time.Minute, 400)
	r.clk.Advance(2 * time.Minute)
	r.svc.StartTransaction(testCP, core.TransactionStart{ID: "2", ConnectorID: 1, IDTag: "TAG-B", At: r.clk.Now()})
	c := r.cdr(t, "1")
	if c.TotalEnergyWh != 400 || !c.EndedAt.Equal(t0.Add(2*time.Minute)) {
		t.Errorf("CDR = %+v", c)
	}
	if _, ok := r.svc.CDR("2"); ok {
		t.Error("the running session has a CDR")
	}
}

// A session that ends with the periods the readings made, and a final
// reading, adds up in the CDR the same way for awkward numbers.
func TestCDRTotalsAgreeWithTheSession(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		steps []int // register readings, one per 7 minutes 13 s
		stop  int
	}{
		{"no readings", nil, 100},
		{"one reading", []int{333}, 1001},
		{"many odd readings", []int{1, 2, 4, 8, 17, 33, 66, 133, 267, 534}, 1067},
		{"stop equals the last reading", []int{500, 900}, 900},
		{"zero energy", nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newCDRRig(t, statetest.New(t))
			r.svc.GrantAuthorization(core.Authorization{IDTag: "TAG-A", Token: emspToken, Method: core.AuthCommand}, time.Minute)
			r.start("1", 1, "TAG-A", 0)
			for i, wh := range tc.steps {
				r.reading("1", 1, time.Duration(i+1)*(7*time.Minute+13*time.Second), wh)
			}
			r.clk.Advance(time.Duration(len(tc.steps)+1) * (7*time.Minute + 13*time.Second))
			r.svc.StopTransaction(testCP, "1", tc.stop, "Local", r.clk.Now())

			se, c := r.session(t, "1"), r.cdr(t, "1")
			var sum int
			for _, p := range c.Periods {
				sum += p.EnergyWh
			}
			if sum != c.TotalEnergyWh || c.TotalEnergyWh != se.EnergyWh || len(c.Periods) < 1 {
				t.Errorf("periods %d Wh, total %d Wh, session %d Wh, %d periods", sum, c.TotalEnergyWh, se.EnergyWh, len(c.Periods))
			}
			var timeSum int64
			for _, p := range c.Periods {
				timeSum += p.TimeE4
			}
			if timeSum != c.TotalTimeE4 {
				t.Errorf("TIME %d, total_time %d", timeSum, c.TotalTimeE4)
			}
			if c.Periods[0].Start.Before(c.StartedAt) {
				t.Errorf("first period starts before the session")
			}
			for _, p := range c.Periods {
				if p.Start.After(c.EndedAt) {
					t.Errorf("period starts %v after the end %v", p.Start, c.EndedAt)
				}
			}
			parts := c.TotalEnergy.BeforeTaxes + c.TotalTime.BeforeTaxes + c.TotalFixedCost.BeforeTaxes
			if parts != c.TotalCost.BeforeTaxes {
				t.Errorf("components add up to %d, total_cost is %d", parts, c.TotalCost.BeforeTaxes)
			}
		})
	}
}

// Every CDR id is unique, also when a station reuses a transaction id and so
// the session's id: the CDR of the second charge gets another.
// mod_cdrs.asciidoc: "the ID SHALL be unique per country_code/party_id".
func TestCDRIDsAreUnique(t *testing.T) {
	t.Parallel()
	r := newCDRRig(t, statetest.New(t))
	r.finishedSession("5", "TAG-A")
	r.clk.Advance(time.Hour)
	r.finishedSession("5", "TAG-A")

	ids := map[string]bool{}
	for _, c := range r.svc.CDRs() {
		ids[c.ID] = true
		if len(c.ID) > 36 {
			t.Errorf("CDR id %q is longer than 36", c.ID)
		}
	}
	if len(ids) != 2 || !ids["5"] || !ids["5-2"] {
		t.Errorf("ids = %v, want 5 and 5-2", ids)
	}
	// OCPI compares ids case-insensitively.
	if _, ok := r.svc.CDR("5-2"); !ok {
		t.Error("CDR(5-2) found nothing")
	}
}

// CDRs and their send state survive a restart, and a CDR is never sealed
// twice for the same session.
func TestCDRsSurviveARestart(t *testing.T) {
	t.Parallel()
	store := statetest.New(t)
	r := newCDRRig(t, store)
	r.finishedSession("1", "TAG-A")
	r.finishedSession("2", "TAG-A")
	r.svc.UpdateCDRSend("2", func(s *core.CDRSend) {
		s.State, s.Attempts, s.Location, s.AcceptedAt = core.CDRAccepted, 2, "https://emsp.example/cdrs/2", r.clk.Now()
		s.Unconfirmed, s.LastError = true, "timeout"
	})
	before := []core.CDR{r.cdr(t, "1"), r.cdr(t, "2")}

	if got := store.Get().CDRs; len(got) != 2 || got[1].Send.State != "accepted" || got[1].Send.Location == "" {
		t.Fatalf("state.json cdrs = %+v", got)
	}
	r2 := newCDRRig(t, store)
	for _, want := range before {
		got := r2.cdr(t, want.ID)
		if got.Send != want.Send || got.TotalCost.BeforeTaxes != want.TotalCost.BeforeTaxes || len(got.Periods) != len(want.Periods) ||
			got.Token != want.Token || got.Location != want.Location || got.Tariff != want.Tariff ||
			!got.LastUpdated.Equal(want.LastUpdated) || got.TotalEnergyWh != want.TotalEnergyWh {
			t.Errorf("CDR %s after a restart = %+v, want %+v", want.ID, got, want)
		}
	}
	if n := len(r2.svc.CDRs()); n != 2 {
		t.Errorf("%d CDRs after a restart, want 2", n)
	}
}

// A session that was active when cpms stopped, and whose transaction is gone,
// completes on load, and gets its CDR then.
func TestSessionCompletedOnLoadGetsItsCDR(t *testing.T) {
	t.Parallel()
	store := statetest.New(t)
	if err := store.Update(func(st *state.State) error {
		tok := state.CdrToken{CountryCode: "NL", PartyID: "ABC", UID: "TAG-A", Type: "RFID", ContractID: "NL-ABC-C00012345-X"}
		st.Sessions = []state.Session{{
			ID: "3", ChargePointID: testCP, TransactionID: "3", EVSEUID: "EVSE-1", ConnectorID: 1,
			LocationID: "SITE-01", OCPIConnectorID: "1", Currency: "EUR", Token: &tok, AuthMethod: "COMMAND",
			Status: "ACTIVE", StartedAt: t0, LastUpdated: t0.Add(time.Minute), BoundaryAt: t0.Add(time.Minute), BoundaryWh: 400,
			EnergyWh: 400,
			Periods:  []state.SessionPeriod{{Start: t0, Dimensions: []state.SessionDimension{{Type: "ENERGY", Volume: 0.4}}}},
		}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	r := newCDRRig(t, store)
	c := r.cdr(t, "3")
	if c.TotalEnergyWh != 400 || c.Send.State != core.CDRPending {
		t.Errorf("CDR = %+v", c)
	}
	if got := store.Get().CDRs; len(got) != 1 {
		t.Errorf("state.json cdrs = %+v", got)
	}
	// And not again on the next load.
	r2 := newCDRRig(t, store)
	if n := len(r2.svc.CDRs()); n != 1 {
		t.Errorf("%d CDRs after the second load, want 1", n)
	}
}

// A credit CDR, per mod_cdrs.asciidoc, "Credit CDRs".
func TestCreditCDR(t *testing.T) {
	t.Parallel()
	r := newCDRRig(t, statetest.New(t))
	r.finishedSession("17", "TAG-A")
	orig := r.cdr(t, "17")

	// There is nothing to credit at a partner that does not have the CDR.
	if _, err := r.svc.CreditCDR("17"); !errors.Is(err, core.ErrNotCreditable) {
		t.Fatalf("crediting a pending CDR: %v, want ErrNotCreditable", err)
	}
	r.svc.UpdateCDRSend("17", func(s *core.CDRSend) { s.State = core.CDRAccepted })
	r.clk.Advance(time.Hour)

	credit, err := r.svc.CreditCDR("17")
	if err != nil {
		t.Fatal(err)
	}
	// "This credit CDR SHALL have a different CDR.id ... the id of the original
	// CDR with something appended like for example: -C".
	if credit.ID != "17-C" || credit.ID == orig.ID {
		t.Errorf("credit id = %q", credit.ID)
	}
	// "the credit field has to be set to true. The Credit CDR references the
	// old CDR via the credit_reference_id field, which SHALL contain the id of
	// the original CDR."
	if !credit.Credit || credit.CreditReferenceID != "17" {
		t.Errorf("credit = %v, reference %q", credit.Credit, credit.CreditReferenceID)
	}
	// "The Credit CDR will contain all the data of the original CDR. Only the
	// values in the total_cost field SHALL contain the negative amounts."
	if credit.TotalCost.BeforeTaxes != -orig.TotalCost.BeforeTaxes ||
		credit.TotalCost.Taxes[0].Amount != -orig.TotalCost.Taxes[0].Amount ||
		credit.TotalCost.Taxes[0].Percentage != orig.TotalCost.Taxes[0].Percentage {
		t.Errorf("credit total_cost = %+v, original %+v", credit.TotalCost, orig.TotalCost)
	}
	if credit.TotalEnergy.BeforeTaxes != orig.TotalEnergy.BeforeTaxes || credit.TotalEnergyWh != orig.TotalEnergyWh ||
		credit.TotalTimeE4 != orig.TotalTimeE4 || credit.SessionID != orig.SessionID || credit.Token != orig.Token ||
		credit.Location != orig.Location || credit.AuthorizationReference != orig.AuthorizationReference ||
		!credit.StartedAt.Equal(orig.StartedAt) || !credit.EndedAt.Equal(orig.EndedAt) || len(credit.Periods) != len(orig.Periods) {
		t.Errorf("credit differs from the original in more than total_cost:\n%+v\n%+v", credit, orig)
	}
	if !credit.LastUpdated.After(orig.LastUpdated) {
		t.Errorf("credit last_updated %v is not after the original's %v", credit.LastUpdated, orig.LastUpdated)
	}
	if credit.Send.State != core.CDRPending {
		t.Errorf("the credit is %s, want pending", credit.Send.State)
	}
	// The original did not change: "CDRs cannot be changed".
	if got := r.cdr(t, "17"); got.TotalCost.BeforeTaxes != orig.TotalCost.BeforeTaxes || got.Credit {
		t.Errorf("the original changed: %+v", got)
	}

	// Once, and not a credit.
	if _, err := r.svc.CreditCDR("17"); !errors.Is(err, core.ErrNotCreditable) {
		t.Errorf("crediting twice: %v", err)
	}
	r.svc.UpdateCDRSend("17-C", func(s *core.CDRSend) { s.State = core.CDRAccepted })
	if _, err := r.svc.CreditCDR("17-C"); !errors.Is(err, core.ErrNotCreditable) {
		t.Errorf("crediting a credit: %v", err)
	}
	if _, err := r.svc.CreditCDR("nope"); !errors.Is(err, core.ErrNoCDR) {
		t.Errorf("crediting an unknown CDR: %v", err)
	}
}

// Resending queues the same CDR again, unchanged, and only when its first
// delivery is over.
func TestResendCDR(t *testing.T) {
	t.Parallel()
	r := newCDRRig(t, statetest.New(t))
	r.finishedSession("1", "TAG-A")
	orig := r.cdr(t, "1")

	if _, err := r.svc.ResendCDR("1"); !errors.Is(err, core.ErrCDRPending) {
		t.Errorf("resending a pending CDR: %v, want ErrCDRPending", err)
	}
	r.svc.UpdateCDRSend("1", func(s *core.CDRSend) {
		s.State, s.Attempts, s.Location, s.Unconfirmed = core.CDRAccepted, 3, "https://emsp.example/cdrs/1", true
	})
	got, err := r.svc.ResendCDR("1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Send.State != core.CDRPending || got.Send.Attempts != 0 || got.Send.Unconfirmed || got.Send.Location != "" {
		t.Errorf("send = %+v, want pending afresh", got.Send)
	}
	if got.ID != orig.ID || got.TotalCost.BeforeTaxes != orig.TotalCost.BeforeTaxes || !got.LastUpdated.Equal(orig.LastUpdated) {
		t.Errorf("the CDR changed: %+v", got)
	}
	if _, err := r.svc.ResendCDR("nope"); !errors.Is(err, core.ErrNoCDR) {
		t.Errorf("resending an unknown CDR: %v", err)
	}
}

// Settled CDRs are capped; a CDR still being sent never is. (No store: the
// point is core's bookkeeping, and writing a growing file a thousand times
// would only make the test slow.)
func TestSettledCDRsAreCapped(t *testing.T) {
	t.Parallel()
	clk := clocktest.New(t0)
	svc := core.New(cdrConfig(), core.WithClock(clk.Now), core.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
	t.Cleanup(svc.Close)
	for i := 1; i <= core.MaxSettledCDRs+5; i++ {
		id := "t" + strconv.Itoa(i)
		svc.GrantAuthorization(core.Authorization{IDTag: "TAG-A", Token: emspToken, Method: core.AuthCommand}, time.Minute)
		svc.StartTransaction(testCP, core.TransactionStart{ID: id, ConnectorID: 1, IDTag: "TAG-A", At: clk.Now()})
		clk.Advance(time.Second)
		svc.StopTransaction(testCP, id, 100, "Local", clk.Now())
		if i > 3 { // the first three stay pending
			svc.UpdateCDRSend(id, func(s *core.CDRSend) { s.State = core.CDRAccepted })
		}
	}
	all := svc.CDRs()
	var pending int
	for _, c := range all {
		if c.Pending() {
			pending++
		}
	}
	if pending != 3 || len(all) != core.MaxSettledCDRs+3 {
		t.Errorf("%d CDRs, %d pending; want %d, 3", len(all), pending, core.MaxSettledCDRs+3)
	}
	if _, ok := svc.CDR("t1"); !ok {
		t.Error("a pending CDR was dropped")
	}
	if _, ok := svc.CDR("t4"); ok {
		t.Error("the oldest settled CDR was kept")
	}
}

// A CDR is announced on the bus when it is sealed, resent, and when its send
// state changes.
func TestCDREvents(t *testing.T) {
	t.Parallel()
	r := newCDRRig(t, statetest.New(t))
	events, cancel := r.svc.Subscribe("test")
	defer cancel()

	r.finishedSession("1", "TAG-A")
	r.svc.UpdateCDRSend("1", func(s *core.CDRSend) { s.State = core.CDRAccepted })
	if _, err := r.svc.ResendCDR("1"); err != nil {
		t.Fatal(err)
	}
	var details []string
	for _, e := range collect(t, events) {
		if e.Kind == core.EventCDRUpdated {
			if e.CDRID != "1" || e.SessionID != "1" {
				t.Errorf("event = %+v", e)
			}
			details = append(details, e.Detail)
		}
	}
	if len(details) != 3 || details[0] != "pending" || details[1] != "accepted" || details[2] != "pending" {
		t.Errorf("CDR events = %v, want pending, accepted, pending", details)
	}
}

// A station's clock can put readings after the stop. A CDR's periods never
// start after its end, and never at the same time as the one before: those
// readings' energy is folded into the period that starts at the end.
// mod_cdrs.asciidoc, ChargingPeriod: "A period ends when the next period
// starts. The last period ends when the session ends."
func TestCDRPeriodsStayWithinTheSession(t *testing.T) {
	t.Parallel()
	r := newCDRRig(t, statetest.New(t))
	r.svc.GrantAuthorization(core.Authorization{IDTag: "TAG-A", Token: emspToken, Method: core.AuthCommand}, time.Minute)
	r.start("1", 1, "TAG-A", 0)
	r.reading("1", 1, 2*time.Minute, 100)
	r.reading("1", 1, 10*time.Minute, 300)
	r.reading("1", 1, 20*time.Minute, 600)
	r.clk.Advance(5 * time.Minute)
	r.svc.StopTransaction(testCP, "1", 1000, "Local", r.clk.Now())

	c := r.cdr(t, "1")
	if r.session(t, "1").EnergyWh != 1000 || c.TotalEnergyWh != 1000 {
		t.Fatalf("energy: session %d, CDR %d", r.session(t, "1").EnergyWh, c.TotalEnergyWh)
	}
	var sum int
	prev := time.Time{}
	for i, p := range c.Periods {
		sum += p.EnergyWh
		if i > 0 && !p.Start.After(prev) {
			t.Errorf("period %d starts %v, not after %v", i, p.Start, prev)
		}
		if p.Start.After(c.EndedAt) || p.Start.Before(c.StartedAt) {
			t.Errorf("period %d starts %v, outside [%v, %v]", i, p.Start, c.StartedAt, c.EndedAt)
		}
		prev = p.Start
	}
	if sum != 1000 || len(c.Periods) != 3 {
		t.Errorf("periods %+v add up to %d Wh", c.Periods, sum)
	}
}
