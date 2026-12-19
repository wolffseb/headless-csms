# Take tokens from the partner

The partner (the eMSP) owns the cards its drivers use, and tells cpms about them with the
[Tokens module](https://github.com/ocpi/ocpi/blob/release-2.3.0-bugfixes/mod_tokens.asciidoc).
cpms keeps what it is sent and uses it at the station: a card the partner has whitelisted
starts a session without anybody being asked, and the session names the card as its
`cdr_token`. This page is the **Receiver** interface, with cpms as the CPO. The other half,
asking the partner in real time about a card it has not whitelisted, is described under
[Real-time authorization](#real-time-authorization).

```mermaid
sequenceDiagram
    participant P as Partner
    participant C as cpms run
    participant St as Station

    P->>C: PUT .../tokens/NL/ABC/04A1B2C3D4 { Token, whitelist: ALWAYS }
    C-->>P: 201 { status_code: 1000 }
    St->>C: Authorize 04A1B2C3D4
    C-->>St: Accepted (from the token, nobody asked)
    St->>C: StartTransaction 04A1B2C3D4
    Note over C: the Session carries cdr_token + auth_method WHITELIST
```

## The requests

```
GET   {tokens}/{country_code}/{party_id}/{token_uid}[?type={type}]
PUT   {tokens}/{country_code}/{party_id}/{token_uid}[?type={type}]
PATCH {tokens}/{country_code}/{party_id}/{token_uid}[?type={type}]
Authorization: Token <base64 of TOKEN_C>
```

`{tokens}` is the `tokens` `RECEIVER` URL in the version details
(`{ocpi.public_base_url}/2.3.0/tokens`). The partner's token is its own, so
`country_code` and `party_id` are **the partner's**, and must be an `EMSP` role from the
credentials it registered with. `type` defaults to `RFID`; a Token is identified by
`country_code`, `party_id`, `uid` and `type`, so an `APP_USER` Token can share a `uid` with
an `RFID` one.

| Method | Does | Answer |
|---|---|---|
| `GET` | The Token as stored | `200` with the Token, or `404` with `2004` (Unknown Token) |
| `PUT` | Creates or replaces. Optional fields left out revert to none | `201` for a new Token, `200` for a replaced one, no `data` |
| `PATCH` | Changes the fields it names, the rest stay. A `null` removes an optional field. **Must carry `last_updated`** | `200`, or `200` with `2004` when cpms has no such Token |
| `POST`, `DELETE` | Not in the spec for this interface | `405` |

An example `PUT` body is the spec's full RFID Token:

```json
{
  "country_code": "NL", "party_id": "ABC", "uid": "04A1B2C3D4", "type": "RFID",
  "contract_id": "NL-ABC-C00012345-X",
  "visual_number": "DF000-2001-8999-1", "issuer": "Example eMSP", "group_id": "DF000-2001-8999",
  "valid": true, "whitelist": "ALLOWED", "language": "it", "default_profile_type": "GREEN",
  "energy_contract": { "supplier_name": "Example Energy", "contract_id": "0123456789" },
  "last_updated": "2026-12-10T17:25:10Z"
}
```

and invalidating a Token is a `PATCH`: `{ "valid": false, "last_updated": "2026-12-11T08:00:00Z" }`.

### What is checked

A Token needs `country_code` (2), `party_id` (3), `uid` (36), `type`, `contract_id` (36),
`issuer` (64), `valid`, `whitelist` and `last_updated`; the lengths are the spec's, and ids
are printable ASCII. `whitelist` is `ALWAYS`, `ALLOWED`, `ALLOWED_OFFLINE` or `NEVER`;
`default_profile_type` is `CHEAP`, `FAST`, `GREEN` or `REGULAR`; `language` is two letters.
`type` is an open enum, so a type cpms has not heard of is stored. `last_updated` is an OCPI
DateTime: UTC with a `Z` or no zone, at most 25 characters. Unknown fields are ignored.

The URL and the body must agree: `country_code`, `party_id` and `uid` (without regard to
case) and `type` (which defaults to `RFID` in the URL). A `PATCH` is checked as the whole
Token it leaves behind, and nothing changes if that is not valid.

| What is wrong | HTTP | `status_code` |
|---|---|---|
| The body is not JSON | `400` | `2001` |
| The body is JSON, but not a valid Token, or does not match the URL, or a `PATCH` has no `last_updated` | `200` | `2001`, with what is wrong in `status_message` |
| The URL's party is not an `EMSP` role of the registered partner | `404` | `2000` |
| `GET` of a Token cpms does not have | `404` | `2004` |
| `PATCH` of a Token cpms does not have | `200` | `2004`: the eMSP is to `GET`, and `PUT` it |
| The Token could not be written to `state.json` | `200` | `3000` |

The `200` for an invalid body is the spec's: "If a request is syntactically valid JSON and
addresses an existing resource ... an HTTP error status code MUST NOT be returned". The `404`
for another party's URL is the spec's allowance for "blocking client access to objects that
do not belong to them". Every answer carries the four routing headers: from us, to the
party that sent the request (or, without its headers, the party in the URL).

## Where tokens are kept

Core keeps them, in memory and in `state.json` (`version` 5 and up, `tokens`), the **5000**
written last. A partner with more cards than that has the oldest forgotten; a card cpms no
longer knows is treated like any unknown card. A `PUT` counts as a write, so a card the
partner keeps refreshing stays. Pushes are acknowledged after the file is written, so what
the partner was told is what survives a restart.

## What the station gets

An OCPP `idTag` is matched with the `uid` of an **`RFID`** Token, without regard to case
(OCPP 1.6 §7.15). Whether cpms may accept it without asking the partner is the Token's
`whitelist`, from
[WhitelistType](https://github.com/ocpi/ocpi/blob/release-2.3.0-bugfixes/mod_tokens.asciidoc#whitelisttype-enum):

| `whitelist` | `valid: true` | `valid: false` |
|---|---|---|
| `ALWAYS` | Accepted. Real-time authorization is not allowed. | Refused |
| `ALLOWED` | Accepted. Real-time authorization is allowed, and cpms chooses to whitelist. | Refused |
| `ALLOWED_OFFLINE` | Real-time authorization is required, unless the partner cannot be reached | Real-time authorization is required |
| `NEVER` | Real-time authorization only | Real-time authorization only |

This build has no real-time authorization yet, so the last two rows are **refused** (the
station is told `Invalid`): the spec forbids whitelisting them, and the stricter reading is
not to accept on doubt. The accepted answer has no `expiryDate`, as for a configured tag.

!!! note "A choice where the spec is silent"
    For a token that is `valid: false` and whitelisted `ALWAYS` the spec says both that cpms
    "shall always allow any use of this Token" and that "the validity of a Token has no
    influence" on whether authorization may be real-time. cpms takes the stricter reading: an
    invalid token does not charge from the whitelist, because invalidating is the only way the
    eMSP can take a token away ("deleting is not possible").

A station that keeps an Authorization Cache may go on accepting a card it was told `Accepted`
for after the partner invalidated it: cpms cannot recall a cache entry, and an answer without
`expiryDate` has no end (OCPP 1.6 §7.27). Keep the station's cache off if that matters.

A tag from `auth.default_id_tag` or `auth.id_tags`, a reservation or a `START_SESSION` is
accepted as before, and a pushed token never overrides them.

### The session

A session started with a pushed token has it as `cdr_token` (`country_code`, `party_id`,
`uid`, `type`, `contract_id`), `auth_method` `WHITELIST` ("Whitelist used for
authentication, no request to the eMSP has been performed") and no
`authorization_reference`: nobody gave one. A command's token wins, with its own method
and reference; see [where a session gets its token](ocpi-sessions.md#where-a-session-gets-its-token-and-reference).
A tag cpms accepts for another reason that is also a pushed token names it the same way.

## Real-time authorization

Not built yet: a station that taps a card the partner has not whitelisted is refused.

## Not done

- The Tokens **sender** interface (cpms asking the partner for its whole list with `GET`).
- Tokens of other types than `RFID` are stored, but never matched with an OCPP `idTag`: an
  `APP_USER` token starts a session through a `START_SESSION` command.
- `group_id` (OCPP `parentIdTag`) is stored and not used.
- `default_profile_type` and `energy_contract` are stored and not used.
- A `PUT` or `PATCH` with a `last_updated` older than the stored one is applied all the same:
  the spec has no rule for it.
