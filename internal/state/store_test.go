package state

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestOpenMissingFileGivesEmptyStateAndCreatesNothing(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "state.json")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	if got, want := s.Get(), empty(); !reflect.DeepEqual(got, want) {
		t.Errorf("Get() = %+v, want %+v", got, want)
	}
	if s.Path() != path {
		t.Errorf("Path() = %q, want %q", s.Path(), path)
	}
	// A tool that has never been registered should leave no trace.
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Open created %s (stat: %v)", path, err)
	}
}

func TestRoundTripKeepsEveryFieldAndStoresUTC(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "state.json")
	s := mustOpen(t, path)

	// Local times with a monotonic reading: what callers will actually pass.
	berlin := time.FixedZone("CEST", 2*60*60)
	at := time.Now().In(berlin)
	want := full(at)

	if err := s.Update(func(st *State) error { *st = full(at); return nil }); err != nil {
		t.Fatalf("Update: %v", err)
	}
	assertNoZeroFields(t, reflect.ValueOf(s.Get()), "State")

	got := mustOpen(t, path).Get()

	// The in-memory copy and a fresh read must agree exactly, or a restart
	// would change behaviour.
	if mem := s.Get(); !reflect.DeepEqual(got, mem) {
		t.Errorf("reopened state differs from in-memory state:\n got %+v\nwant %+v", got, mem)
	}

	times := map[string][2]time.Time{
		"ocpi.registered_at":                    {got.OCPI.RegisteredAt, want.OCPI.RegisteredAt},
		"reservations[0].expires_at":            {got.Reservations[0].ExpiresAt, want.Reservations[0].ExpiresAt},
		"reservations[0].created_at":            {got.Reservations[0].CreatedAt, want.Reservations[0].CreatedAt},
		"reservations[0].response_registration": {got.Reservations[0].ResponseRegistration, want.Reservations[0].ResponseRegistration},
		"transactions[0].started_at":            {got.Transactions[0].StartedAt, want.Transactions[0].StartedAt},
		"cdrs[0].start_date_time":               {got.CDRs[0].StartedAt, want.CDRs[0].StartedAt},
		"cdrs[0].last_updated":                  {got.CDRs[0].LastUpdated, want.CDRs[0].LastUpdated},
		"cdrs[0].tariff.last_updated":           {got.CDRs[0].Tariff.LastUpdated, want.CDRs[0].Tariff.LastUpdated},
		"cdrs[0].send.accepted_at":              {got.CDRs[0].Send.AcceptedAt, want.CDRs[0].Send.AcceptedAt},
	}
	for name, pair := range times {
		if pair[0].Location() != time.UTC {
			t.Errorf("%s is in %v, want UTC", name, pair[0].Location())
		}
		if !pair[0].Equal(pair[1]) {
			t.Errorf("%s = %v, want %v", name, pair[0], pair[1])
		}
	}

	// With the times normalised, everything else must come back unchanged.
	want.normalize()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("round trip changed the state:\n got %+v\nwant %+v", got, want)
	}

	if data := readFile(t, path); strings.Contains(data, "+02:00") {
		t.Errorf("file has a non-UTC timestamp:\n%s", data)
	}
}

func TestEmptyListsAreWrittenAsArrays(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "state.json")
	s := mustOpen(t, path)
	if err := s.Update(func(st *State) error {
		st.Reservations, st.Transactions = nil, nil
		st.NextReservationID = 1
		return nil
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}

	data := readFile(t, path)
	for _, want := range []string{`"reservations": []`, `"transactions": []`, `"charging_profiles": []`, `"version": 7`} {
		if !strings.Contains(data, want) {
			t.Errorf("file does not contain %s:\n%s", want, data)
		}
	}
	if strings.Contains(data, "null") {
		t.Errorf("file contains null:\n%s", data)
	}
	if !strings.HasSuffix(data, "}\n") {
		t.Errorf("file should end with a newline:\n%q", data)
	}
	assertOnlyFile(t, filepath.Dir(path), "state.json")
}

func TestFailedWriteChangesNothing(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	s := mustOpen(t, path)
	if err := s.Update(func(st *State) error { st.NextReservationID = 7; return nil }); err != nil {
		t.Fatalf("first Update: %v", err)
	}
	before := readFile(t, path)
	memBefore := s.Get()

	boom := errors.New("disk on fire")
	s.rename = func(string, string) error { return boom }

	err := s.Update(func(st *State) error {
		st.NextReservationID = 8
		st.Reservations = append(st.Reservations, Reservation{ID: 7})
		return nil
	})
	if !errors.Is(err, boom) {
		t.Fatalf("Update returned %v, want it to wrap %v", err, boom)
	}
	if !strings.Contains(err.Error(), path) {
		t.Errorf("error %q does not name the file", err)
	}

	if after := readFile(t, path); after != before {
		t.Errorf("file changed after a failed write:\nbefore %s\nafter  %s", before, after)
	}
	if got := s.Get(); !reflect.DeepEqual(got, memBefore) {
		t.Errorf("Get() changed after a failed write: %+v, want %+v", got, memBefore)
	}
	assertOnlyFile(t, dir, "state.json")
}

func TestFailedWriteOfANewFileLeavesNoTrace(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	s := mustOpen(t, filepath.Join(dir, "state.json"))
	s.rename = func(string, string) error { return errors.New("no") }

	if err := s.Update(func(st *State) error { st.NextTransactionID = 1; return nil }); err == nil {
		t.Fatal("expected an error")
	}
	assertOnlyFile(t, dir)
}

func TestUpdateErrorChangesNothing(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	s := mustOpen(t, path)
	if err := s.Update(func(st *State) error { st.NextReservationID = 3; return nil }); err != nil {
		t.Fatalf("first Update: %v", err)
	}
	before := readFile(t, path)
	memBefore := s.Get()

	refused := errors.New("refused")
	err := s.Update(func(st *State) error {
		st.NextReservationID = 99
		st.Reservations = append(st.Reservations, Reservation{ID: 3})
		st.OCPI = &OCPIRegistration{TokenB: "half-done"}
		return refused
	})
	if !errors.Is(err, refused) {
		t.Fatalf("Update returned %v, want %v", err, refused)
	}

	if after := readFile(t, path); after != before {
		t.Errorf("file changed:\nbefore %s\nafter  %s", before, after)
	}
	if got := s.Get(); !reflect.DeepEqual(got, memBefore) {
		t.Errorf("Get() = %+v, want %+v", got, memBefore)
	}
	assertOnlyFile(t, dir, "state.json")
}

func TestFileIsPrivate(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("Unix permission bits do not apply on Windows")
	}

	path := filepath.Join(t.TempDir(), "state.json")
	s := mustOpen(t, path)
	if err := s.Update(func(st *State) error {
		st.OCPI = &OCPIRegistration{TokenB: "bearer-secret"}
		return nil
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Errorf("mode = %o, want 600: the file holds a bearer token", mode)
	}
}

func TestOpenRefusesACorruptFile(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "state.json")
	const corrupt = `{"version":1,`
	writeFile(t, path, corrupt)

	_, err := Open(path)
	if err == nil {
		t.Fatal("expected an error for a corrupt file")
	}
	for _, want := range []string{path, "not valid JSON", "Move it aside"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
	if got := readFile(t, path); got != corrupt {
		t.Errorf("corrupt file was modified: %q", got)
	}
}

func TestOpenNamesTheLineOfATypeError(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "state.json")
	writeFile(t, path, "{\n  \"version\": 1,\n  \"next_reservation_id\": \"seven\"\n}\n")

	_, err := Open(path)
	if err == nil {
		t.Fatal("expected an error")
	}
	if !strings.Contains(err.Error(), "line 3") {
		t.Errorf("error %q should point at line 3", err)
	}
}

func TestOpenRefusesANewerVersion(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "state.json")
	newer := fmt.Sprintf(`{"version": %d}`, Version+1)
	writeFile(t, path, newer)

	_, err := Open(path)
	if err == nil {
		t.Fatal("expected an error for a newer version")
	}
	for _, want := range []string{path, "newer cpms", "Move it aside"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
	if got := readFile(t, path); got != newer {
		t.Errorf("file was modified: %q", got)
	}
}

func TestOpenRefusesAFileWithoutAVersion(t *testing.T) {
	t.Parallel()

	for name, content := range map[string]string{
		"no field":  `{"reservations": []}`,
		"version 0": `{"version": 0}`,
		"empty":     ``,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "state.json")
			writeFile(t, path, content)
			if _, err := Open(path); err == nil || !strings.Contains(err.Error(), path) {
				t.Errorf("Open(%q) = %v, want an error naming the file", content, err)
			}
		})
	}
}

func TestGetReturnsADeepCopy(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "state.json")
	s := mustOpen(t, path)
	if err := s.Update(func(st *State) error { *st = full(time.Now()); return nil }); err != nil {
		t.Fatalf("Update: %v", err)
	}
	// Read from disk, not from Get: a shallow Get would share memory with the
	// very result the test mutates, and the comparison would prove nothing.
	want := mustOpen(t, path).Get()

	got := s.Get()
	got.NextReservationID = -1
	got.Reservations[0].IDTag = "mutated"
	got.Transactions[0].ID = "mutated"
	got.OCPI.TokenB = "mutated"
	got.OCPI.Endpoints[0].URL = "mutated"
	got.OCPI.Roles[0].PartyID = "mutated"

	if again := s.Get(); !reflect.DeepEqual(again, want) {
		t.Errorf("mutating a Get() result changed the store:\n got %+v\nwant %+v", again, want)
	}
}

func TestConcurrentUpdates(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	s := mustOpen(t, path)

	const n = 50
	var wg sync.WaitGroup
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.Update(func(st *State) error { st.NextReservationID++; return nil }); err != nil {
				t.Errorf("Update: %v", err)
			}
			_ = s.Get()
		}()
	}
	wg.Wait()

	if got := s.Get().NextReservationID; got != n {
		t.Errorf("counter = %d, want %d", got, n)
	}
	if got := mustOpen(t, path).Get().NextReservationID; got != n {
		t.Errorf("counter on disk = %d, want %d", got, n)
	}
	assertOnlyFile(t, dir, "state.json")
}

// full is a state with every field set, so a round trip exercises them all.
func full(at time.Time) State {
	phases := 3
	validFrom, validTo := at, at.Add(time.Hour)
	return State{
		Version: Version,
		OCPI: &OCPIRegistration{
			RegisteredAt: at,
			TokenB:       "token-b",
			TokenC:       "token-c",
			VersionsURL:  "https://emsp.example/ocpi/versions",
			Version:      "2.3.0",
			Endpoints:    []Endpoint{{Identifier: "commands", Role: "RECEIVER", URL: "https://emsp.example/ocpi/2.3.0/commands"}},
			Roles:        []PartyRole{{CountryCode: "DE", PartyID: "EXA", Role: "EMSP"}},
		},
		NextReservationID: 43,
		NextTransactionID: 1001,
		NextRemoteStartID: 5,
		Reservations: []Reservation{{
			ID:                   42,
			OCPIReservationID:    "c6a1f0e2-7b1d-4c1e-9d3a-5f0b8a2c9e11",
			ChargePointID:        "ALP-HYC-001",
			EVSEUID:              "EVSE-1",
			IDTag:                "04A1B2C3D4",
			ExpiresAt:            at.Add(15 * time.Minute),
			CreatedAt:            at,
			Source:               "ocpi",
			ResponseURL:          "https://emsp.example/ocpi/2.3.0/commands/RESERVE_NOW/1",
			ResponseRegistration: at.Add(-time.Hour),
			Token: &CdrToken{CountryCode: "NL", PartyID: "ABC", UID: "04A1B2C3D4", Type: "RFID",
				ContractID: "NL-ABC-C00001-X"},
			AuthorizationReference: "auth-ref-42",
		}},
		Transactions: []Transaction{{
			ID:            "1000",
			ChargePointID: "ALP-HYC-001",
			EVSEUID:       "EVSE-1",
			ConnectorID:   1,
			IDTag:         "04A1B2C3D4",
			MeterStart:    12345,
			StartedAt:     at.Add(time.Minute),
			ReservationID: 42,
		}},
		Sessions: []Session{{
			ID: "1000", ChargePointID: "ALP-HYC-001", TransactionID: "1000", EVSEUID: "EVSE-1", ConnectorID: 1,
			LocationID: "SITE-01", OCPIConnectorID: "1", Currency: "EUR",
			Token: &CdrToken{CountryCode: "NL", PartyID: "ABC", UID: "04A1B2C3D4", Type: "RFID",
				ContractID: "NL-ABC-C00001-X"},
			AuthMethod: "COMMAND", AuthorizationReference: "auth-ref-42",
			StartedAt: at.Add(time.Minute), EndedAt: at.Add(time.Hour), MeterStartWh: 12345, EnergyWh: 1500,
			Status: "COMPLETED",
			Periods: []SessionPeriod{{Start: at.Add(time.Minute),
				Dimensions: []SessionDimension{{Type: "ENERGY", Volume: 1.5}}}},
			LastUpdated: at.Add(time.Hour), BoundaryAt: at.Add(30 * time.Minute), BoundaryWh: 1500,
		}},
		Tokens: []Token{{
			CountryCode: "NL", PartyID: "ABC", UID: "04A1B2C3D4", Type: "RFID", ContractID: "NL-ABC-C00001-X",
			VisualNumber: "NL-ABC-0001", Issuer: "Example eMSP", GroupID: "GRP-1", Valid: true, Whitelist: "ALWAYS",
			Language: "nl", DefaultProfileType: "GREEN",
			EnergyContract: &EnergyContract{SupplierName: "Example Energy", ContractID: "E-1"},
			LastUpdated:    at.Add(-time.Hour),
		}},
		CDRs: []CDR{{
			ID: "1000-C", SessionID: "1000", CountryCode: "DE", PartyID: "EXA",
			StartedAt: at.Add(time.Minute), EndedAt: at.Add(time.Hour),
			Token:      CdrToken{CountryCode: "NL", PartyID: "ABC", UID: "04A1B2C3D4", Type: "RFID", ContractID: "NL-ABC-C00001-X"},
			AuthMethod: "COMMAND", AuthorizationReference: "auth-ref-42",
			Location: CDRLocation{ID: "SITE-01", Name: "Site", Address: "Street 1", City: "Berlin", PostalCode: "10115",
				Country: "DEU", Latitude: "52.520000", Longitude: "13.405000", EVSEUID: "EVSE-1", EVSEID: "DE*EXA*E001*1",
				ConnectorID: "1", ConnectorStandard: "IEC_62196_T2", ConnectorFormat: "CABLE", ConnectorPowerType: "AC_3_PHASE"},
			Currency: "EUR",
			Tariff: CDRTariff{ID: "STATIC-1", EnergyPrice: 3500, TimePrice: 20000, FlatFee: 5000, VAT: 190000,
				EnergyStepSize: 10, TimeStepSize: 60, LastUpdated: at},
			Periods:       []CDRPeriod{{Start: at.Add(time.Minute), EnergyWh: 1500, TimeE4: 9833}},
			TotalCost:     Price{BeforeTaxes: -100, Taxes: []Tax{{Name: "VAT", Percentage: 190000, Amount: -19}}},
			TotalEnergyWh: 1500, TotalEnergy: &Price{BeforeTaxes: 525, Taxes: []Tax{{Name: "VAT", Percentage: 190000, Amount: 100}}},
			TotalTimeE4: 9833, TotalTime: &Price{BeforeTaxes: 1967, Taxes: []Tax{{Name: "VAT", Percentage: 190000, Amount: 374}}},
			TotalFixedCost: &Price{BeforeTaxes: 5000, Taxes: []Tax{{Name: "VAT", Percentage: 190000, Amount: 950}}},
			Credit:         true, CreditReferenceID: "1000", LastUpdated: at.Add(time.Hour),
			Send: CDRSend{State: "accepted", Attempts: 3, LastAttemptAt: at.Add(time.Hour), LastError: "HTTP 503",
				Unconfirmed: true, AcceptedAt: at.Add(time.Hour), Location: "https://emsp.example/ocpi/2.3.0/cdrs/1000-C"},
		}},
		NextChargingProfileID: 8,
		ChargingProfiles: []ChargingProfile{{
			ID:            7,
			ChargePointID: "ALP-HYC-001",
			EVSEUID:       "EVSE-1",
			Purpose:       "Tx",
			StackLevel:    2,
			Unit:          "W",
			Periods:       []ChargingPeriod{{StartSeconds: 60, Limit: 20000.5, Phases: &phases}},
			ValidFrom:     &validFrom,
			ValidTo:       &validTo,
			TransactionID: "1000",
			SetAt:         at.Add(2 * time.Minute),
			Source:        "cli",
		}},
	}
}

// assertNoZeroFields fails for any field left at its zero value, so a field
// added to State later cannot slip past the round-trip test unset.
func assertNoZeroFields(t *testing.T, v reflect.Value, path string) {
	t.Helper()

	switch v.Kind() {
	case reflect.Pointer:
		if v.IsNil() {
			t.Errorf("%s is nil; set it in full()", path)
			return
		}
		assertNoZeroFields(t, v.Elem(), path)
	case reflect.Slice:
		if v.Len() == 0 {
			t.Errorf("%s is empty; set it in full()", path)
		}
		for i := range v.Len() {
			assertNoZeroFields(t, v.Index(i), path+"[]")
		}
	case reflect.Struct:
		if v.Type() == reflect.TypeFor[time.Time]() {
			if v.Interface().(time.Time).IsZero() {
				t.Errorf("%s is zero; set it in full()", path)
			}
			return
		}
		for i := range v.NumField() {
			assertNoZeroFields(t, v.Field(i), path+"."+v.Type().Field(i).Name)
		}
	default:
		if v.IsZero() {
			t.Errorf("%s is zero; set it in full()", path)
		}
	}
}

// assertOnlyFile fails if dir holds anything but the named files: a leftover
// temp file is a leak on every failed write.
func assertOnlyFile(t *testing.T, dir string, names ...string) {
	t.Helper()

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		got = append(got, e.Name())
	}
	if !slices.Equal(got, names) {
		t.Errorf("directory holds %v, want %v", got, names)
	}
}

func mustOpen(t *testing.T, path string) *Store {
	t.Helper()
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return s
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A file written before charging profiles were recorded (version 1) loads
// with no profiles and a zero counter, and the next write migrates it.
func TestOpenMigratesVersion1(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "state.json")
	writeFile(t, path, `{
  "version": 1,
  "next_reservation_id": 4,
  "next_transaction_id": 9,
  "next_remote_start_id": 2,
  "reservations": [],
  "transactions": []
}
`)
	s := mustOpen(t, path)
	st := s.Get()
	if st.Version != Version || st.NextReservationID != 4 || st.NextTransactionID != 9 {
		t.Errorf("version 1 file read as %+v", st)
	}
	if st.NextChargingProfileID != 0 || st.ChargingProfiles == nil || len(st.ChargingProfiles) != 0 {
		t.Errorf("profiles = %#v, counter %d; want an empty list and 0", st.ChargingProfiles, st.NextChargingProfileID)
	}

	if err := s.Update(func(st *State) error { st.NextChargingProfileID = 3; return nil }); err != nil {
		t.Fatal(err)
	}
	data := readFile(t, path)
	for _, want := range []string{`"version": 7`, `"charging_profiles": []`, `"next_charging_profile_id": 3`, `"next_reservation_id": 4`} {
		if !strings.Contains(data, want) {
			t.Errorf("migrated file lacks %s:\n%s", want, data)
		}
	}
}

// A version 2 file has no reservations[].response_registration, which decodes
// as the zero time; it keeps its reservations, and the next write is
// version 5.
func TestOpenMigratesVersion2(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "state.json")
	writeFile(t, path, `{
  "version": 2,
  "next_reservation_id": 4,
  "next_transaction_id": 9,
  "next_remote_start_id": 2,
  "next_charging_profile_id": 5,
  "reservations": [{"id": 3, "charge_point_id": "cp1", "evse_uid": "EVSE-1", "id_tag": "TAG",
    "expires_at": "2030-01-01T00:00:00Z", "created_at": "2029-12-31T00:00:00Z", "source": "ocpi",
    "response_url": "https://emsp.example/result/r1"}],
  "transactions": [],
  "charging_profiles": []
}
`)
	s := mustOpen(t, path)
	st := s.Get()
	if st.Version != 7 || Version != 7 {
		t.Errorf("version = %d (const %d), want 7", st.Version, Version)
	}
	if len(st.Reservations) != 1 || st.Reservations[0].ID != 3 ||
		st.Reservations[0].ResponseURL != "https://emsp.example/result/r1" ||
		!st.Reservations[0].ResponseRegistration.IsZero() || st.NextChargingProfileID != 5 {
		t.Errorf("version 2 file read as %+v", st)
	}

	reg := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := s.Update(func(st *State) error { st.Reservations[0].ResponseRegistration = reg; return nil }); err != nil {
		t.Fatal(err)
	}
	data := readFile(t, path)
	for _, want := range []string{`"version": 7`, `"response_registration": "2030-01-01T00:00:00Z"`, `"next_charging_profile_id": 5`} {
		if !strings.Contains(data, want) {
			t.Errorf("migrated file lacks %s:\n%s", want, data)
		}
	}
	if got := mustOpen(t, path).Get().Reservations[0].ResponseRegistration; !got.Equal(reg) {
		t.Errorf("response_registration read back as %v", got)
	}
}

// A version 1 file still opens and is written as version 5.
func TestOpenWritesVersion1AsCurrent(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "state.json")
	writeFile(t, path, `{"version": 1, "next_reservation_id": 4, "reservations": [], "transactions": []}`)
	s := mustOpen(t, path)
	if err := s.Update(func(st *State) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if data := readFile(t, path); !strings.Contains(data, `"version": 7`) {
		t.Errorf("version 1 file rewritten without version 7:\n%s", data)
	}
}

// A version 3 file has no sessions and no reservation token: it keeps
// everything it had, reads as an empty session history, and is written as
// version 5 with the new fields once they are used.
func TestOpenMigratesVersion3(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "state.json")
	writeFile(t, path, `{
  "version": 3,
  "next_reservation_id": 4,
  "next_transaction_id": 9,
  "next_remote_start_id": 2,
  "next_charging_profile_id": 5,
  "reservations": [{"id": 3, "charge_point_id": "cp1", "evse_uid": "EVSE-1", "id_tag": "TAG",
    "expires_at": "2030-01-01T00:00:00Z", "created_at": "2029-12-31T00:00:00Z", "source": "ocpi"}],
  "transactions": [{"id": "8", "charge_point_id": "cp1", "evse_uid": "EVSE-1", "connector_id": 1,
    "id_tag": "TAG", "meter_start": 100, "started_at": "2029-12-31T01:00:00Z"}],
  "charging_profiles": []
}
`)
	s := mustOpen(t, path)
	st := s.Get()
	if st.Version != 7 || st.Sessions == nil || len(st.Sessions) != 0 || st.CDRs == nil || len(st.CDRs) != 0 {
		t.Errorf("version 3 file read as version %d, sessions %v", st.Version, st.Sessions)
	}
	if len(st.Reservations) != 1 || st.Reservations[0].Token != nil || st.Reservations[0].AuthorizationReference != "" ||
		len(st.Transactions) != 1 || st.NextTransactionID != 9 {
		t.Errorf("version 3 file lost data: %+v", st)
	}

	started := time.Date(2030, 1, 1, 1, 0, 0, 0, time.UTC)
	if err := s.Update(func(st *State) error {
		st.Reservations[0].Token = &CdrToken{CountryCode: "NL", PartyID: "ABC", UID: "TAG", Type: "RFID", ContractID: "NL-ABC-C1"}
		st.Reservations[0].AuthorizationReference = "ref-1"
		st.Sessions = append(st.Sessions, Session{
			ID: "8", ChargePointID: "cp1", TransactionID: "8", EVSEUID: "EVSE-1", Status: "ACTIVE",
			StartedAt: started, LastUpdated: started,
			Periods: []SessionPeriod{{Start: started, Dimensions: []SessionDimension{{Type: "ENERGY", Volume: 1.5}}}},
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"version": 7`, `"authorization_reference": "ref-1"`, `"contract_id": "NL-ABC-C1"`, `"volume": 1.5`} {
		if data := readFile(t, path); !strings.Contains(data, want) {
			t.Errorf("migrated file lacks %s:\n%s", want, data)
		}
	}
	got := mustOpen(t, path).Get()
	if len(got.Sessions) != 1 || got.Sessions[0].Periods[0].Dimensions[0].Volume != 1.5 ||
		got.Reservations[0].Token == nil || got.Reservations[0].Token.ContractID != "NL-ABC-C1" {
		t.Errorf("read back %+v", got)
	}
	// Get deep-copies: changing a copy does not reach the store.
	got.Sessions[0].Periods[0].Dimensions[0].Volume = 99
	got.Reservations[0].Token.UID = "X"
	again := s.Get()
	if again.Sessions[0].Periods[0].Dimensions[0].Volume != 1.5 || again.Reservations[0].Token.UID != "TAG" {
		t.Errorf("Get leaked the store's session or token")
	}
}

// A version 5 file has sessions and no CDRs: it keeps them, reads as an empty
// CDR history, and is written as version 6 once a CDR is added.
func TestOpenMigratesVersion5(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "state.json")
	writeFile(t, path, `{
  "version": 5,
  "next_transaction_id": 9,
  "reservations": [], "transactions": [], "charging_profiles": [],
  "sessions": [{"id": "8", "charge_point_id": "cp1", "transaction_id": "8", "evse_uid": "EVSE-1", "connector_id": 1,
    "currency": "EUR", "auth_method": "COMMAND", "started_at": "2030-01-01T01:00:00Z", "ended_at": "2030-01-01T02:00:00Z",
    "meter_start_wh": 0, "energy_wh": 1500, "status": "COMPLETED", "last_updated": "2030-01-01T02:00:00Z",
    "boundary_at": "2030-01-01T02:00:00Z", "boundary_wh": 1500,
    "charging_periods": [{"start_date_time": "2030-01-01T01:00:00Z", "dimensions": [{"type": "ENERGY", "volume": 1.5}]}]}]
}
`)
	s := mustOpen(t, path)
	st := s.Get()
	if st.Version != 7 || Version != 7 || st.CDRs == nil || len(st.CDRs) != 0 || len(st.Sessions) != 1 || st.NextTransactionID != 9 {
		t.Errorf("version 5 file read as %+v", st)
	}
	at := time.Date(2030, 1, 1, 2, 0, 0, 0, time.UTC)
	if err := s.Update(func(st *State) error {
		st.CDRs = append(st.CDRs, CDR{ID: "8", SessionID: "8", StartedAt: at, EndedAt: at, LastUpdated: at,
			Send: CDRSend{State: "pending"}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	data := readFile(t, path)
	for _, want := range []string{`"version": 7`, `"cdrs": [`, `"state": "pending"`, `"id": "8"`} {
		if !strings.Contains(data, want) {
			t.Errorf("file lacks %s:\n%s", want, data)
		}
	}
	if got := mustOpen(t, path).Get(); len(got.CDRs) != 1 || got.CDRs[0].Send.State != "pending" || len(got.Sessions) != 1 {
		t.Errorf("read back %+v", got)
	}
}

// Get deep-copies the profiles: changing a period does not reach the store.
func TestGetDeepCopiesChargingProfiles(t *testing.T) {
	t.Parallel()

	s := mustOpen(t, filepath.Join(t.TempDir(), "state.json"))
	if err := s.Update(func(st *State) error { *st = full(time.Now()); return nil }); err != nil {
		t.Fatal(err)
	}
	got := s.Get().ChargingProfiles
	*got[0].Periods[0].Phases = 1
	got[0].Periods[0].Limit = 1
	*got[0].ValidTo = time.Time{}
	again := s.Get().ChargingProfiles[0]
	if again.Periods[0].Limit != 20000.5 || *again.Periods[0].Phases != 3 || again.ValidTo.IsZero() {
		t.Errorf("Get leaked the store's profile: %+v", again)
	}
}

func TestOpenMigratesVersion4(t *testing.T) {
	t.Parallel()

	// A version 4 registration has no token_c: it reads as "", which the
	// credentials module takes to mean the configured ocpi.token_c.
	path := filepath.Join(t.TempDir(), "state.json")
	writeFile(t, path, `{
  "version": 4,
  "ocpi": {"registered_at": "2030-01-01T00:00:00Z", "token_b": "tb", "versions_url": "http://x/versions",
    "version": "2.3.0", "endpoints": [], "roles": [{"role": "EMSP", "country_code": "NL", "party_id": "ABC"}]},
  "next_reservation_id": 1, "next_transaction_id": 1, "reservations": [], "transactions": [], "charging_profiles": [], "sessions": []
}
`)
	s := mustOpen(t, path)
	st := s.Get()
	if st.Version != 7 || st.OCPI == nil || st.OCPI.TokenB != "tb" || st.OCPI.TokenC != "" {
		t.Fatalf("version 4 file read as %+v", st)
	}
	if err := s.Update(func(st *State) error { st.OCPI.TokenC = "generated"; return nil }); err != nil {
		t.Fatal(err)
	}
	if data := readFile(t, path); !strings.Contains(data, `"version": 7`) || !strings.Contains(data, `"token_c": "generated"`) {
		t.Errorf("written back:\n%s", data)
	}
}
