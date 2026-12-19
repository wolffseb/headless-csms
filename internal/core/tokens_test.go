package core_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/wolffseb/cli-cpms/internal/core"
	"github.com/wolffseb/cli-cpms/internal/statetest"
)

func pushed(uid string, whitelist core.WhitelistType, valid bool) core.Token {
	return core.Token{
		CountryCode: "NL", PartyID: "ABC", UID: uid, Type: "RFID", ContractID: "NL-ABC-C" + uid,
		Issuer: "Example eMSP", Valid: valid, Whitelist: whitelist, LastUpdated: t0,
	}
}

// mod_tokens.asciidoc, "WhitelistType enum" and the note above its table: "The
// validity of a Token has no influence on this", and what each value allows.
//
//	ALWAYS          whitelisted, real-time authorization "is not possible/allowed"
//	ALLOWED         "It is allowed to whitelist the token"
//	ALLOWED_OFFLINE real-time normally; whitelist only when the eMSP is offline
//	NEVER           "Whitelisting is forbidden"
//
// So without an eMSP to ask (this branch), only a valid ALWAYS or ALLOWED token
// is accepted at the station; every other one is refused rather than guessed
// at. A token that is not valid is refused whatever its whitelist.
func TestPushedTokenIsAcceptedOnlyAsItsWhitelistAllows(t *testing.T) {
	t.Parallel()

	tests := []struct {
		whitelist core.WhitelistType
		valid     bool
		want      bool
	}{
		{core.WhitelistAlways, true, true},
		{core.WhitelistAllowed, true, true},
		{core.WhitelistAllowedOffline, true, false},
		{core.WhitelistNever, true, false},
		{core.WhitelistAlways, false, false},
		{core.WhitelistAllowed, false, false},
		{core.WhitelistAllowedOffline, false, false},
		{core.WhitelistNever, false, false},
	}
	for _, tc := range tests {
		t.Run(fmt.Sprintf("%s valid=%v", tc.whitelist, tc.valid), func(t *testing.T) {
			t.Parallel()
			svc, _ := tagRig(t)
			if _, err := svc.PutToken(pushed("04A1B2C3D4", tc.whitelist, tc.valid)); err != nil {
				t.Fatal(err)
			}
			ok, until := svc.TagAuthorisation("04A1B2C3D4")
			if ok != tc.want {
				t.Errorf("TagAuthorisation = %v, want %v", ok, tc.want)
			}
			if !until.IsZero() {
				t.Errorf("a whitelisted token has an end %v, want none", until)
			}
		})
	}
}

// OCPP idTags compare case-insensitively (OCPP 1.6 section 7.15), and only an
// RFID token is something a card reader can present.
func TestPushedTokenMatchesTheIDTagWithoutCaseAndOnlyForRFID(t *testing.T) {
	t.Parallel()
	svc, _ := tagRig(t)

	app := pushed("APP-USER-1", core.WhitelistAlways, true)
	app.Type = "APP_USER"
	for _, tok := range []core.Token{pushed("04a1b2c3d4", core.WhitelistAlways, true), app} {
		if _, err := svc.PutToken(tok); err != nil {
			t.Fatal(err)
		}
	}
	for tag, want := range map[string]bool{"04A1B2C3D4": true, "04a1b2c3d4": true, "APP-USER-1": false, "04A1B2C3D5": false} {
		if got := svc.TagAuthorised(tag); got != want {
			t.Errorf("TagAuthorised(%q) = %v, want %v", tag, got, want)
		}
	}
}

// Two parties' RFID tokens with one uid: cpms cannot tell whose card it is, so
// it does not whitelist it for either.
func TestAnAmbiguousUIDIsNotWhitelisted(t *testing.T) {
	t.Parallel()
	svc, _ := tagRig(t)

	a, b := pushed("04A1B2C3D4", core.WhitelistAlways, true), pushed("04A1B2C3D4", core.WhitelistAlways, true)
	b.PartyID = "XYZ"
	for _, tok := range []core.Token{a, b} {
		if _, err := svc.PutToken(tok); err != nil {
			t.Fatal(err)
		}
	}
	if svc.TagAuthorised("04A1B2C3D4") {
		t.Error("a card two parties claim was accepted")
	}
	if _, ok := svc.RFIDToken("04A1B2C3D4"); ok {
		t.Error("RFIDToken resolved an ambiguous uid")
	}
}

// PUT replaces, PATCH goes through UpdateToken: the identity of a token is
// (country_code, party_id, uid, type) and the first three are CiStrings.
func TestPutAndUpdateToken(t *testing.T) {
	t.Parallel()
	svc, _ := tagRig(t)

	created, err := svc.PutToken(pushed("04A1B2C3D4", core.WhitelistAlways, true))
	if err != nil || !created {
		t.Fatalf("first PutToken = %v, %v, want created", created, err)
	}
	again := pushed("04a1b2c3d4", core.WhitelistNever, true)
	created, err = svc.PutToken(again)
	if err != nil || created {
		t.Fatalf("PutToken of the same token in another case = %v, %v, want replaced", created, err)
	}
	if n := len(svc.Tokens()); n != 1 {
		t.Fatalf("%d tokens, want 1", n)
	}

	k := core.NewTokenKey("nl", "abc", "04A1B2C3D4", "RFID")
	got, found, err := svc.UpdateToken(k, func(tok core.Token) (core.Token, error) {
		tok.Valid = false
		return tok, nil
	})
	if err != nil || !found || got.Valid || got.UID != "04a1b2c3d4" {
		t.Errorf("UpdateToken = %+v, %v, %v", got, found, err)
	}
	if _, found, _ := svc.UpdateToken(core.NewTokenKey("NL", "ABC", "NOBODY", "RFID"), func(tok core.Token) (core.Token, error) {
		t.Error("fn was called for an unknown token")
		return tok, nil
	}); found {
		t.Error("UpdateToken found an unknown token")
	}
	// A failing fn leaves the token as it was.
	_, _, err = svc.UpdateToken(k, func(tok core.Token) (core.Token, error) {
		tok.Issuer = "changed"
		return tok, fmt.Errorf("no")
	})
	if err == nil {
		t.Error("UpdateToken swallowed the error of fn")
	}
	if tok, _ := svc.Token(k); tok.Issuer != "Example eMSP" {
		t.Errorf("a failed update changed the token: %+v", tok)
	}
}

// The caller gets copies: changing one does not change the stored token.
func TestTokensAreCopied(t *testing.T) {
	t.Parallel()
	svc, _ := tagRig(t)
	tok := pushed("04A1B2C3D4", core.WhitelistAlways, true)
	tok.EnergyContract = &core.EnergyContract{SupplierName: "A"}
	if _, err := svc.PutToken(tok); err != nil {
		t.Fatal(err)
	}
	tok.EnergyContract.SupplierName = "B"
	got, _ := svc.Token(tok.Key())
	got.EnergyContract.SupplierName = "C"
	if again, _ := svc.Token(tok.Key()); again.EnergyContract.SupplierName != "A" {
		t.Errorf("stored supplier = %q, want A", again.EnergyContract.SupplierName)
	}
}

// The retention cap keeps the tokens written last, and a token written again
// counts as written last.
func TestTokensAreCapped(t *testing.T) {
	t.Parallel()
	// No store: every write of state.json would carry thousands of tokens.
	svc := core.New(testConfig())
	t.Cleanup(svc.Close)

	for i := 0; i < core.MaxTokens+5; i++ {
		if _, err := svc.PutToken(pushed(fmt.Sprintf("UID%06d", i), core.WhitelistAlways, true)); err != nil {
			t.Fatal(err)
		}
		if i == core.MaxTokens-1 {
			// Refresh the oldest just before the cap is passed.
			if _, err := svc.PutToken(pushed("UID000000", core.WhitelistAlways, true)); err != nil {
				t.Fatal(err)
			}
		}
	}
	all := svc.Tokens()
	if len(all) != core.MaxTokens {
		t.Fatalf("%d tokens kept, want %d", len(all), core.MaxTokens)
	}
	for _, uid := range []string{"UID000000", fmt.Sprintf("UID%06d", core.MaxTokens+4)} {
		if _, ok := svc.RFIDToken(uid); !ok {
			t.Errorf("%s was dropped", uid)
		}
	}
	// UID000001 was written longest ago once UID000000 was refreshed.
	if _, ok := svc.RFIDToken("UID000001"); ok {
		t.Error("UID000001 was kept over newer tokens")
	}
}

// Tokens are in state.json and come back with every field.
func TestTokensSurviveARestartInCore(t *testing.T) {
	t.Parallel()
	store := statetest.New(t)
	r := newSessionRig(t, store)

	tok := pushed("04A1B2C3D4", core.WhitelistAllowed, true)
	tok.VisualNumber, tok.GroupID, tok.Language, tok.DefaultProfileType = "V-1", "G-1", "de", "CHEAP"
	tok.EnergyContract = &core.EnergyContract{SupplierName: "S", ContractID: "C"}
	tok.LastUpdated = time.Date(2030, 5, 6, 7, 8, 9, 500_000_000, time.UTC)
	if _, err := r.svc.PutToken(tok); err != nil {
		t.Fatal(err)
	}
	if _, err := r.svc.PutToken(pushed("04A1B2C3D5", core.WhitelistNever, false)); err != nil {
		t.Fatal(err)
	}

	again := newSessionRig(t, store)
	got := again.svc.Tokens()
	if len(got) != 2 || got[0].UID != "04A1B2C3D4" || got[1].UID != "04A1B2C3D5" {
		t.Fatalf("tokens after a restart: %+v", got)
	}
	g := got[0]
	tok.LastUpdated = tok.LastUpdated.UTC()
	if g.VisualNumber != "V-1" || g.GroupID != "G-1" || g.Language != "de" || g.DefaultProfileType != "CHEAP" ||
		g.EnergyContract == nil || *g.EnergyContract != *tok.EnergyContract || !g.LastUpdated.Equal(tok.LastUpdated) ||
		g.Whitelist != core.WhitelistAllowed || !g.Valid {
		t.Errorf("token after a restart = %+v, want %+v", g, tok)
	}
}

// A session started with a pushed RFID token carries it as cdr_token, and
// cpms asked nobody: auth_method is WHITELIST (mod_cdrs.asciidoc, AuthMethod:
// "Whitelist used for authentication, no request to the eMSP has been
// performed").
func TestSessionStartedWithAPushedTokenCarriesIt(t *testing.T) {
	t.Parallel()
	r := newSessionRig(t, statetest.New(t))
	if _, err := r.svc.PutToken(pushed("04A1B2C3D4", core.WhitelistAlways, true)); err != nil {
		t.Fatal(err)
	}

	r.start("1", 1, "04a1b2c3d4", 0)
	se := r.session(t, "1")
	want := core.CdrToken{CountryCode: "NL", PartyID: "ABC", UID: "04A1B2C3D4", Type: "RFID", ContractID: "NL-ABC-C04A1B2C3D4"}
	if se.Token == nil || *se.Token != want || se.AuthMethod != core.AuthWhitelist || se.AuthorizationReference != "" {
		t.Errorf("session token %+v, method %s, reference %q; want %+v, WHITELIST, none", se.Token, se.AuthMethod, se.AuthorizationReference, want)
	}
	if !se.Shareable() {
		t.Error("the session cannot be shared")
	}
}

// A START_SESSION's own token and method win over a pushed token with the
// same uid: the last method counts ("The last method SHALL be used in the
// CDR", mod_cdrs.asciidoc, auth_method).
func TestACommandsAuthorizationWinsOverTheWhitelist(t *testing.T) {
	t.Parallel()
	r := newSessionRig(t, statetest.New(t))
	if _, err := r.svc.PutToken(pushed("04A1B2C3D4", core.WhitelistAlways, true)); err != nil {
		t.Fatal(err)
	}
	r.svc.GrantAuthorization(core.Authorization{
		IDTag: "04A1B2C3D4", Token: emspToken, Method: core.AuthCommand, Reference: "ref-1",
	}, core.TagGrantWindow)

	r.start("1", 1, "04A1B2C3D4", 0)
	se := r.session(t, "1")
	if se.Token == nil || *se.Token != emspToken || se.AuthMethod != core.AuthCommand || se.AuthorizationReference != "ref-1" {
		t.Errorf("session = %+v", se)
	}
}

// A card cpms accepts for its own reasons (auth.id_tags) that is also one of
// the eMSP's is still the eMSP's: the session names it.
func TestAConfiguredTagThatIsAPushedTokenNamesIt(t *testing.T) {
	t.Parallel()
	r := newSessionRig(t, statetest.New(t))
	if _, err := r.svc.PutToken(pushed("04A1B2C3D4", core.WhitelistNever, true)); err != nil {
		t.Fatal(err)
	}
	r.start("1", 1, "04A1B2C3D4", 0)
	if se := r.session(t, "1"); se.Token == nil || se.Token.UID != "04A1B2C3D4" || se.AuthMethod != core.AuthWhitelist {
		t.Errorf("session = %+v", se)
	}
	r.start("2", 2, "NOT-PUSHED", 0)
	if se := r.session(t, "2"); se.Token != nil {
		t.Errorf("a tag nobody pushed got the token %+v", se.Token)
	}
}
