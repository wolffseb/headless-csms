package ocpischema_test

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/wolffseb/cli-cpms/internal/ocpitest/ocpischema"
)

// The spec's own example files, copied verbatim into testdata/spec-examples
// (see the README there), are the positive fixtures: each must pass its
// object, except for the problems listed, which are places where an example
// contradicts the specification text. Those are findings about the spec, and
// are pinned so that a validator change that hides them fails here.
func TestSpecExamples(t *testing.T) {
	t.Parallel()

	whole := func(o *ocpischema.Object) func(any) ocpischema.Result { return o.Validate }
	patch := func(o *ocpischema.Object, ref string) func(any) ocpischema.Result {
		return func(v any) ocpischema.Result { return o.ValidatePatch(v, ref) }
	}
	field := func(o *ocpischema.Object, key string) func(any) ocpischema.Result {
		return func(v any) ocpischema.Result {
			m, _ := v.(map[string]any)
			return o.Validate(m[key])
		}
	}
	envelopeData := func(check func(any) ocpischema.Result) func(any) ocpischema.Result {
		return func(v any) ocpischema.Result {
			m, _ := v.(map[string]any)
			return check(m["data"])
		}
	}

	cases := []struct {
		file  string
		check func(any) ocpischema.Result
		// want lists the expected problems, as "path: rule-substring".
		want []string
	}{
		// The 2.3.0 Tariff made tax_included required (mod_tariffs.asciidoc §
		// Tariff Object, "tax_included ... |1|"); the CDR example's tariff has
		// none.
		{"cdr_example.json", whole(ocpischema.CDR), []string{"tariffs[0].tax_included: required field"}},
		{"credentials_example.json", whole(ocpischema.Credentials), nil},
		{"credentials_example2.json", whole(ocpischema.Credentials), nil},
		{"credentials_example3.json", whole(ocpischema.Credentials), nil},
		{"credentials_example4.json", whole(ocpischema.Credentials), nil},
		{"location_energymix_example_complete.json", field(ocpischema.EnergyMix, "energy_mix"), nil},
		{"location_energymix_example_energy_provider.json", field(ocpischema.EnergyMix, "energy_mix"), nil},
		{"location_energymix_example_simple.json", field(ocpischema.EnergyMix, "energy_mix"), nil},
		{"location_example.json", whole(ocpischema.Location), nil},
		{"location_example_parking_garage_opening_hours.json", whole(ocpischema.Location), nil},
		{"location_example_uc2_destination_charger.json", whole(ocpischema.Location), nil},
		{"location_example_uc3_destination_charger_not_published.json", whole(ocpischema.Location), nil},
		{"location_example_uc4_limited_visibility.json", whole(ocpischema.Location), nil},
		{"location_example_uc5_home_charge_point.json", whole(ocpischema.Location), nil},
		{"location_hours_247_open_exception_closing.json", whole(ocpischema.Hours), nil},
		{"location_hours_opening_hours_with_exceptional_closing.json", whole(ocpischema.Hours), nil},
		{"location_hours_opening_hours_with_exceptional_opening.json", whole(ocpischema.Hours), nil},
		{"location_patch_example_location.json", patch(ocpischema.Location, ocpischema.RefLocationsPatch), nil},
		{"location_patch_example_remove_evse.json", patch(ocpischema.EVSE, ocpischema.RefLocationsPatch), nil},
		{"location_patch_example_status.json", patch(ocpischema.EVSE, ocpischema.RefLocationsPatch), nil},
		{"location_patch_example_tariff.json", patch(ocpischema.Connector, ocpischema.RefLocationsPatch), nil},
		// The "add an EVSE" example says "simply put the full object ...
		// including all its required fields", but its Connector lacks
		// power_type, max_voltage, max_amperage and last_updated, its
		// physical_reference is a number where the table says string(16), and
		// it has a "floor" field the EVSE object does not define (floor_level).
		{"location_put_example_add_evse.json", whole(ocpischema.EVSE), []string{
			"connectors[0].last_updated: required field",
			"connectors[0].max_amperage: required field",
			"connectors[0].max_voltage: required field",
			"connectors[0].power_type: required field",
			"physical_reference: expected a string",
		}},
		{"location_regularhours_example.json", field(ocpischema.Hours, "opening_times"), nil},
		{"session_example_1_simple_start.json", whole(ocpischema.Session), nil},
		{"session_example_2_short_finished.json", whole(ocpischema.Session), nil},
		{"session_patch_example_charging_period.json", patch(ocpischema.Session, ocpischema.RefSessionsPatch), nil},
		{"session_patch_example_total_cost.json", patch(ocpischema.Session, ocpischema.RefSessionsPatch), nil},
		// The PUT example of a Tariff has no last_updated, which the Tariff
		// table requires (|1|).
		{"tariff_put_example.json", whole(ocpischema.Tariff), []string{"last_updated: required field"}},
		{"token_example_1_app_user.json", whole(ocpischema.Token), nil},
		{"token_example_2_full_rfid.json", whole(ocpischema.Token), nil},
		{"token_patch_example.json", patch(ocpischema.Token, ocpischema.RefTokensPatch), nil},
		{"token_put_example.json", whole(ocpischema.Token), nil},
		{"transport_and_format_get_token_example.json", envelopeData(ocpischema.Token.Validate), nil},
		{"transport_and_format_get_token_list_example.json", envelopeData(ocpischema.Token.ValidateList), nil},
		{"transport_and_format_version_details_example.json", envelopeData(ocpischema.VersionDetails.Validate), nil},
		{"transport_and_format_version_info_example.json", envelopeData(ocpischema.Version.ValidateList), nil},
	}

	files, err := filepath.Glob("testdata/spec-examples/*.json")
	if err != nil {
		t.Fatal(err)
	}
	covered := map[string]bool{}
	for _, tc := range cases {
		covered[tc.file] = true
	}
	for _, f := range files {
		name := filepath.Base(f)
		if strings.HasPrefix(name, "tariff") && !covered[name] {
			cases = append(cases, struct {
				file  string
				check func(any) ocpischema.Result
				want  []string
			}{name, whole(ocpischema.Tariff), nil})
			covered[name] = true
		}
		if !covered[name] {
			t.Errorf("%s is not checked by any case", name)
		}
	}

	for _, tc := range cases {
		t.Run(tc.file, func(t *testing.T) {
			t.Parallel()
			raw, err := os.ReadFile(filepath.Join("testdata/spec-examples", tc.file))
			if err != nil {
				t.Fatal(err)
			}
			v, err := ocpischema.Decode(raw)
			if err != nil {
				t.Fatalf("decoding: %v", err)
			}
			res := tc.check(v)
			var got []string
			for _, p := range res.Problems {
				got = append(got, p.Path+": "+p.Rule)
			}
			sort.Strings(got)
			if len(got) != len(tc.want) {
				t.Fatalf("problems:\n%s\nwant %d matching %q", res, len(tc.want), tc.want)
			}
			for i, w := range tc.want {
				if !strings.Contains(got[i], w) {
					t.Errorf("problem %d = %q, want it to contain %q", i, got[i], w)
				}
			}
		})
	}
}
