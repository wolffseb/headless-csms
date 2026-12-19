package config_test

import (
	"strings"
	"testing"
	"time"

	"github.com/wolffseb/cli-cpms/internal/config"
)

// withTariff is baseYAML with a tariff block added under ocpi.
func withTariff(t *testing.T, block string) (*config.Config, error) {
	t.Helper()
	yaml := strings.Replace(baseYAML, "  push:\n", "  tariff:\n"+block+"  push:\n", 1)
	return config.Parse(strings.NewReader(yaml))
}

// A tariff is read exactly: 0.35 is 3500 ten-thousandths, not the nearest
// float, and the step sizes default to 1 (PriceComponent.step_size: bill by
// the Wh and the second).
func TestTariffIsReadExactly(t *testing.T) {
	t.Parallel()

	cfg, err := withTariff(t, `    id: STATIC-1
    energy_price: 0.35
    time_price: "2.5"
    flat_fee: 1
    vat: 19
`)
	if err != nil {
		t.Fatal(err)
	}
	tr := cfg.OCPI.Tariff
	if tr == nil {
		t.Fatal("no tariff")
	}
	if tr.ID != "STATIC-1" || tr.EnergyPrice.Units() != 3500 || tr.TimePrice.Units() != 25000 ||
		tr.FlatFee.Units() != 10000 || tr.VAT.Units() != 190000 {
		t.Errorf("tariff = %+v", tr)
	}
	if tr.EnergyStepSize != 1 || tr.TimeStepSize != 1 {
		t.Errorf("step sizes = %d, %d; want 1, 1", tr.EnergyStepSize, tr.TimeStepSize)
	}
	if got := cfg.OCPI.CDRs.MaxBackoff.Duration(); got != config.DefaultCDRMaxBackoff {
		t.Errorf("max_backoff = %s, want the default %s", got, config.DefaultCDRMaxBackoff)
	}
}

func TestNoTariffIsAllowed(t *testing.T) {
	t.Parallel()
	if cfg := validBase(t); cfg.OCPI.Tariff != nil {
		t.Errorf("tariff = %+v, want none", cfg.OCPI.Tariff)
	}
}

func TestTariffValidation(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		block string
		path  string
	}{
		{"missing id", "    energy_price: 0.3\n", "ocpi.tariff.id"},
		// Tariff.id is a CiString(36): mod_tariffs.asciidoc, Tariff table.
		{"id too long", "    id: " + strings.Repeat("X", 37) + "\n", "ocpi.tariff.id"},
		{"id not ASCII", "    id: \"Tärif\"\n", "ocpi.tariff.id"},
		{"price with five decimals", "    id: T\n    energy_price: 0.12345\n", "ocpi.tariff.energy_price"},
		{"price not a number", "    id: T\n    energy_price: cheap\n", "ocpi.tariff.energy_price"},
		{"price in exponent form", "    id: T\n    energy_price: 1e-1\n", "ocpi.tariff.energy_price"},
		{"negative price", "    id: T\n    time_price: -1\n", "ocpi.tariff.time_price"},
		{"negative fee", "    id: T\n    flat_fee: -0.5\n", "ocpi.tariff.flat_fee"},
		{"vat above 100", "    id: T\n    vat: 100.01\n", "ocpi.tariff.vat"},
		{"negative step size", "    id: T\n    energy_step_size: -1\n", "ocpi.tariff.energy_step_size"},
		{"negative time step size", "    id: T\n    time_step_size: -5\n", "ocpi.tariff.time_step_size"},
		{"absurd price", "    id: T\n    energy_price: 99999999999\n", "ocpi.tariff.energy_price"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := withTariff(t, tc.block)
			ve, ok := err.(config.ValidationErrors)
			if !ok {
				t.Fatalf("err = %v, want ValidationErrors", err)
			}
			for _, p := range ve.Paths() {
				if p == tc.path {
					return
				}
			}
			t.Errorf("paths %v lack %s", ve.Paths(), tc.path)
		})
	}
}

func TestCDRMaxBackoffValidation(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		value string
		ok    bool
	}{{"5m", true}, {"1s", true}, {"500ms", false}, {"0s", false}, {"soon", false}} {
		yaml := strings.Replace(baseYAML, "  push:\n", "  cdrs:\n    max_backoff: "+tc.value+"\n  push:\n", 1)
		_, err := config.Parse(strings.NewReader(yaml))
		if (err == nil) != tc.ok {
			t.Errorf("max_backoff %q: err = %v, want ok=%v", tc.value, err, tc.ok)
		}
	}
	cfg := validBase(t)
	cfg.OCPI.CDRs.MaxBackoff = config.NewDuration(time.Minute)
	if err := cfg.Validate(); err != nil {
		t.Errorf("1m: %v", err)
	}
}

func TestFormatDecimal(t *testing.T) {
	t.Parallel()
	for units, want := range map[int64]string{0: "0", 3500: "0.35", 20000: "2", -5: "-0.0005", 12345: "1.2345", 190000: "19"} {
		if got := config.FormatDecimal(units); got != want {
			t.Errorf("FormatDecimal(%d) = %q, want %q", units, got, want)
		}
		if got := config.NewDecimal(units).String(); got != want {
			t.Errorf("NewDecimal(%d) = %q, want %q", units, got, want)
		}
	}
}

func TestCDRRequestTimeout(t *testing.T) {
	t.Parallel()
	cfg := validBase(t)
	if got := cfg.OCPI.CDRs.RequestTimeout.Duration(); got != config.DefaultCDRRequestTimeout {
		t.Errorf("default = %s", got)
	}
	for value, ok := range map[string]bool{"2s": true, "500ms": true, "0s": false, "soon": false} {
		yaml := strings.Replace(baseYAML, "  push:\n", "  cdrs:\n    request_timeout: "+value+"\n  push:\n", 1)
		if _, err := config.Parse(strings.NewReader(yaml)); (err == nil) != ok {
			t.Errorf("request_timeout %q: err = %v, want ok=%v", value, err, ok)
		}
	}
}
