# OCPI compliance suite

The compliance suite proves that cpms speaks OCPI 2.3.0 correctly on its own, without any
real partner. It starts three parts together on loopback:

- `cpms run`, the real command, in process;
- the [charger simulator](guides/simulator.md), dialled into it;
- a strict **mock eMSP** (`internal/ocpitest/emsp`), which registers with cpms, pulls from
  it, sends it commands and takes its pushes.

The mock checks every request it receives and every response it gets against the OCPI
specification and records each breach as a *violation*. A scenario fails on any violation
it did not provoke on purpose.

```sh
make compliance     # go test -race -count=1 ./internal/compliance/... ./internal/ocpitest/...
```

`go test ./...`, and so `make test`, `make race` and `make ci`, run it as well. CI runs it as
its own step, "OCPI compliance suite". It uses the ports 19900-19949 and takes a few
seconds.

The mock and its validators are test tooling: a guard test fails if `cmd/cpms` depends on
them.

## What the mock checks

Each rule cites its section of the specification (`file § heading`) in the violation.

| Area | Checks |
|---|---|
| Authorization | `Token` + one space + strict Base64; only the token the mock issued; nothing after unregistering |
| Message ids | `X-Request-ID` and `X-Correlation-ID` on every request, echoed on every response, request ids never reused |
| Routing headers | All four `OCPI-from-*`/`OCPI-to-*` on every request and response of a Functional Module, naming the right parties; none on versions or credentials |
| Format | `Content-Type: application/json`; the response envelope (`status_code`, `status_message`, `timestamp`); `data` one object or a list as the call defines; HTTP status consistent with the OCPI status, and no HTTP error for a request that reached the OCPI layer; HTTP 400 only for a body that is not JSON |
| Pagination | `X-Total-Count`, `X-Limit`, `Link` rel="next" on every page but the last, filters kept in the link, the next offset, `date_from`/`date_to` applied |
| Objects | Every field of every object: cardinality, JSON type, `string(n)` and `CiString(n)` length and characters, enums, DateTime, numbers with at most 4 decimals, URLs, ISO codes |
| Between messages | Client owned object URLs match the object and a registered party; `last_updated` never goes back; a PATCH carries `last_updated` and only for an object PUT before; a `COMPLETED` session does not change; a completed session's `kwh` and a CDR's `total_energy` match their ENERGY periods; a CDR matches its session and its tariff (cost and VAT); a credit CDR negates the original; `authorization_reference` is the one the eMSP gave; a new `TOKEN_C` on every registration and update |
| Duplicates | The same CDR id POSTed twice, a byte-identical PUT, PATCH or command result repeated, a request id reused: recorded as *duplicate*, not *broken* |

Unknown JSON fields are not violations: OCPI forbids rejecting a payload for them. The mock
keeps them as notes (`Notes()`).

A broken object is answered with OCPI status `2001` and not stored, as the specification
advises. A CDR id posted again is answered like the first time, so a CPO retrying after a
lost answer stops.

## Add a scenario

Scenarios are tests in `internal/compliance` (package `compliance_test`). The harness in
`harness_test.go` does the setup; the rig's cleanup stops everything and then fails the
test on every violation the mock recorded.

```go
func TestScenarioSomething(t *testing.T) {
	t.Parallel()
	r := newRig(t)          // mock eMSP + cpms run; options: evses, staticTokenC, extraOCPI, emsp
	r.register()            // the mock registers as the credentials Sender
	r.connectCharger()      // the simulator dials in; every EVSE AVAILABLE
	m := r.emsp

	r.startLocal(1)         // a driver starts on connector 1 (evseUID(1))
	s := m.WaitForSession(t, 0, func(s emsp.SessionRecord) bool { return s.Status() == "ACTIVE" })
	_ = s
}
```

The mock's API, in short (see the package documentation for all of it):

| Use | API |
|---|---|
| Register, update, unregister | `Register`, `UpdateCredentials`, `Unregister`, `CredentialsCall`, `FetchCPOEndpoints` |
| Push Tokens | `Token(uid, type)`, `PutToken`, `PatchToken`, `GetToken` |
| Send commands | `SendCommand(ctx, "START_SESSION", body)` returns the command id; `WaitForCommandResult(t, timeout, id, n)` |
| Pull | `Pull(ctx, module, PullQuery{DateFrom, DateTo, Offset, Limit})`, `GetObject` |
| Any call | `Call(ctx, CallSpec{...})`, validated like the others |
| Real-time authorization | `SetAuthorization(uid, Authorization{Allowed, Reference, Token})`; `AuthRequests()` |
| Faults | `InjectFault(module, method, Fault{Kind, HTTPStatus, OCPIStatus, Delay, Times})`, `SetUnreachable` |
| What arrived | `Sessions()`, `CDRs()`, `RejectedCDRs()`, `LocationUpdates()`, `Commands()`, `Received(module, method)` |
| Waiting | `WaitFor`, `WaitForSession`, `WaitForCDR`, `WaitForLocationUpdate` |
| Violations | `Violations()`, `Consume(match)` for the ones a scenario provokes on purpose, `RequireNoViolations(t)` |

The fault-switch scenarios (`fault_test.go`) arm cpms with `cpms fault arm`, take the violations they
provoked with `Consume` (`Kind` `Broken` or `Duplicate`, per module) and leave everything else to
fail the scenario: see [Send a broken or duplicate message](guides/ocpi-fault-switch.md).

Never loosen a check to get a scenario green: a violation is a finding about cpms (or, after
reading the specification, about the mock). Fix the part that is wrong.

## Readings of the specification

Where the specification leaves room, the mock takes the stricter reading:

- The routing headers are required on every Functional Module message, although the section
  mentions that a peer-to-peer link between single-role parties is the exception: cpms
  cannot know whether its partner is a platform.
- Numbers have at most four decimals ("numbers use 4 decimals").
- URLs must be absolute http(s) URLs.
- The ENERGY of a completed session's or CDR's charging periods adds up to its `kwh` or
  `total_energy`, and a CDR agrees with its session; the specification states the
  definitions, not the sums.
- Costs may differ from the tariff by one cent, as the specification leaves rounding out.
- A response to a request that named no party (one the mock sends before it knows cpms's
  party) needs only the `OCPI-from-*` headers.
- HTTP error statuses are allowed only where the specification names them: 400 for a body that is
  not JSON, 401 for a missing or wrong token, 404 for a `GET` of an object that does not exist, 405
  for a credentials method the registration state does not allow. A scenario lists the one it
  provokes (`CallSpec.AllowHTTP`); the mock also rejects a 400 for valid JSON even where it allowed 400.
  A 405 for a method a Functional Module does not have, a 404 for a path that is no endpoint and a
  413 for a body over the size cap are readings (the specification does not say), and cpms takes them.
- A START_SESSION or RESERVE_NOW that did not take effect (a CommandResponse that is not `ACCEPTED`,
  or a first result such as `EVSE_OCCUPIED` or `REJECTED`) starts no Session, so its
  `authorization_reference` is not one "relevant to this Session". Until the result has arrived,
  or when it is `TIMEOUT` or `FAILED` (which say nothing about whether the station did it: a
  reservation answered too late is held all the same), the reference before it is accepted as
  well as the new one.
- A Session with status `RESERVATION` ("charging has not yet started") has no energy and no
  charging periods, and a session that has left it does not come back. The Reservation section says
  `RESERVED`, which is not a `SessionStatus`; the enum's `RESERVATION` is the one taken.
