package tokens

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/wolffseb/cli-cpms/internal/core"
	"github.com/wolffseb/cli-cpms/internal/ocpi/client"
	"github.com/wolffseb/cli-cpms/internal/ocpi/credentials"
	"github.com/wolffseb/cli-cpms/internal/state"
)

// Registration is the part of the credentials module the authorizer reads, at
// call time. Client must be the routed one, which adds the routing headers of a
// functional module (*credentials.Registrar's is). *credentials.Registrar satisfies it.
type Registration interface {
	Registration() *state.OCPIRegistration
	Client() *client.Client
	// Begin scopes a call to the registration read from Registration, see
	// credentials.Registrar.Begin.
	Begin(ctx context.Context, registration time.Time) (context.Context, context.CancelFunc, bool)
}

// AuthorizerOptions configure an Authorizer.
type AuthorizerOptions struct {
	Registration Registration
	Log          *slog.Logger
}

// Authorizer asks the partner's Tokens SENDER interface whether a card may be
// used here, the "real-time authorization" of mod_tokens.asciidoc:
//
//	POST {tokens SENDER url}/{token_uid}/authorize?type=RFID
//	{ "location_id": "SITE-01", "evse_uids": ["ALP-HYC-001-1"] }
//
// It is a core.RealTimeAuthorizer once its Authorize method is set on core.
// It is a client only: it takes no part in what the station is told, which
// core decides from what it returns.
type Authorizer struct {
	opts AuthorizerOptions
	log  *slog.Logger
}

// NewAuthorizer builds an Authorizer.
func NewAuthorizer(opts AuthorizerOptions) (*Authorizer, error) {
	if opts.Registration == nil {
		return nil, errors.New("tokens: Registration is required")
	}
	a := &Authorizer{opts: opts, log: opts.Log}
	if a.log == nil {
		a.log = slog.Default()
	}
	return a, nil
}

// locationReferences is OCPI's LocationReferences.
type locationReferences struct {
	LocationID string   `json:"location_id"`
	EVSEUIDs   []string `json:"evse_uids,omitempty"`
}

// authorizationInfo is the part of OCPI's AuthorizationInfo cpms reads. The
// token is read loosely: what matters is who it names.
type authorizationInfo struct {
	Allowed                *string             `json:"allowed"`
	Token                  *authorizationToken `json:"token"`
	Location               *locationReferences `json:"location"`
	AuthorizationReference string              `json:"authorization_reference"`
}

type authorizationToken struct {
	CountryCode string `json:"country_code"`
	PartyID     string `json:"party_id"`
	UID         string `json:"uid"`
	Type        string `json:"type"`
	ContractID  string `json:"contract_id"`
}

// Authorize asks the partner. It returns core.ErrRealTimeUnavailable when
// there is nobody to ask, core.ErrRealTimeOffline when the partner could not
// be reached, and otherwise the partner's answer: a "not allowed" is an answer,
// and so is HTTP 404 or 2004, which is how an unknown token is told.
func (a *Authorizer) Authorize(ctx context.Context, req core.RealTimeRequest) (core.RealTimeAnswer, error) {
	reg := a.opts.Registration.Registration()
	if reg == nil {
		return core.RealTimeAnswer{}, core.ErrRealTimeUnavailable
	}
	endpoint, ok := credentials.TokensEndpoint(reg)
	if !ok {
		return core.RealTimeAnswer{}, fmt.Errorf("%w: the partner lists no tokens SENDER endpoint", core.ErrRealTimeUnavailable)
	}

	// {tokens_endpoint_url}{token_uid}/authorize[?type={type}]: the type is
	// RFID, which is what a card reader reads.
	target := strings.TrimRight(endpoint, "/") + "/" + url.PathEscape(req.IDTag) + "/authorize?type=" + core.TokenTypeRFID
	body := locationReferences{LocationID: req.LocationID, EVSEUIDs: req.EVSEUIDs}
	bctx, done, ok := a.opts.Registration.Begin(ctx, reg.RegisteredAt)
	if !ok {
		return core.RealTimeAnswer{}, core.ErrRealTimeUnavailable
	}
	defer done()
	resp, err := a.opts.Registration.Client().Post(bctx, target, body)
	if err != nil && bctx.Err() != nil && ctx.Err() == nil {
		// The registration ended with the request on the wire: it was
		// cancelled, and there is nobody to ask any more.
		return core.RealTimeAnswer{}, fmt.Errorf("%w: the registration ended", core.ErrRealTimeUnavailable)
	}
	if err != nil {
		var oe *client.Error
		if !errors.As(err, &oe) {
			// Nothing came back: refused, unreachable, timed out.
			return core.RealTimeAnswer{}, fmt.Errorf("%w: %v", core.ErrRealTimeOffline, err)
		}
		if oe.HTTPStatus >= 500 || oe.StatusCode/1000 == 3 {
			return core.RealTimeAnswer{}, fmt.Errorf("%w: %v", core.ErrRealTimeOffline, err)
		}
		// 404 and 2004 ("If the token is not known, the response SHALL
		// contain the status code: 2004: Unknown Token"), 2002, any other
		// refusal: the partner did not allow it.
		return core.RealTimeAnswer{Status: fmt.Sprintf("HTTP %d, status_code %d", oe.HTTPStatus, oe.StatusCode)}, nil
	}

	var info authorizationInfo
	if err := resp.DecodeData(&info); err != nil {
		return core.RealTimeAnswer{}, err
	}
	return a.answer(req, info)
}

// answer turns the partner's AuthorizationInfo into what core needs, holding
// it against the request.
func (a *Authorizer) answer(req core.RealTimeRequest, info authorizationInfo) (core.RealTimeAnswer, error) {
	if info.Allowed == nil {
		return core.RealTimeAnswer{}, errors.New("the answer has no allowed")
	}
	ans := core.RealTimeAnswer{Status: *info.Allowed}
	// AllowedType: "ALLOWED This Token is allowed to charge (at this
	// location)". Every other value, known or not, is no.
	if *info.Allowed != "ALLOWED" {
		return ans, nil
	}

	// The answer is about one token, and it has to be ours: a different uid
	// is not an answer to this question. A missing token is let through: the
	// session then names the token cpms was pushed, if any.
	if t := info.Token; t != nil {
		if !strings.EqualFold(t.UID, req.IDTag) {
			a.log.Warn("the partner's authorization is for another token", "asked", req.IDTag, "answered", t.UID)
			ans.Status = "answer for another token"
			return ans, nil
		}
		ans.Token = core.CdrToken{CountryCode: t.CountryCode, PartyID: t.PartyID, UID: t.UID, Type: t.Type, ContractID: t.ContractID}
	}

	// "Only the EVSEs the EV driver is allowed to charge at are returned."
	// So an answer naming other EVSEs only, or another location, is not
	// permission for this one.
	if loc := info.Location; loc != nil {
		if !strings.EqualFold(loc.LocationID, req.LocationID) {
			ans.Status = "ALLOWED at another location"
			return ans, nil
		}
		if len(loc.EVSEUIDs) > 0 && len(req.EVSEUIDs) > 0 && !anyOf(loc.EVSEUIDs, req.EVSEUIDs) {
			ans.Status = "ALLOWED at other EVSEs"
			return ans, nil
		}
	}

	// authorization_reference is a CiString(36): one that cannot go into the
	// session is left out rather than making the session invalid.
	if ref := info.AuthorizationReference; ref != "" {
		if ciString(ref, 36) {
			ans.Reference = ref
		} else {
			a.log.Warn("ignoring an authorization_reference that is not a CiString(36)", "id_tag", req.IDTag)
		}
	}
	ans.Allowed = true
	return ans, nil
}

func anyOf(have, want []string) bool {
	for _, h := range have {
		for _, w := range want {
			if strings.EqualFold(h, w) {
				return true
			}
		}
	}
	return false
}
