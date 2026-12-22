# Push sessions to the partner

Every charging session on the station is an OCPI
[Session](https://github.com/ocpi/ocpi/blob/release-2.3.0-bugfixes/mod_sessions.asciidoc).
Once a partner is [registered](ocpi-partner.md) and lists a `sessions` receiver, cpms
sends it each session as it happens: a `PUT` when it starts, `PATCH`es as the meter
runs, and a final `PATCH` with status `COMPLETED` when it stops. This is the push model of
the Sessions module, with cpms as the CPO.

```mermaid
sequenceDiagram
    participant St as Station
    participant C as cpms run
    participant P as Partner

    St->>C: StartTransaction
    C->>P: PUT .../sessions/DE/EXA/17<br/>{ whole Session, status ACTIVE }
    St->>C: MeterValues (every sample interval)
    C->>P: PATCH .../sessions/DE/EXA/17<br/>{ kwh, charging_periods: [new], status, last_updated }
    St->>C: StopTransaction
    C->>P: PATCH .../sessions/DE/EXA/17<br/>{ kwh, charging_periods: [last], status: COMPLETED, end_date_time, last_updated }
```

## The requests

```
PUT   {partner's sessions RECEIVER url}/{country_code}/{party_id}/{session_id}
PATCH {partner's sessions RECEIVER url}/{country_code}/{party_id}/{session_id}
Authorization: Token <base64 of TOKEN_B>
OCPI-from-country-code: DE      OCPI-to-country-code: NL
OCPI-from-party-id: EXA         OCPI-to-party-id: ABC
```

`country_code` and `party_id` in the URL are ours, as the Session's owner. The `OCPI-to-`
headers are the partner's `EMSP` role from its credentials; they are left out if it
registered none.

The `PUT` body is the whole Session:

```json
{
  "country_code": "DE", "party_id": "EXA", "id": "17",
  "start_date_time": "2026-12-18T09:00:00.000Z",
  "kwh": 0,
  "cdr_token": { "country_code": "NL", "party_id": "ABC", "uid": "NL-ABC-C0001",
                 "type": "RFID", "contract_id": "NL-ABC-C00012345-X" },
  "auth_method": "COMMAND",
  "authorization_reference": "ref-START-1",
  "location_id": "SITE-01", "evse_uid": "ALP-HYC-001-1", "connector_id": "1",
  "currency": "EUR",
  "charging_periods": [],
  "status": "ACTIVE",
  "last_updated": "2026-12-18T09:00:00.120Z"
}
```

A `PATCH` has only what changed, and always `last_updated`:

```json
{
  "kwh": 2.5,
  "charging_periods": [
    { "start_date_time": "2026-12-18T09:10:00.000Z",
      "dimensions": [ { "type": "ENERGY", "volume": 1.25 },
                      { "type": "POWER", "volume": 7.4 },
                      { "type": "CURRENT", "volume": 10.8 } ] }
  ],
  "status": "ACTIVE",
  "last_updated": "2026-12-18T09:20:00.350Z"
}
```

Optional fields without a value are left out: `end_date_time` until the session ends,
`authorization_reference` when none was given. `total_cost` and `meter_id` are never sent
(a missing `total_cost` does not mean the session was free).

Times are UTC with milliseconds, so that two changes in one second still have different
`last_updated`.

### Session `id`

The `id` is the OCPP transaction id, which cpms hands out and never reuses, so it is unique
across the location. If another session already has it (a station that chooses its own ids)
the charge point id goes in front, and if that is not a valid `CiString(36)` either, a hash
of both is used. `STOP_SESSION` takes this id.

A session that began as a [reservation](#reservations) keeps the id it was given then, `RES-` and
cpms's reservation number (`RES-4`), also after a transaction redeems it: it is one Session
object, and `STOP_SESSION` takes that id. The transaction id is not its id.

!!! warning "Deleting `state.json`"
    The transaction counter lives in `state.json`. A cpms that starts with no state file
    numbers transactions from 1 again, and so reuses session ids the partner already has.

### `kwh` and `charging_periods`

The station's energy register is in Wh and counts since the meter was made. A session's
energy is the register minus the register at `StartTransaction` (`meterStart`), in kWh.

Each meter reading that carries an energy value **closes a charging period**: the period
starts where the previous one ended (the session start for the first) and its `ENERGY` is
what was charged since. The same reading's power and current, when it has them, go in the
same period as `POWER` (kW) and `CURRENT` (A), which are session-only dimensions. At every
moment, **the `ENERGY` of all periods adds up to `kwh`**. The stop's `meterStop` gives the
last period, so the totals at the end are the station's own.

A reading is ignored for periods when it is not later than the last one, or when its register
is lower than the session's energy so far (a register that was reset). A final `meterStop`
below what was reported is not believed either. A session with no energy reading at all
still ends with one period (with `ENERGY` 0): a [CDR](https://github.com/ocpi/ocpi/blob/release-2.3.0-bugfixes/mod_cdrs.asciidoc)
needs at least one.

A session has at most 2000 periods (33 hours at one reading a minute). After that, readings
change nothing, and the energy that follows lands in the last period when the session stops,
so the totals still agree.

### A `PATCH` adds periods

A `PATCH` with `charging_periods` **adds** them to the partner's list; they are not replaced.
cpms therefore sends only the periods the partner does not have. The spec's way to replace
or remove periods is a `PUT` of the whole Session, which is what cpms does after anything
that makes it unsure what the partner has (below).

## Where a session gets its token and reference

`cdr_token` is the eMSP's token; `auth_method` and `authorization_reference` say how and
with what reference it was authorised. They are taken, later steps replacing earlier ones
(OCPI: the last `authorization_reference` and the last `auth_method` count):

1. The **`RESERVE_NOW`** a reservation was made with: its token, its
   `authorization_reference`, `COMMAND`. Kept in `state.json` with the reservation.
2. A **`START_SESSION`** for the tag on the EVSE, or any other eMSP authorization for it
   (a [real-time authorization](ocpi-tokens.md#real-time-authorization) uses the same hook, with
   `AUTH_REQUEST`; it holds for two minutes instead of 15): its token, its reference if it gave
   one, and its method. Within 15 minutes, used once: the session that takes it up uses the tag up for starting, so the
   next start with it asks the eMSP again (an `Authorize` with the card is still accepted until the window ends, to stop it). OCPP 1.6 has no id that ties a remote
   start to its `StartTransaction`, so tag and EVSE are what is matched.
3. If neither named a token, the **token the eMSP pushed** for the tag ([Tokens](ocpi-tokens.md)):
   an RFID token whose `uid` is the tag, as `cdr_token`, with `auth_method` `WHITELIST`
   (cpms asked nobody) and no reference. Then the **token resolver** of core, a hook that
   nothing sets today.

### Sessions without an eMSP token

A tag cpms knows only from its own config (`auth.default_id_tag`, `auth.id_tags`) belongs to
no eMSP. OCPI requires a `cdr_token` with five fields, and `#NA` is not an option: it may
be used only where the data cannot be had, and does not fit `country_code`'s two characters.
So **such a session is recorded and not sent**, and `cpms` logs it at debug level. The same
goes for a session on an EVSE that is not in config, and for one whose command's token lacked
`country_code`, `party_id`, `type` or `contract_id`.

## Reservations

A `RESERVE_NOW` the station accepts is a Session of its own with status **`RESERVATION`**,
pushed to the partner like any other:

> A successful reservation will result in a new `Session` object being created by the CPO.
> (mod_commands.asciidoc, ReserveNow object)
>
> When a EV driver makes a Reservation for a Charge Point/EVSE, the Sender SHALL create a new
> Session object with `status` = `RESERVED`. When the Push model is used, the CPO SHALL push the
> new Session object to the Receiver. (mod_sessions.asciidoc, Reservation)

The text says `RESERVED`, which is no value of the `SessionStatus` enum; the enum's `RESERVATION`
("The session is started due to a reservation, charging has not yet started") is the one cpms
uses.

| When | The Session |
|---|---|
| The station accepts the `RESERVE_NOW` | A `PUT`: `status` `RESERVATION`, id `RES-n`, `cdr_token`, `auth_method` `COMMAND` and `authorization_reference` of the command, the reserved EVSE, `kwh` 0, no periods, `start_date_time` the time cpms created it. |
| The same `reservation_id` is sent again | The same Session. It is sent again only if its token or reference changed. |
| The reserved token starts a session on the EVSE | The **same** Session goes on: `PATCH` with `status` `ACTIVE` and `start_date_time` moved to when it became active. It charges and completes like any session, under its id. |
| `CANCEL_RESERVATION`, the reservation expires, or another tag starts on the EVSE | `PATCH` with `status` `COMPLETED`, `end_date_time`, no energy: "When a reservation does not result in a charging session, the Session object `status` SHALL be set to: `COMPLETED`." |

"When a reservation results in a charging session for the same `Token`, the Session object
`status` [is set] to: `ACTIVE`" is the specification's own sentence; that it is the **same** Session
object, with the same id, is how cpms reads it (a Session has one `id`, and the reservation has none
of the transaction's). `start_date_time` is "the timestamp when the session became ACTIVE in the
Charge Point" and, "when a Session goes from PENDING to ACTIVE", is updated to that moment; cpms
does the same for RESERVATION, a status that has not started charging either. A station that
stamps the start before the reservation (a slow clock, whole seconds) does not move it back: the
start is never before the reservation's.

An unused reservation has **no CDR**. "A CDR might be created even if no energy was transferred
to the EV, just for the costs of the reservation" and "An unused Reservation of a Charge Point/EVSE
MAY result in cost being made, thus also a CDR" make it optional, and the one static
[tariff](ocpi-cdrs.md#the-tariff) prices no reservation. A reservation that was redeemed has the
CDR of its charging session, with the Session's id.

A reservation made at the terminal or with `cpms reserve` has no eMSP token, so, like any session
of such a tag, it has no Session and nothing is sent.

## When it sends

| Event | Result |
|---|---|
| A reservation is accepted | A `PUT` of the [Session with status `RESERVATION`](#reservations). |
| A transaction starts | A `PUT` of the whole session, after `ocpi.push.debounce`; for a redeemed reservation a `PATCH` to `ACTIVE`. |
| Meter readings arrive | One `PATCH` per debounce window, with the new periods and the `kwh` of the last. |
| The transaction stops | A `PATCH` with `status: COMPLETED`, `end_date_time`, the final `kwh` and the last period. |
| Another transaction starts on the same connector | The old session completes with the energy its readings showed (nothing closed it, so that is a lower bound), at the new start. |
| A `StopTransaction` for a transaction cpms does not know (it started while cpms was down and was never recorded) | No session exists, so none is sent, and no CDR is made: a session made from a stop alone would have no start time, token or EVSE. cpms accepts the stop (OCPP has no other answer, and a refusal makes the station retry for ever) and logs it, with the transaction id, `meter_stop`, `timestamp`, `reason` and `id_tag` it carried; that log line is all that is kept. |
| The station was offline and delivers what it queued | Each meter reading keeps the time the station took it, so a burst gives charging periods that start at those times, in order (`last_updated` is when cpms changed the session). A `MeterValues` with several entries is read entry by entry, oldest first. See [offline](#a-station-that-was-offline). |
| A `StartTransaction` the station sends again (its answer was lost) | The same transaction: it gets the same id and answer, and no second session is made. See [offline](#a-station-that-was-offline). |
| cpms restarts during a session | The session is reloaded from `state.json` with its id, periods and `last_updated`. cpms sends it again from a `PUT` and carries on. |
| A partner registers, or a new one replaces the old | It gets the running session from a `PUT` with its next change. |
| No registration, or no `sessions` receiver | Nothing is sent. Sessions are recorded all the same. |

Sessions that were completed before a restart are not sent again: the partner reads them with
[`GET`](#pull-sessions-with-get), and OCPI says [messages should not be
queued](https://github.com/ocpi/ocpi/blob/release-2.3.0-bugfixes/transport_and_format.asciidoc).

Each session has its own sender, so a partner that is slow for one does not hold up another,
and nothing here ever waits for OCPP.

## A station that was offline

A station that loses its connection keeps charging and queues what happens
(OCPP 1.6 §3.7), and delivers it in order when it is back. What the partner sees:

- **Meter readings** are stamped with the times in the station's `MeterValues`, not with the time they
  arrive. A reading closes a charging period that started where the previous one ended, so a replayed
  burst is a run of periods with the original times. A reading that is not later than the last one,
  or whose register is lower, is ignored, as for any reading.
- **A repeated `StartTransaction`.** If the connection drops after cpms processed one and before the
  answer arrived, the station sends the same message again. A start with the same connector, `idTag`,
  `meterStart` and `timestamp` as a transaction cpms holds that is still running (or one it refused) is that
  transaction: it is answered with the first one's id (`Accepted`, or `Invalid` if the first was
  refused) and nothing is recorded twice. Without it the first session would end as superseded, with
  a made-up CDR, beside the real one. A start without a `timestamp` cannot be recognised, and is
  new. The timestamps of a 1.6 station are often whole seconds, so a station that restarted and starts
  the same session again within the same second, with the same meter, cannot be told from a resend;
  a real station takes longer to boot.
- **A `StopTransaction` for a transaction cpms never saw start** has no session to complete (see the
  table above).
- **A reservation cpms had already ended** (its expiry passed, or its `ReserveNow` timed out) can be
  redeemed by a station that held it all the same; its `StartTransaction` names the reservation. The
  reservation's own Session is `COMPLETED`, and a completed Session does not change, so the charging session is an
  ordinary new one, with its own id, and it takes the token and `authorization_reference` of the
  `RESERVE_NOW`, so that it is sent and has a CDR. cpms remembers the newest 50 ended reservations that
  carried a token, in memory only: after a restart of cpms, or for a reservation made at the terminal
  (no eMSP token), the session is an ordinary one without a token, and is [not sent](#sessions-without-an-emsp-token).
  The tag is no longer one cpms vouches for, so the station's request is a
  [real-time authorization](ocpi-tokens.md#real-time-authorization): an eMSP that does not allow its own
  token gets `Invalid`, and there is no session.

## Retries

A request the partner does not accept is tried again, after 1 s, 2 s, 4 s ... (at most 30 s),
`ocpi.push.max_retries` times, like the status push. What is retried is the session **as it
is then**, never a queued message, so an older state cannot overtake a newer one. Two rules
make that safe:

- A `PATCH` is only sent after a `PUT` was accepted, one at a time per session.
- A `PATCH` that failed may have been applied, and sending it again would add its periods a
  second time. So after **any** failed `PATCH` the next request is a `PUT` of the whole
  session, which replaces the object and its periods.

A `4xx` answer is not retried (the next change tries again, with a `PUT`).

## What is kept

Core keeps every active session and the newest **200 completed** ones (by `last_updated`) in
memory and in `state.json`, `version` 4 and up (`sessions`). The partner that was away longer
than that cannot fetch older ones. Unlike `transactions`, which holds active ones only, this
is a history. It is also what the Sessions sender interface (`GET` with `date_from` and
`date_to`) is [served from](#pull-sessions-with-get).

## Pull sessions with `GET`

Besides the push, cpms serves the Sessions **Sender interface** (`sessions` with role `SENDER` in
the version details), so that a partner can fetch what it missed, or check what it has:

```
GET {sessions}?date_from=...&[date_to=...]&[offset=...]&[limit=...]
```

| Parameter | |
|---|---|
| `date_from` | **Required.** Only sessions with `last_updated` at or after it. |
| `date_to` | Optional. Only sessions with `last_updated` before it. |
| `offset` | The first object returned; default 0. |
| `limit` | The most objects on a page; default and maximum 100 (`X-Limit` says what applied). |

- The filters apply to the real `last_updated`, milliseconds included, not to the second it is
  written with, so a partner that polls with `date_from` set to its last poll (fraction
  included) gets the change made later in the same second.
- The sessions are those of [what is kept](#what-is-kept): every active session, and the newest
  completed ones. Each is the whole Session object, as a `PUT` sends it. An active session is
  served as it is at that moment.
- Only sessions a partner can be sent: a session that has no
  [eMSP token](#sessions-without-an-emsp-token) is not served, as it is not pushed.
- The oldest come first, **by when the session started**, with the id breaking a tie. A
  session's `last_updated` changes as it runs, so it cannot order pages that must stay the same
  between calls. The answer carries `X-Total-Count` (all that match, without `limit` and
  `offset`), `X-Limit`, and `Link: <...>; rel="next"` with the filters kept, unless it is the
  last page.
- A wrong parameter (not a date, a negative `offset`, a `limit` below 1, or no `date_from`) is
  HTTP 200 with OCPI status `2001`.

!!! note "`date_from` is required"
    The parameter table of the Sessions module marks `date_from` as required (the CDRs and
    Locations tables do not), although the module's own example URLs leave it out
    (`.../sessions/?offset=50`). cpms follows the table, the stricter reading, and answers a
    request without `date_from` with `2001` and a message that says so.

The module needs `TOKEN_C`, so only the registered partner can read it.

### Charging preferences

The same endpoint has a `PUT {sessions}/{session_id}/charging_preferences`, with which the partner
sets the driver's [Charging Preferences](https://github.com/ocpi/ocpi/blob/release-2.3.0-bugfixes/mod_sessions.asciidoc)
for a running session. cpms does no smart charging from a driver's preferences, so no EVSE has the
capability `CHARGING_PREFERENCES_CAPABLE`, and the specification says what to answer then:
**HTTP 404 with OCPI status `2001`**. cpms answers so for every session, and for a session id it
does not have (the specification names no other answer for that). A body that is not JSON is HTTP
400, as everywhere.

## Not done

- `status` is `RESERVATION` (a [reservation](#reservations)), `ACTIVE` or `COMPLETED`. OCPI's
  `PENDING` and `INVALID` are not used: a charging session exists from the OCPP
  `StartTransaction`, and cpms has no way to declare one invalid.
- A CDR for an unused reservation (the specification says it MAY be made).
- `total_cost` (it is in the [CDR](ocpi-cdrs.md) that follows), `meter_id`, and charging preferences (the `PUT` is [answered](#charging-preferences), with `404`, because no EVSE has the capability).
- `cpms status` does not show the session push.
