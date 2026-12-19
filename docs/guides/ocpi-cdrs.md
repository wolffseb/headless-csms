# Send CDRs to the partner

A [CDR](https://github.com/ocpi/ocpi/blob/release-2.3.0-bugfixes/mod_cdrs.asciidoc) (charge
detail record) is the bill of a finished session: "the only billing-relevant object". When
a session ends, cpms seals its CDR from the session and a [static tariff](#the-tariff) in
the config, and `POST`s it to the partner's `cdrs` receiver. It sends it again until the
partner accepts it. This is the push model of the CDRs module, with cpms as the CPO.

```mermaid
sequenceDiagram
    participant St as Station
    participant C as cpms run
    participant P as Partner

    St->>C: StopTransaction
    C->>P: PATCH .../sessions/DE/EXA/17  { status: COMPLETED, ... }
    Note over C: the session completes, and its CDR is sealed
    C->>P: POST {cdrs endpoint}  { the whole CDR }
    P-->>C: 503
    C->>P: POST {cdrs endpoint}  (the same CDR, after 1 s)
    P-->>C: 201, Location: https://emsp.example/ocpi/2.3.0/cdrs/17
```

The partner's CDRs endpoint is the URL it listed as `cdrs` with role `RECEIVER` when it
registered. A CDR is not a client owned object, so the request goes to that URL itself, with
no country code, party id or id added; the partner chooses the object's URL and says it in the
`Location` header. The request carries the same headers as the
[session push](ocpi-sessions.md#the-requests).

## What is in a CDR

Everything comes from the session record and the config, never from anything that can
change later: a CDR is *sealed*, and "cannot be changed or replaced once sent".

| Field | Value |
|---|---|
| `country_code`, `party_id` | ours (`ocpi.country_code`, `ocpi.party_id`) |
| `id` | the session's id (at most 36 characters). If a CDR has that id already (a station that reuses a transaction id reuses the session's), a counter is added: `17-2`. A credit CDR's is the original's plus `-C`. |
| `start_date_time`, `end_date_time` | the session's, with milliseconds |
| `session_id`, `cdr_token`, `auth_method`, `authorization_reference` | the session's: [where they come from](ocpi-sessions.md#where-a-session-gets-its-token-and-reference) |
| `cdr_location` | the Location, EVSE and connector of the session from the config: `id`, `name`, `address`, `city`, `postal_code`, `country`, `coordinates`, `evse_uid`, `evse_id`, `connector_id`, `connector_standard`, `connector_format`, `connector_power_type` |
| `currency` | `ocpi.currency` |
| `tariffs` | the one [tariff](#the-tariff), complete |
| `charging_periods` | the session's periods, each with `tariff_id` and a `dimensions` list of `ENERGY` (kWh) and, if the tariff prices time, `TIME` (hours). `POWER` and `CURRENT` are *session only* dimensions and are left out. |
| `total_energy` | the session's final `kwh` |
| `total_time` | `end_date_time` minus `start_date_time`, in hours |
| `total_cost` | the [price](#the-price) of the session |
| `total_energy_cost`, `total_time_cost`, `total_fixed_cost` | the price of each component the tariff has |
| `last_updated` | when the CDR was sealed |
| `credit`, `credit_reference_id` | only on a [credit CDR](#credit-cdrs) |

`meter_id`, `signed_data`, `remark`, `total_parking_time` and the other optional fields are not
sent. cpms has no measure of parking time, so all of a session's time is time charging and
`PARKING_TIME` is never priced.

These always agree, which a receiver can check: the `ENERGY` of the periods adds up to
`total_energy`, which is the session's `kwh`; the `TIME` of the periods adds up to
`total_time`; `total_cost` is the sum of the components; the periods start in order, the first at
the session's start and none after its end.

### The tariff

`ocpi.tariff` in the [config](../reference/configuration.md#ocpitariff) is one tariff, for the
whole station and every session: a price per kWh, per hour of the session and a fee per
session, all excluding VAT, and a VAT percentage. The CDR carries it as a full OCPI Tariff:
one element without restrictions, a price component (`ENERGY`, `TIME`, `FLAT`) for each price
above zero, `vat` on each, `tax_included` `NO` (`N/A` without VAT), and `last_updated` the
session's start, because the configured tariff has no date of its own and it was not changed
after the session began.

**Without `ocpi.tariff` charging is free.** The CDR then carries OCPI's Free of Charge tariff
(id `FREE`: one element, one `FLAT` component of price `0`), and `total_cost` is `0`. The CDR
is still sent: a free session is still a session.

### The price

OCPI 2.3.0's `Price` is `before_taxes` and a list of taxes, each with a name, a percentage and an
amount. A `total_cost` with 19 % VAT is
`{"before_taxes": 4.095, "taxes": [{"name": "VAT", "percentage": 19, "amount": 0.7781}]}`. (OCPI 2.2.1
had `excl_vat` and `incl_vat`; 2.3.0 does not.)

All arithmetic is done in integers, in ten-thousandths of the currency (OCPI numbers "use 4
decimals"), so the same session always gives the same CDR. OCPI leaves rounding to the
parties, so cpms's rule is:

- **`step_size`** is applied as OCPI's [CDR object](https://github.com/ocpi/ocpi/blob/release-2.3.0-bugfixes/mod_cdrs.asciidoc)
  says: once per session, on the total. The energy is rounded up to a multiple of
  `energy_step_size` Wh, and the duration to a multiple of `time_step_size` seconds, and the
  price is the price per unit times the billed amount. (`total_energy` and `total_time` are the
  real ones.)
- Each component's price is rounded **half up to 4 decimals**, once.
- `total_cost.before_taxes` is the exact sum of the components'.
- The tax of every price (each component and the total) is its own `before_taxes` times the VAT
  percentage, rounded half up to 4 decimals. So each price agrees with itself; the taxes of
  the components can differ from the total's by a rounding unit of 0.0001 each.
- `total_time` is rounded to 4 decimals of an hour (0.36 s). The `TIME` of the periods is shared
  out so that it adds up to it exactly.

## When a CDR is sent

| Event | Result |
|---|---|
| A session completes (`StopTransaction`, or another transaction starts on the connector) | The CDR is sealed and the first `POST` goes out after `ocpi.push.debounce`. |
| The partner does not accept it | It is sent again, unchanged, after 1 s, 2 s, 4 s ... up to `ocpi.cdrs.max_backoff` (default 5 minutes), **until it is accepted**. |
| cpms restarts | Pending CDRs are in `state.json` (version 6, `cdrs`) and are sent again at startup. |
| A partner registers, or updates its registration | Every pending CDR is sent at once, also one waiting out a backoff. |
| No registration, or no `cdrs` receiver | Nothing is sent. The CDRs are kept and wait. |
| A reservation that was never redeemed (cancelled, expired) | **No CDR.** Its [Session](ocpi-sessions.md#reservations) is `COMPLETED` with no energy; a CDR for it is optional in OCPI ("MAY result in cost being made, thus also a CDR"), and the static tariff prices no reservation. |
| A session without an eMSP token | **It has no CDR.** `cdr_token` needs five fields that cannot be made up, as with the [session push](ocpi-sessions.md#sessions-without-an-emsp-token). The same goes for a session on an EVSE that is not in the config. |

CDRs are kept: every pending one, and the newest 1000 settled ones.

### What counts as accepted

An HTTP `2xx` with an OCPI `status_code` in `1xxx`. The `Location` header, which OCPI requires,
is kept and shown by `cpms cdr list`. An answer without one is accepted all the same, with a
warning: the partner took the CDR, and sending it again would only duplicate it.

### What is retried and what is not

| Answer | |
|---|---|
| no answer, a timeout, a dropped connection | retried |
| HTTP `5xx`, `408`, `429`; `401`, `403`, `404` | retried: none says the CDR is wrong |
| OCPI `status_code` `3xxx` (server error) | retried |
| a `2xx` that is not an OCPI answer | retried |
| OCPI `status_code` `2xxx` (client error), or any other HTTP `4xx` | **refused**: the same bytes would be refused again |

A refused CDR is not sent again. It is logged at error level, counted in
[`cpms status`](../reference/cli.md#cpms-status), and shown as `rejected` by `cpms cdr list`
until an operator [resends](#resend) it.

OCPI says messages "SHOULD NOT be queued", because a request that fails is stale by the time it
can be repeated. A CDR is the exception: it is sealed and cannot change, so the message is never
stale, and a missing bill is worse than a late one. The partner can also pull what it missed
([`GET` on the CDRs sender interface](#pull-cdrs-with-get)).

### Never a duplicate of cpms's own making

A CDR has one worker, which makes one request at a time, so it is never on the wire twice.

The hard case is a request that may have got through although cpms never heard: it timed out,
the connection dropped, the answer was not an OCPI answer, or cpms was stopped with the request
out. The CDR is then **unconfirmed**, and is sent again with the *same id*, as OCPI wants ids
unique per party. What the partner does with an id it knows is not defined by OCPI:

- If it answers success, the CDR is accepted: the partner holds it, once.
- If it refuses it with a client error, cpms does **not** take that for "already known", because
  OCPI does not say so. The CDR becomes `rejected`, marked "the partner may already hold it",
  and the log says so. Check with the partner before resending.

### Order

The CDR and the Session are independent: neither waits for the other, and neither blocks OCPP.
The first `POST` of a CDR waits `ocpi.push.debounce`, the window in which the session's final
`PATCH` (`COMPLETED`) goes out, so that is normally first. **That is not a guarantee**: if the
partner is slow for the session, the CDR can arrive before it.

## The commands

```sh
cpms cdr list [--json]
cpms cdr resend <cdr-id>
cpms cdr credit <cdr-id>
```

They work through the running `cpms run`, like the other one-shot commands: see the
[CLI reference](../reference/cli.md#cpms-cdr-list). `resend` and `credit` return once the CDR is
queued; `cdr list` shows how it went.

### Resend

`cpms cdr resend` queues the stored CDR to be `POST`ed again, **unchanged and with the same
id**. The partner sees that id a second time. **That is deliberate**: it is for testing what a
partner does with a duplicate, and it is not a way to correct a bill (a CDR cannot be changed).
A CDR that is still being sent is refused: it is already on its way.
To test a partner with a duplicate or a broken message of any module, without a CDR to resend, use
[the fault switch](ocpi-fault-switch.md).

### Credit CDRs

`cpms cdr credit` is OCPI's way to take a CDR back. The partner must have accepted the original
(there is nothing to credit otherwise). The credit CDR has:

- a different id: the original's plus `-C` (at most 39 characters);
- `credit: true` and `credit_reference_id` the original's id;
- **`total_cost` with the original's amounts negated**: `before_taxes` and every tax `amount`;
- everything else as in the original, including `total_energy_cost` and the other totals,
  because OCPI says "Only the values in the `total_cost` field SHALL contain the negative
  amounts". (So in a credit CDR `total_cost` is minus the sum of its components.)

A CDR can be credited once, and a credit CDR cannot be credited. OCPI then lets the CPO send a
new CDR with a new id; cpms has no command for that.

## Pull CDRs with `GET`

Besides the push, cpms serves the CDRs **Sender interface** (`cdrs` with role `SENDER` in the
version details), so that a partner can fetch what a lost push did not bring:

```
GET {cdrs}?[date_from=...]&[date_to=...]&[offset=...]&[limit=...]
```

| Parameter | |
|---|---|
| `date_from` | Optional. Only CDRs with `last_updated` at or after it. |
| `date_to` | Optional. Only CDRs with `last_updated` before it. |
| `offset` | The first object returned; default 0. |
| `limit` | The most objects on a page; default and maximum 100 (`X-Limit` says what applied). |

- The filters apply to the real `last_updated`, milliseconds included, not to the second it is
  written with. A CDR is never changed once sealed, so its `last_updated` is when it was
  sealed (a credit CDR's, when it was made).
- Every CDR cpms still holds is served, whatever became of its push: pending, accepted or
  rejected ones, those no partner was registered for, and credit CDRs. They are the CDRs of
  [what is kept](#when-a-cdr-is-sent): every pending one and the newest 1000 settled ones.
- The oldest come first (by when they were sealed), so the pages of one request are the same
  on every call. The answer carries `X-Total-Count` (all that match, without `limit` and
  `offset`), `X-Limit`, and `Link: <...>; rel="next"` with the filters kept, unless it is the
  last page.
- What is served is the CDR that is sent: the same object, the same bytes.
- A wrong parameter (not a date, a negative `offset`, a `limit` below 1) is HTTP 200 with
  OCPI status `2001`.

The module needs `TOKEN_C`, so only the registered partner can read it.

## Not done

- Several tariffs, tariff restrictions (time of day, power), parking time and reservation costs.
- `meter_id` and `signed_data`.
- A CDR for a session started before this version: a CDR is sealed when a session completes.
