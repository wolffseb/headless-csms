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
   one, and its method. Within 15 minutes, used once. OCPP 1.6 has no id that ties a remote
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

## When it sends

| Event | Result |
|---|---|
| A transaction starts | A `PUT` of the whole session, after `ocpi.push.debounce`. |
| Meter readings arrive | One `PATCH` per debounce window, with the new periods and the `kwh` of the last. |
| The transaction stops | A `PATCH` with `status: COMPLETED`, `end_date_time`, the final `kwh` and the last period. |
| Another transaction starts on the same connector | The old session completes with the energy its readings showed (nothing closed it, so that is a lower bound), at the new start. |
| A `StopTransaction` for a transaction cpms does not know (it started while cpms was down and was never recorded) | No session exists, so none is sent. cpms logs that it accepted a stop for an unknown transaction. |
| cpms restarts during a session | The session is reloaded from `state.json` with its id, periods and `last_updated`. cpms sends it again from a `PUT` and carries on. |
| A partner registers, or a new one replaces the old | It gets the running session from a `PUT` with its next change. |
| No registration, or no `sessions` receiver | Nothing is sent. Sessions are recorded all the same. |

Sessions that were completed before a restart are not sent again: the partner reads them with
`GET` once that interface exists, and OCPI says [messages should not be
queued](https://github.com/ocpi/ocpi/blob/release-2.3.0-bugfixes/transport_and_format.asciidoc).

Each session has its own sender, so a partner that is slow for one does not hold up another,
and nothing here ever waits for OCPP.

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
`date_to`) will be served from; that is not built yet.

## Not done

- `status` is `ACTIVE` or `COMPLETED`. OCPI's `PENDING`, `RESERVATION` and `INVALID` are not
  used: a session exists from the OCPP `StartTransaction`. In particular a
  **reservation does not create a Session** (`RESERVATION`), which the spec says a sender
  SHALL do: a reservation is not a transaction, and cpms has no session object before one.
- `total_cost` (it is in the [CDR](ocpi-cdrs.md) that follows), `meter_id` and charging preferences (`PUT .../charging_preferences`).
- `cpms status` does not show the session push.
