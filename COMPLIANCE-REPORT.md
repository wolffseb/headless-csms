# OCPI compliance report

Run of 18–19 December 2026, against `main` at `736d3f4` (#117).

## State

**Finished.** Every scenario on the list runs in CI and is green on Ubuntu and macOS. The
suite is one command, `make compliance`; `go test ./...` runs it too, and CI has a step named
"OCPI compliance suite". The README says how to run it.

Three things to know first:

- **OCPI 2.2.1 was not tested.** headless-csms implements only 2.3.0, so there was nothing to
  run 2.2.1 against. Adding a second version was not in the list of features.
- **The run took far longer than a night.** The container restarted once and about nine and a
  half hours were lost.
- **Issue #44 stays open**, with two of its five gaps not fully closed (below).

## Scenarios (OCPI 2.3.0)

All pass. 2.2.1: not run, for the reason above.

| Scenario | Tests in `internal/compliance` |
|---|---|
| Versions and credentials handshake, both directions | `TestScenarioRegistration`, `TestScenarioRegistrationErrors`, `TestScenarioRegistrationStaticTokenC` |
| A session from start to stop: Session `PUT`, `PATCH`es, final `PATCH`, then the CDR | `TestScenarioCDRAfterASession` |
| `START_SESSION` and `RESERVE_NOW` with the `authorization_reference` carried through | `TestScenarioCDRAfterASession`, `TestScenarioCDRAfterReserveNow`, `TestScenarioReservationRedeemed`, `TestScenarioReservationCancelled`, `TestScenarioReservationExpires`, `TestScenarioStartSessionOnABusyEVSE` |
| Real-time authorization: allowed, blocked, unknown token, eMSP unreachable | `TestScenarioRealTimeAuthorization`, `TestScenarioRealTimeAuthorizationFaults` |
| A Token pushed by the eMSP, then used at the charger | `TestScenarioTokensPushedAndUsed` |
| The eMSP pulling Sessions and CDRs with a date range, across several pages | `TestScenarioPullSessionsAndCDRs`, `TestScenarioPullRequestsThatAreWrong` |
| The eMSP answering with an error or timing out: retries, no duplicate CDR | `TestScenarioCDRRetriesAfterErrors`, `TestScenarioCDRWaitsForTheEMSP`, `TestScenarioCDRTimeout` |
| A re-sent CDR and a credit CDR | `TestScenarioCDRResendAndCredit` |
| The fault switch: a broken and a duplicate message on demand, recorded as such | `TestScenarioFaultBrokenSession`, `TestScenarioFaultDuplicateSessionPut`, `TestScenarioFaultDuplicateSessionPatch`, `TestScenarioFaultBrokenCDR`, `TestScenarioFaultDuplicateCDR`, `TestScenarioFaultBrokenLocationsPatch`, `TestScenarioFaultOffByDefaultAndCleared` |

Added beyond the list, because the suite or an issue called for them: `TestScenarioLocations`,
`TestScenarioLocationsPushRepeatedSessions`, `TestScenarioInvalidRequests`,
`TestScenarioReplayedMeterValuesKeepTheirTimes`, `TestScenarioStartTransactionSentTwice`,
`TestScenarioReservationRedeemedAfterATimeout`.

"Both directions" of the handshake: headless-csms can only be the receiver of a registration.
The scenario covers the requests both ways within that one flow: the mock calls headless-csms
with TOKEN_A and TOKEN_C, and headless-csms calls the mock back with TOKEN_B.

## Violations found

| # | Violation | Part wrong | Specification | Fixed in |
|---|---|---|---|---|
| 1 | No routing headers (`OCPI-from-*`, `OCPI-to-*`) on Locations and Commands responses, status PATCHes and command results | headless-csms | transport_and_format.asciidoc, Message Routing Headers | #100 |
| 2 | The same TOKEN_C after a credentials `PUT` and after a new registration; the old token stayed valid | headless-csms | credentials.asciidoc, POST Method, PUT Method | #101 |
| 3 | The same EVSE status `PATCH` sent twice when one EVSE had several sessions in a row | headless-csms | mod_locations.asciidoc, introduction: "only actual changes should be pushed" | #104 |
| 4 | HTTP 400 for requests that were valid JSON but invalid as credentials, commands or list parameters; HTTP 400 for valid JSON of the wrong shape; HTTP 500 for a store failure | headless-csms | status_codes.asciidoc, Status codes | #105 |
| 5 | A 405 on a Functional Module path without routing headers | headless-csms | transport_and_format.asciidoc, Message Routing Headers | #105 |
| 6 | A request to the partner could still go out after it had unregistered (seen once in 90 soak runs, as a Locations `PATCH`) | headless-csms, all five senders | credentials.asciidoc, DELETE Method | #110 |
| 7 | `PATCH` of an unknown Token answered HTTP 404 | headless-csms (new Tokens module, before merge) | status_codes.asciidoc, Status codes | #107 |
| 8 | A reservation did not create a Session | headless-csms | mod_commands.asciidoc, ReserveNow; mod_sessions.asciidoc, Reservation | #113 |
| 9 | After a reservation was redeemed, the Session's `start_date_time` moved to before the reservation's start | headless-csms (new code, before merge) | mod_sessions.asciidoc, Session object | #113 |
| 10 | A `StartTransaction` the station sent twice made a second Session and ended the first as superseded | headless-csms | one Session per charging session; issue #44 gap 5 | #117 |
| 11 | Of several meter values in one OCPP message only the last became a charging period | headless-csms | mod_sessions.asciidoc, ChargingPeriod; issue #44 gap 2 | #117 |
| 12 | A reservation headless-csms had already ended, redeemed by the station offline, gave a Session without token that was never sent | headless-csms | mod_commands.asciidoc, ReserveNow; issue #44 gap 4 | #117 |
| 13 | A 401 to a request that named no party had no `OCPI-to-*` headers | the mock: it had named no party itself | transport_and_format.asciidoc, Message Routing Headers | #102 |
| 14 | A `START_SESSION` that ended `EVSE_OCCUPIED` was counted as the reference the running Session must carry | the mock | mod_sessions.asciidoc, Session, `authorization_reference` | #116 |
| 15 | A CDR whose `total_energy` had the wrong type also got a second, bogus cost violation | the mock | — | #112 |

#6 is closed by construction and by a deterministic test per sender. The original failure was
not re-observed as fixed in a soak, and there is no compliance scenario for it: the bad
ordering could not be forced from outside.

Four of the specification's own example files contradict its text (`cdr_example.json`,
`location_put_example_add_evse.json`, `tariff_put_example.json`,
`session_example_2_short_finished.json`). They are pinned in
`internal/ocpitest/ocpischema/examples_test.go`.

## Pull requests

All merged, each with CI green on Ubuntu and macOS. None left open.

| PR | What |
|---|---|
| #98 | Simulator: tap a card, plug in, stop locally; three station races (part of #92) |
| #99 | Sessions sender (ENG-802) |
| #100 | Routing headers on Functional Modules |
| #101 | A new TOKEN_C on every credentials POST and PUT |
| #102 | Mock eMSP and the compliance suite, `make compliance`, CI step |
| #103 | Two timing races in the Sessions sender tests |
| #104 | No repeated EVSE status PATCH |
| #105 | HTTP 200 with a 2xxx code for invalid requests |
| #106 | CDR sender, `cpms cdr list/resend/credit`, static tariff (ENG-807) |
| #107 | Tokens receiver (ENG-919) |
| #108 | Real-time authorization (ENG-808), #44 gap 1 |
| #109 | A flaky CDR compliance scenario |
| #110 | End every call to a partner when its registration ends |
| #111 | Sessions and CDRs sender interfaces, `GET` (ENG-919) |
| #112 | Fault switch, `cpms fault` (ENG-919) |
| #113 | A reservation is a Session with status `RESERVATION` |
| #114 | Flaky TUI shutdown tests (predate this run; they blocked CI) |
| #115 | Flaky `TestTwoChargersOnOneRun` and three tests with the same race |
| #116 | `cpms start` pre-checks; closes #92 |
| #117 | Offline replay: batched readings, repeated starts, late redemptions (#44) |

#99 and the simulator PR #98 were merged before the suite existed, so they were checked by CI
only; the suite has run against their code on every pull request since #102.

Not merged by me, not touched: #95 and #96 (docs, opened before this run).

## Related issues

| Issue | State |
|---|---|
| #92 Start pre-checks and simulator gaps | **Closed.** Simulator part in #98, `cpms start` part in #116 |
| #44 Transactions replayed by a station that was offline | **Open**, with a status comment. Gaps 1, 2 and 5 are fixed (#108, #99, #117). Gap 3 is not fixed by decision: a `StopTransaction` for a transaction never seen starting is still accepted and makes no Session or CDR, because start time, token and EVSE would be invented; its values are now logged. Gap 4 is fixed with limits: the memory of ended reservations is lost on a restart, and reservations without an eMSP token are not covered |
| #45 Simulator `--slow-delay`, #46 simulator Basic Auth | Left open. Simulator features no scenario needed |
| #79 Push UNKNOWN on shutdown, #80 resend an unanswered CancelReservation | Left open. Both carry `awaiting-review`, which in this repository means not to be started |
| #82 `cpms run --mode`, #81 second Ctrl-C, #18–#21, #11, #5, #85, #87, #88 | Unrelated to this work; not touched |

The Linear tickets ENG-802, ENG-807, ENG-808 and ENG-919 were not updated.

## Choices where the specification is open

- **Routing headers** are always sent on Functional Modules; the exception the text mentions
  for single-role parties is not used.
- **A `PATCH` adds charging periods** (mod_sessions.asciidoc), so only new periods are sent,
  and after any failed `PATCH` the next request is a `PUT` of the whole Session.
- **A session without an eMSP token is not sent** and gets no CDR: `cdr_token` is required and
  a tag known only from `auth.id_tags` has none.
- **Session id** is the OCPP transaction id; for a session that redeems an OCPI reservation it
  is `RES-<reservation id>`, because the reservation's Session continues as the same object.
- **`RESERVED` or `RESERVATION`:** the Reservation text says `RESERVED`, the enum has only
  `RESERVATION`. The enum is used.
- **No CDR for a reservation that was never used.** The text makes it optional.
- **Price** is the 2.3.0 form, `{before_taxes, taxes[]}`. Arithmetic is in ten-thousandths,
  rounded half up; `step_size` is applied once per session.
- **Credit CDR:** only `total_cost` is negated, as the text says; the id is the original plus
  `-C`.
- **CDR retries against "messages should not be queued":** a CDR is retried until accepted,
  as ENG-807 asks. It is sealed and cannot go stale. This is the default, not behind a setting.
- **A known CDR id on retry:** the specification does not say what a receiver answers. A
  client-error refusal after an attempt with an unknown outcome is shown as `rejected`, flagged
  "the partner may already hold it"; it is not taken as accepted.
- **HTTP errors that remain:** 400 only for a JSON syntax error; 401; 404 for a `GET` of
  something that does not exist and for a path that is no endpoint; 405 for a method a module
  does not have; 413 for an oversized body. The text names 405 only for credentials.
- **`date_from` on the Sessions `GET` is required**, as the parameter table says, although the
  module's own example URL has none.
- **Charging preferences:** every `PUT` gets HTTP 404 with 2001; no EVSE has the capability.
- **Tokens:** `ALWAYS` with `valid: false` is refused. A `PUT` or `PATCH` with an older
  `last_updated` is applied. `PATCH` of an unknown token is HTTP 200 with 2004.
- **Real-time authorization on `Authorize`:** OCPP 1.6 names no connector, so `evse_uids` is
  every EVSE of that station. `BLOCKED` and `EXPIRED` map to `Invalid`, as ENG-808 asks.
- **One case accepted without an answer from the partner**, as mod_tokens.asciidoc defines it:
  a valid `ALLOWED_OFFLINE` token when the partner cannot be reached.
- **A busy `START_SESSION`** is answered `ACCEPTED` with the result `EVSE_OCCUPIED`.
- **Unknown JSON fields** are notes in the mock, not violations: the text forbids rejecting a
  payload for them.
- **Derived checks in the mock** that the text implies but does not state as rules: period
  energy adds up to `kwh` and `total_energy`; a CDR agrees with its Session; cost matches the
  tariff within one cent.

## Deliberate deviations

One, behind a setting that is off by default and tested both ways:

- **`ocpi.token_c`.** When it is set in the config, headless-csms hands out that fixed token
  on every registration and update instead of generating a new one. Unset, which is the
  default now, it follows the specification. This reverses the decision on #13.

## Changes a user of headless-csms will notice

- `state.json` went from version 3 to 7 (sessions, generated TOKEN_C, CDRs, tokens), each step
  with a migration.
- Invalid OCPI requests now get HTTP 200 with status code 2001 where they got HTTP 400.
- A refused `StartTransaction` consumes a transaction id.
- The simulator sends `StopTransaction` (`DeAuthorized`) after a refused start.
- `STOP_SESSION` takes the OCPI session id.

## Not tested, and why

- **OCPI 2.2.1:** not implemented in headless-csms.
- **A real partner:** by instruction, the mock was the only counterpart.
- **Violation 6 in a scenario**, as said above.
- **Issue #44 gap 3** has only a unit test for its log line; a late redemption after a
  restart (gap 4) is not covered.
- **Large histories:** the pull interface was not run against thousands of sessions, and the
  5000-token cap was tested without the store.
- **The docs site build** (`zensical build --strict`) could not be run here; links were checked
  by hand.
- **Clean local full runs** were rare while several agents shared the fixed test ports. CI was
  the clean run for every merge.

## Left for the owner

- Branch deletion was blocked in this session. These remote branches can go:
  `scratch/919-compliance`, `scratch/808-compliance`, `compliance-fix-cdr-credit-race` (all
  superseded), and the merged branches of the pull requests above.
- `TestScenarioReservationExpires` takes about 64 seconds, because headless-csms refuses a
  reservation that expires in under a minute. The whole suite takes about 80 seconds.
- One test was seen to time out once under load and not again in 15 runs:
  `TestReserveNowMakesASessionThatStopSessionAndCancelTreatAsTheyShould`. Not investigated.
