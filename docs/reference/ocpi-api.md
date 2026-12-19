# OCPI API

`cpms run` serves [OCPI 2.3.0](https://github.com/ocpi/ocpi/tree/release-2.3.0-bugfixes)
as a **CPO**, over plain HTTP on the LAN.

## Base URL

```
{ocpi.public_base_url}        e.g. http://192.168.1.10:8080/ocpi
```

The path of `public_base_url` is where cpms serves, so what is advertised and what is
served cannot disagree. There is no TLS: this is a LAN tool, by decision.

## Endpoints

| Method | Path | Token | |
|---|---|---|---|
| `GET` | [`/versions`](#list-versions) | A or C | Supported versions |
| `GET` | [`/2.3.0`](#version-details) | A or C | Modules of 2.3.0 |
| `POST` | [`/2.3.0/credentials`](#credentials) | A | Register |
| `GET` `PUT` `DELETE` | [`/2.3.0/credentials`](#credentials) | C | Read, update, unregister |
| `GET` | [`/2.3.0/locations`](#list-locations) | C | The location list |
| `GET` | [`/2.3.0/locations/{location_id}`](#get-a-location) | C | One Location |
| `GET` | [`/2.3.0/locations/{location_id}/{evse_uid}`](#get-an-evse) | C | One EVSE |
| `GET` | [`/2.3.0/locations/{location_id}/{evse_uid}/{connector_id}`](#get-an-evse) | C | One Connector |
| `GET` | [`/2.3.0/sessions`](#sessions) | C | The sessions in a date range |
| `PUT` | [`/2.3.0/sessions/{session_id}/charging_preferences`](#sessions) | C | Answered `404`, `2001`: no EVSE has the capability |
| `GET` | [`/2.3.0/cdrs`](#cdrs) | C | The CDRs in a date range |
| `GET` `PUT` `PATCH` | [`/2.3.0/tokens/{country_code}/{party_id}/{token_uid}`](#tokens) | C | The partner's tokens: read, create or replace, change |
| `POST` | [`/2.3.0/commands/{command}`](#commands) | C | `RESERVE_NOW`, `CANCEL_RESERVATION`, `START_SESSION`, `STOP_SESSION`, `UNLOCK_CONNECTOR` |

cpms also **calls the partner**: it sends every EVSE status change as a `PATCH` to the
partner's Locations receiver, every session as a `PUT` and `PATCH` to its Sessions receiver,
it sends every finished session's CDR as a `POST` to its CDRs receiver, it asks the partner's
Tokens interface whether a card may be used
([real-time authorization](../guides/ocpi-tokens.md#real-time-authorization)), and it posts the result of every command to the command's `response_url`. See
[Push status to the partner](../guides/ocpi-push.md),
[Push sessions to the partner](../guides/ocpi-sessions.md),
[Send CDRs to the partner](../guides/ocpi-cdrs.md),
[Take tokens from the partner](../guides/ocpi-tokens.md) and
[Take commands from the partner](../guides/ocpi-commands.md). [What cpms calls](#what-cpms-calls-at-the-partner)
is listed at the end of this page.

## Authentication

Every request needs the token, **Base64-encoded**
([RFC 4648 §4](https://datatracker.ietf.org/doc/html/rfc4648#section-4), padded), as OCPI
requires since 2.2:

```
Authorization: Token <base64 of the token>
```

```sh
TOKEN_C=...   # the token in cpms's answer to the credentials POST or PUT
auth="Authorization: Token $(printf '%s' "$TOKEN_C" | base64 | tr -d '\n')"
curl -s -H "$auth" http://127.0.0.1:8080/ocpi/2.3.0/locations
```

!!! warning "Two ways to get the header wrong"
    - `echo` adds a newline that becomes part of the token. Use `printf '%s'`.
    - GNU `base64` wraps long output at 76 columns. Strip it with `tr -d '\n'`.

| State | `TOKEN_A` | `TOKEN_C` |
|---|---|---|
| Not registered | versions and credentials | HTTP 401 |
| Registered | HTTP 401 | everything |

A missing header, bad Base64, a raw unencoded token and an unknown token all get the same
HTTP 401, so the answer gives no hint which one it was. Tokens are never logged.

How a partner gets from A to C: [Register an OCPI partner](../guides/ocpi-partner.md).

## Responses

Every answer is an [OCPI envelope](https://github.com/ocpi/ocpi/blob/release-2.3.0-bugfixes/transport_and_format.asciidoc):

```json
{
  "data": { },
  "status_code": 1000,
  "status_message": "Success",
  "timestamp": "2026-11-19T09:05:28Z"
}
```

`timestamp` is UTC and ends in `Z`. Every answer carries `X-Request-ID` and
`X-Correlation-ID`: the ones the request sent, or fresh UUIDs.

Answers of the Functional Modules (Locations, Commands) carry the routing headers
`OCPI-from-country-code`/`OCPI-from-party-id` (cpms's `ocpi.country_code` and
`ocpi.party_id`) and `OCPI-to-country-code`/`OCPI-to-party-id` (the party the request
names in its `OCPI-from-*` headers, or else the registered partner's eMSP role). So do
cpms's own calls to the partner's Functional Modules (status PATCHes, command results).
Versions and credentials, Configuration Modules, carry none, as OCPI requires.

### Errors

HTTP error statuses are for the transport layer only. [Status codes](https://github.com/ocpi/ocpi/blob/release-2.3.0-bugfixes/status_codes.asciidoc):
"The transport layer ends after a message is correctly parsed into a (semantically unvalidated) JSON structure",
and to a request that is valid JSON, addresses an existing resource and comes from an authenticated sender
"an HTTP error status code MUST NOT be returned". Everything else that is wrong with such a request is HTTP 200
with a 2xxx or 3xxx `status_code`.

| HTTP | `status_code` | When |
|---|---|---|
| 200 | `1000` | Success |
| 400 | `2001` | A body that is not one JSON value: not JSON, empty, or text after the value |
| 200 | `2001` | Valid JSON that is not a valid object: a field of the wrong type, a missing or invalid field (credentials, commands, including a `response_url` that is not on the partner's host); a malformed `date_from`/`date_to`, a negative or non-numeric `offset`, a `limit` below 1; no `date_from` on the Sessions list |
| 401 | `2000` | Missing or wrong token |
| 404 | `2003` | A `GET` of an unknown location, EVSE or connector |
| 404 | `2001` | `PUT .../charging_preferences`: no EVSE has `CHARGING_PREFERENCES_CAPABLE`, or the session is unknown |
| 404 | `2000` | A path that is no OCPI endpoint |
| 405 | `2000` | A method the endpoint does not have (locations, sessions list and CDRs: all but `GET`; commands: all but `POST`). Credentials: a method the registration state does not allow, as the specification says. Carries `Allow` |
| 413 | `2000` | A body over 1 MiB, which is not read to its end |
| 404 | `2004` | Unknown token, on a tokens `GET` |
| 200 | `2004` | Unknown token, on a tokens `PATCH` |
| 404 | `2000` | A tokens request for a party that is not an `EMSP` role of the registered partner |
| 200 | `2001` | A tokens body that is JSON but not a valid Token, or does not match the URL, or a `PATCH` without `last_updated` |
| 201 | `1000` | A token was created by `PUT` |
| 200 | `2003` | A command for a location that is not ours (the `CommandResponse` is in `data`) |
| 200 | `2000` | Credentials: another registration change is in progress; retry shortly |
| 200 | `3000` | Credentials: the registration could not be stored |
| 200 | `3001` | Credentials: cpms could not use the partner's API |
| 200 | `3002` | Credentials: the partner offers no OCPI 2.3.0 |

405, 404 for a path and 413 are readings, not specification text: the specification names 405 for
credentials only, and 404 only for a `GET` of an object that does not exist. cpms takes the view that a
method an endpoint does not define, a path that is no endpoint and a body too large to parse do not address an
existing resource and have not been parsed into JSON.

All codes: [OCPI status codes](https://github.com/ocpi/ocpi/blob/release-2.3.0-bugfixes/status_codes.asciidoc).

---

## Versions

Spec: [Version information endpoint](https://github.com/ocpi/ocpi/blob/release-2.3.0-bugfixes/version_information_endpoint.asciidoc)

### List versions

```
GET /versions
```

```json
{
  "data": [{ "version": "2.3.0", "url": "http://192.168.1.10:8080/ocpi/2.3.0" }],
  "status_code": 1000,
  "status_message": "Success",
  "timestamp": "2026-11-19T09:04:05Z"
}
```

### Version details

```
GET /2.3.0
```

```json
{
  "data": {
    "version": "2.3.0",
    "endpoints": [
      { "identifier": "cdrs", "role": "SENDER", "url": "http://192.168.1.10:8080/ocpi/2.3.0/cdrs" },
      { "identifier": "commands", "role": "RECEIVER", "url": "http://192.168.1.10:8080/ocpi/2.3.0/commands" },
      { "identifier": "credentials", "role": "SENDER", "url": "http://192.168.1.10:8080/ocpi/2.3.0/credentials" },
      { "identifier": "locations", "role": "SENDER", "url": "http://192.168.1.10:8080/ocpi/2.3.0/locations" },
      { "identifier": "sessions", "role": "SENDER", "url": "http://192.168.1.10:8080/ocpi/2.3.0/sessions" },
      { "identifier": "tokens", "role": "RECEIVER", "url": "http://192.168.1.10:8080/ocpi/2.3.0/tokens" }
    ]
  },
  "status_code": 1000,
  "status_message": "Success",
  "timestamp": "2026-11-19T09:04:05Z"
}
```

---

## Credentials

Spec: [Credentials module](https://github.com/ocpi/ocpi/blob/release-2.3.0-bugfixes/credentials.asciidoc)

```
POST   /2.3.0/credentials     register            (TOKEN_A)
GET    /2.3.0/credentials     read ours           (TOKEN_C)
PUT    /2.3.0/credentials     replace the partner's token and endpoints   (TOKEN_C)
DELETE /2.3.0/credentials     unregister          (TOKEN_C)
```

=== "Request (POST, PUT)"

    ```json
    {
      "token": "partner-token-b",
      "url": "http://emsp.example/ocpi/versions",
      "roles": [
        {
          "role": "EMSP",
          "party_id": "ABC",
          "country_code": "NL",
          "business_details": { "name": "Example eMSP" }
        }
      ]
    }
    ```

=== "Response"

    ```json
    {
      "data": {
        "token": "change-me-token-c",
        "url": "http://192.168.1.10:8080/ocpi/versions",
        "roles": [
          {
            "role": "CPO",
            "business_details": { "name": "Example Site" },
            "party_id": "EXA",
            "country_code": "DE"
          }
        ]
      },
      "status_code": 1000,
      "status_message": "Success",
      "timestamp": "2026-11-19T09:05:28Z"
    }
    ```

| Request field | Rule |
|---|---|
| `token` | 1-64 printable ASCII characters without whitespace |
| `url` | Absolute. The partner's versions endpoint |
| `roles` | At least one |

`POST` and `PUT` call the partner back during the request (each call gives up after 10 s),
and only one runs at a time. Outcomes and the deviation on `PUT`:
[Register an OCPI partner](../guides/ocpi-partner.md#what-the-partner-gets-back).

---

## Locations

Spec: [Locations module](https://github.com/ocpi/ocpi/blob/release-2.3.0-bugfixes/mod_locations.asciidoc)
(sender interface)

cpms serves the one configured Location: static data from `location:` in config, with each
EVSE's live status from the station.

### List locations

```
GET /2.3.0/locations
```

| Query parameter | Default | |
|---|---|---|
| `offset` | `0` | |
| `limit` | `100` | Maximum 100 |
| `date_from` | | Inclusive, on the Location's `last_updated` |
| `date_to` | | Exclusive |

| Response header | |
|---|---|
| `X-Total-Count` | All matching Locations |
| `X-Limit` | The limit applied, not the number returned |
| `Link: <…>; rel="next"` | Only when more pages exist, with the filters kept |

`data` is an array of Location objects.

### Get a Location

```
GET /2.3.0/locations/{location_id}
```

```json
{
  "data": {
    "country_code": "DE",
    "party_id": "EXA",
    "id": "SITE-01",
    "publish": true,
    "name": "Example Site",
    "address": "Example Street 1",
    "city": "Berlin",
    "postal_code": "10115",
    "country": "DEU",
    "coordinates": { "latitude": "52.520000", "longitude": "13.405000" },
    "evses": [
      {
        "uid": "ALP-HYC-001-1",
        "evse_id": "DE*EXA*E001*1",
        "status": "AVAILABLE",
        "capabilities": ["REMOTE_START_STOP_CAPABLE", "RESERVABLE"],
        "connectors": [
          {
            "id": "1",
            "standard": "IEC_62196_T2_COMBO",
            "format": "CABLE",
            "power_type": "DC",
            "max_voltage": 920,
            "max_amperage": 500,
            "max_electric_power": 400000,
            "last_updated": "2026-11-19T09:03:54Z"
          }
        ],
        "last_updated": "2026-11-19T09:05:26Z"
      }
    ],
    "time_zone": "Europe/Berlin",
    "last_updated": "2026-11-19T09:05:26Z"
  },
  "status_code": 1000,
  "status_message": "Success",
  "timestamp": "2026-11-19T09:05:28Z"
}
```

### Get an EVSE

```
GET /2.3.0/locations/{location_id}/{evse_uid}
GET /2.3.0/locations/{location_id}/{evse_uid}/{connector_id}
```

`data` is the EVSE or Connector object, as inside the Location above. Ids match without
regard to case, as OCPI's `CiString` requires.

### How the fields are filled

| Field | Source |
|---|---|
| `status` | The station's own status ([mapping](../concepts.md#evse-status)). `UNKNOWN` while it is offline. A station-wide fault overrides every EVSE. cpms's reservation records never override it. |
| `capabilities` | `REMOTE_START_STOP_CAPABLE` always. `RESERVABLE` unless the EVSE has `reservable: false`. `UNLOCK_CAPABLE` only when every connector is a `SOCKET` (a tethered cable has no lock to release). |
| Connector `last_updated` | The config file's modification time, read at startup. |
| EVSE `last_updated` | The later of that and its last status change. Repeats that change nothing do not move it. |
| Location `last_updated` | The latest of all. |

---

## Sessions

Spec: [Sessions module](https://github.com/ocpi/ocpi/blob/release-2.3.0-bugfixes/mod_sessions.asciidoc)
(sender interface, the pull model). How cpms [pushes](../guides/ocpi-sessions.md) sessions, and what
[`GET`](../guides/ocpi-sessions.md#pull-sessions-with-get) serves, is in the guide.

```
GET /2.3.0/sessions?date_from={date_from}
```

| Query parameter | Default | |
|---|---|---|
| `date_from` | | **Required.** Inclusive, on the Session's `last_updated` |
| `date_to` | | Exclusive |
| `offset` | `0` | |
| `limit` | `100` | Maximum 100 |

The headers are those of [List locations](#list-locations). `data` is an array of Session objects,
oldest start first, of the sessions that are shareable: those with an eMSP token, on an EVSE in the
config.

```
PUT /2.3.0/sessions/{session_id}/charging_preferences
```

Always HTTP 404 with status `2001`: no EVSE of cpms has `CHARGING_PREFERENCES_CAPABLE`.

---

## CDRs

Spec: [CDRs module](https://github.com/ocpi/ocpi/blob/release-2.3.0-bugfixes/mod_cdrs.asciidoc)
(sender interface). See [Send CDRs to the partner](../guides/ocpi-cdrs.md#pull-cdrs-with-get).

```
GET /2.3.0/cdrs
```

| Query parameter | Default | |
|---|---|---|
| `date_from` | | Inclusive, on the CDR's `last_updated` (its creation) |
| `date_to` | | Exclusive |
| `offset` | `0` | |
| `limit` | `100` | Maximum 100 |

The headers are those of [List locations](#list-locations). `data` is an array of CDR objects,
oldest first, every CDR cpms holds.

---

## Commands

Spec: [Commands module](https://github.com/ocpi/ocpi/blob/release-2.3.0-bugfixes/mod_commands.asciidoc).
The full story, with the results and the replace and cancel flows, is in
[Take commands from the partner](../guides/ocpi-commands.md).

```
POST /2.3.0/commands/{command}
```

`{command}` is `RESERVE_NOW`, `CANCEL_RESERVATION`, `START_SESSION`, `STOP_SESSION` or
`UNLOCK_CONNECTOR`. Every body carries a `response_url`; the rest is the spec's object for
the command. The answer is a `CommandResponse`:

```json
{
  "data": { "result": "ACCEPTED", "timeout": 65 },
  "status_code": 1000,
  "status_message": "Success",
  "timestamp": "2026-11-23T14:58:12Z"
}
```

| `result` | Meaning |
|---|---|
| `ACCEPTED` | Passed on; the outcome follows at `response_url`. `timeout` is in seconds. |
| `REJECTED` | Refused without asking the station: unknown location (with `status_code` `2003`), EVSE or connector, charger offline, a token that is not an OCPP `idTag`, an expiry less than a minute ahead. `timeout` is 0. |
| `NOT_SUPPORTED` | Unknown command type, or `RESERVE_NOW` for an EVSE with `reservable: false`. |
| `UNKNOWN_SESSION` | `STOP_SESSION` for a `session_id` that is not an active transaction. |

A body that is not valid JSON, or lacks a field the command needs, is HTTP 400 with `2001`. So
is one whose `response_url` is not on a host the registered partner gave at registration (its
`versions` URL or an endpoint), with the same scheme and port.

---

## Tokens

Spec: [Tokens module](https://github.com/ocpi/ocpi/blob/release-2.3.0-bugfixes/mod_tokens.asciidoc)
(receiver interface). The full story, with what the station is told, is in
[Take tokens from the partner](../guides/ocpi-tokens.md).

```
GET   /2.3.0/tokens/{country_code}/{party_id}/{token_uid}[?type={type}]
PUT   /2.3.0/tokens/{country_code}/{party_id}/{token_uid}[?type={type}]
PATCH /2.3.0/tokens/{country_code}/{party_id}/{token_uid}[?type={type}]
```

`country_code` and `party_id` are the partner's, as the Token's owner, and must be one of its
`EMSP` roles. `type` is `RFID` unless given. `PUT` takes a whole Token and answers `201` (new)
or `200` (replaced) with no `data`; `PATCH` takes the fields to change and must carry
`last_updated`; `GET` answers the Token as stored.

---

## Limits

| | |
|---|---|
| Request body | 1 MiB |
| Unknown JSON fields | Accepted, as OCPI requires |
| Read headers / whole request | 10 s / 30 s |
| Write response | 60 s |
| Idle keep-alive | 120 s |

`cpms run --log-level debug` logs one line per request: method, path, status, duration,
request id and correlation id.

---

## What cpms calls at the partner

All calls carry `Authorization: Token <base64 of TOKEN_B>`, a fresh `X-Request-ID` and an
`X-Correlation-ID`. The calls to a functional module (sessions, CDRs, tokens) also carry the
routing headers of a functional module, `OCPI-from-country-code` and `OCPI-from-party-id` (ours) and
`OCPI-to-country-code` and `OCPI-to-party-id` (the partner's `EMSP` role from its
credentials, left out if it registered none).

| Call | To | When |
|---|---|---|
| `GET` | the partner's versions URL, then the 2.3.0 details | during registration |
| `PATCH {locations}/{country_code}/{party_id}/{location_id}/{evse_uid}` | `locations` RECEIVER | an EVSE status changes. [Push status](../guides/ocpi-push.md) |
| `POST {response_url}` | the command's own URL | the result of a command. [Commands](../guides/ocpi-commands.md) |
| `PUT {sessions}/{country_code}/{party_id}/{session_id}` | `sessions` RECEIVER | the session has not been sent yet, or a `PATCH` failed. [Push sessions](../guides/ocpi-sessions.md) |
| `PATCH {sessions}/{country_code}/{party_id}/{session_id}` | `sessions` RECEIVER | the session changes: `kwh`, new `charging_periods`, `status`, `end_date_time`, always `last_updated` |
| `POST {cdrs}` | `cdrs` RECEIVER | a session completed: its CDR, again until the partner accepts it, and on `cpms cdr resend` and `cpms cdr credit`. The partner's answer carries the CDR's URL in `Location`. [Send CDRs](../guides/ocpi-cdrs.md) |
| `POST {tokens}/{token_uid}/authorize?type=RFID` | `tokens` SENDER | a station sends `Authorize`, or `StartTransaction` for a tag cpms does not accept, with body `{ "location_id", "evse_uids" }`; one call per card, held for two minutes. [Real-time authorization](../guides/ocpi-tokens.md#real-time-authorization) |

`{country_code}` and `{party_id}` are ours (`ocpi.country_code`, `ocpi.party_id`), as the
objects' owner.
