package v16_test

import (
	"fmt"
	"testing"

	"github.com/wolffseb/cli-cpms/internal/core"
	"github.com/wolffseb/cli-cpms/internal/ocpp/v16"
)

// A station asks about an RFID card the eMSP pushed. mod_tokens.asciidoc,
// "WhitelistType enum": ALWAYS and ALLOWED may be accepted without asking the
// eMSP; ALLOWED_OFFLINE and NEVER "shall" be authorized in real time, which
// needs the eMSP to be asked and is not built here, so such a card is refused
// rather than guessed at; and a token that is not valid is not accepted from
// the whitelist (core.Token.Whitelistable). The idTag is the token's uid,
// compared without case (OCPP 1.6 section 7.15).
func TestPushedTokensAtTheStation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		whitelist core.WhitelistType
		valid     bool
		want      string
	}{
		{core.WhitelistAlways, true, v16.AuthAccepted},
		{core.WhitelistAllowed, true, v16.AuthAccepted},
		{core.WhitelistAllowedOffline, true, v16.AuthInvalid},
		{core.WhitelistNever, true, v16.AuthInvalid},
		{core.WhitelistAlways, false, v16.AuthInvalid},
		{core.WhitelistAllowed, false, v16.AuthInvalid},
		{core.WhitelistAllowedOffline, false, v16.AuthInvalid},
		{core.WhitelistNever, false, v16.AuthInvalid},
	}
	for _, tc := range tests {
		t.Run(fmt.Sprintf("%s valid=%v", tc.whitelist, tc.valid), func(t *testing.T) {
			t.Parallel()
			h, svc := newHandler(t)
			svc.Connected(testCP)
			if _, err := svc.PutToken(core.Token{
				CountryCode: "NL", PartyID: "ABC", UID: "NL-ABC-CARD1", Type: "RFID", ContractID: "NL-ABC-C00012345-X",
				Issuer: "Example eMSP", Valid: tc.valid, Whitelist: tc.whitelist,
			}); err != nil {
				t.Fatal(err)
			}

			for _, tag := range []string{"NL-ABC-CARD1", "nl-abc-card1"} {
				a := call[v16.AuthorizeConf](t, h, v16.ActionAuthorize, v16.AuthorizeReq{IDTag: tag})
				if a.IDTagInfo.Status != tc.want {
					t.Errorf("Authorize(%q) = %s, want %s", tag, a.IDTagInfo.Status, tc.want)
				}
				if a.IDTagInfo.ExpiryDate != "" {
					t.Errorf("Authorize(%q) carries expiryDate %s: a whitelisted card has no end", tag, a.IDTagInfo.ExpiryDate)
				}
			}
			s := call[v16.StartTransactionConf](t, h, v16.ActionStartTransaction, v16.StartTransactionReq{ConnectorID: 1, IDTag: "NL-ABC-CARD1"})
			if s.IDTagInfo.Status != tc.want {
				t.Errorf("StartTransaction = %s, want %s", s.IDTagInfo.Status, tc.want)
			}
			if tc.want == v16.AuthInvalid {
				return
			}
			// The session carries the token, and cpms asked nobody.
			se, ok := svc.Session(fmt.Sprint(s.TransactionID))
			if !ok || se.Token == nil || se.Token.UID != "NL-ABC-CARD1" || se.Token.ContractID != "NL-ABC-C00012345-X" ||
				se.AuthMethod != core.AuthWhitelist {
				t.Errorf("session = %+v (found %v), want the token with auth_method WHITELIST", se, ok)
			}
		})
	}
}

// A pushed token that was invalidated by a PATCH stops being accepted.
func TestAnInvalidatedTokenIsNoLongerAccepted(t *testing.T) {
	t.Parallel()
	h, svc := newHandler(t)
	tok := core.Token{
		CountryCode: "NL", PartyID: "ABC", UID: "NL-ABC-CARD1", Type: "RFID", ContractID: "NL-ABC-C1",
		Issuer: "Example eMSP", Valid: true, Whitelist: core.WhitelistAlways,
	}
	if _, err := svc.PutToken(tok); err != nil {
		t.Fatal(err)
	}
	authorize := func() string {
		return call[v16.AuthorizeConf](t, h, v16.ActionAuthorize, v16.AuthorizeReq{IDTag: "NL-ABC-CARD1"}).IDTagInfo.Status
	}
	if got := authorize(); got != v16.AuthAccepted {
		t.Fatalf("Authorize = %s, want Accepted", got)
	}
	if _, _, err := svc.UpdateToken(tok.Key(), func(c core.Token) (core.Token, error) { c.Valid = false; return c, nil }); err != nil {
		t.Fatal(err)
	}
	if got := authorize(); got != v16.AuthInvalid {
		t.Errorf("Authorize after the token was invalidated = %s, want Invalid", got)
	}
}
