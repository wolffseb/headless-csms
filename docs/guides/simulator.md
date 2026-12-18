# Test with the simulator

`cpms simulate charger` is a charge point built into the binary. It dials a CSMS and
behaves like a station, so everything runs on a laptop and in CI.

```sh
cpms run                 # terminal 1
cpms simulate charger    # terminal 2
```

With no flags it reads the same config and connects to the CSMS that `cpms run` serves.

## Scenarios

`--scenario` makes the station misbehave on purpose. This is how the unhappy paths are tested.

| Scenario | Behaviour | Tests |
|---|---|---|
| `normal` | A cooperative station (default). | The happy path |
| `reject-reserve` | Refuses every `ReserveNow` and stops advertising the Reservation profile. | `cpms probe` exit 10 |
| `occupied` | Answers `ReserveNow` with `Occupied`. | Exit 5 |
| `slow` | Stalls every answer past the call timeout. | Exit 7 |
| `unlock-fails` | Refuses to release the cable lock. | Exit 8 |
| `silent` | Boots, then sends nothing while still answering pings. | `heartbeat_timeout` |
| `reject-profile` | Answers every `SetChargingProfile` with `Rejected`. | `cpms limit`, exit 4 |
| `offline-tx` | Charges through an outage and replays it. See [Offline](#offline-and-reconnect). | Transaction replay |

## Flags

| Flag | Default | Does |
|---|---|---|
| `--scenario` | `normal` | See above. |
| `--meter-interval 10s` | off | Sends `MeterValues` this often during a session. |
| `--reconnect` | off | Redials when the connection drops, instead of exiting. |
| `--allow-foreign-tag` | off | Lets another tag start on a reserved connector. |
| `--csms URL` | from `server.ocpp_bind` | The CSMS to dial. |
| `--id`, `--connectors`, `--tag` | from config | Fake a different station. With several `chargers:` in config, `--id` is required and picks one: `cpms simulate charger --id PRUESTEL_001` gets that charger's EVSEs as connectors. An id the config does not list is refused as a typo, unless `--csms` or `--connectors` is given: then it is a station of someone else's, with one connector unless `--connectors` says more. |
| `--stdin` | off | Reads driver actions from standard input. See [Tap a card](#tap-a-card-and-plug-in). |
| `--vendor`, `--model` | Alpitronic HYC300 | What `BootNotification` reports. |
| `--log-level` | `info` | `debug`, `info`, `warn` or `error`. |

## Tap a card and plug in

Left alone, the station only starts a session when the CSMS sends `RemoteStartTransaction`.
With `--stdin` it also takes the driver's part: type a line, or pipe a script in. Each
line is one action, and the station answers with one line saying what happened.

```sh
cpms simulate charger --stdin
tap 1 04A1B2C3D4        # Authorize, then start if the CSMS accepts the tag
tap 1 NOBODY            # tap 1 NOBODY: authorize Invalid, refused: tag not authorized
stop 1                  # stop 1: stopped transaction 1 (Local)
```

| Line | Sends | Notes |
|---|---|---|
| `tap <connector> [tag]` | `Authorize`, then `StatusNotification` Preparing and `StartTransaction` | Only an `Accepted` answer starts. Anything else leaves the connector as it was. |
| `start <connector> [tag]` | `StatusNotification` Preparing and `StartTransaction`, no `Authorize` | A station that leaves the check to the CSMS. This is how a start with an unknown tag reaches it. |
| `stop <connector> [tag]` | `StopTransaction`, reason `Local`, `idTag` the card | The session's own tag stops it. Another tag is checked with `Authorize`, and a refusal leaves the session running. Without a tag, the session's own. |
| `unplug <connector>` | `StopTransaction`, reason `EVDisconnected` | |
| `help` | | Lists the lines. Blank lines and lines starting with `#` are ignored. |

The tag defaults to `--tag`, then `auth.default_id_tag`. A line waits for the station to
be booted, so a script can be piped in at start-up. A bad line is reported and the next
one still runs. At the end of input the station keeps running until Ctrl-C.

A connector that already has a session, or is starting one, answers `refused: connector
busy` without asking the CSMS. A reserved connector answers `refused: connector reserved
for another idTag` for any tag but the reserved one, again without asking (OCPP 1.6
§5.13). The reserved tag redeems the reservation: its `StartTransaction` carries
`reservationId`. Sessions started this way stream meter values with `--meter-interval`
exactly like remote ones.

If the CSMS answers `StartTransaction` with an `idTagInfo.status` other than `Accepted`
(`start` with an unknown tag does that), the station stops the session again with a
`StopTransaction` of reason `DeAuthorized` and the transaction id the CSMS assigned, as a
station with `StopTransactionOnInvalidId` true must (OCPP 1.6 §3.5.4). A
`RemoteStartTransaction` the CSMS then refuses ends the same way.

In Go tests, the same actions are methods on `simulator.Simulator`: `Tap`,
`StartWithTag`, `StopWithTag` and `Unplug`. Each returns a result saying what the CSMS
answered (`AuthorizeStatus`, `StartStatus`, `TransactionID`) or why the station refused by
itself (`Refusal`); an error means the station could not try, for instance because it is
not connected.

## One session per connector

A connector takes one start at a time. A `RemoteStartTransaction` on a connector that is
charging, or that has accepted a start whose `StartTransaction` has not gone out yet, is
`Rejected`, and the running session is left alone. For the same reason a `ReserveNow` on
such a connector is answered `Occupied`, instead of being accepted and then making the
station refuse its own start.

## Meter values

With `--meter-interval`, a running session streams four readings from a simulated car:

| Measurand | Value |
|---|---|
| `Power.Active.Import` | 50 kW, constant, capped by any charging limit |
| `Current.Import` | Power at 400 V |
| `Energy.Active.Import.Register` | Rises with power × time |
| `SoC` | From 20 % on a 75 kWh battery, full after about 72 minutes |

When the battery is full, power and current drop to 0 and the connector reports
`SuspendedEV` once, as a real car does. The session runs on until it is stopped.

Without `--meter-interval` nothing is streamed and a session moves the meter by a flat
1000 Wh. The `silent` scenario never sends meter values.

??? note "Configuration keys the simulator answers"
    `ChangeConfiguration` works for `MeterValueSampleInterval`, `HeartbeatInterval` and
    `ConnectionTimeOut`. `MeterValuesSampledData` is read-only (the stream does not follow
    it), so `cpms config set` gets `Rejected` there.

## Charging profiles

The simulator advertises the SmartCharging profile and answers `SetChargingProfile`,
`ClearChargingProfile` and `GetCompositeSchedule`.

| Limit | Value |
|---|---|
| Rate units | `Power` and `Current` |
| Max stack level | 8 |
| Max periods per schedule | 24 |
| Max profiles installed | 10 |

Beyond those it answers `Rejected`. The streamed power and current follow the active limit.

??? note "How the simulator applies profiles"
    - Profiles are kept per connector (`0` is the station). One with the same id, or the
      same purpose and stack level, replaces the one before.
    - A `TxProfile` needs a running transaction and ends with it. A `TxDefaultProfile` can
      be set while the connector is reserved.
    - The limit is the highest stack level per purpose, `TxProfile` over
      `TxDefaultProfile`, capped by the connector's share of `ChargePointMaxProfile`.
    - `ChargePointMaxProfile` is split evenly between the connectors with a running
      transaction. An unused share is not handed to the others.
    - Simplified: `Relative` schedules start "now", `Recurring` ones are read in their
      current recurrence only, and `GetCompositeSchedule` does not convert units (asking in
      A for profiles in W is `Rejected`).
    - Profiles survive a reconnect and a `Reset` (OCPP 1.6 errata 3.37), but not a restart
      of the simulator.

## Reservations

A reserved connector refuses a start for any tag but the reserved one, as
OCPP 1.6 §5.13 requires: a local start fails, a `RemoteStartTransaction` is `Rejected`, and
the reservation stays. The reserved tag's start carries `reservationId`.

`--allow-foreign-tag` turns the refusal off, to test how a CSMS copes: the session starts
without `reservationId` and the reservation is dropped.

## Offline and reconnect

By default the simulator exits when its connection drops. With `--reconnect` it behaves
like a station:

```mermaid
sequenceDiagram
    participant Sim as Simulator
    participant CSMS as cpms run
    Sim-xCSMS: connection drops
    Note over Sim: keeps charging, queues<br/>Start / MeterValues / Stop
    loop backoff 1 s, 2 s, 4 s ... 30 s
        Sim->>CSMS: redial
    end
    Sim->>CSMS: BootNotification
    CSMS-->>Sim: Accepted
    Sim->>CSMS: queued transaction messages, in order
    Sim->>CSMS: StatusNotification per connector
```

The `offline-tx` scenario runs that end to end. It implies `--reconnect` and
`--meter-interval 1s`. It starts a transaction on connector 1 and waits for the connection
to drop (stop `cpms run`). Offline it queues 3 meter values, stops the transaction, and
starts and stops a second one. Then it redials and delivers the queue.

A queued message leaves the queue only when the CSMS has answered it:

| Answer | What happens |
|---|---|
| `CALLRESULT` | Delivered. |
| `CALLERROR`, or no answer in time | Sent again after the backoff, at most 3 times, then given up. |
| The connection drops | Stays queued, with everything behind it. |

??? note "Details of the offline queue"
    - Each message keeps the timestamp it was made with. Status changes are not queued: the
      status round after the boot reports where each connector ended up.
    - A session started offline runs under a placeholder id that never goes on the wire.
      Once the CSMS has answered the `StartTransaction`, the queued `MeterValues` and
      `StopTransaction` carry the CSMS's id.
    - A `StartTransaction` that is given up takes its session's queued messages with it,
      and a session still running ends locally.
    - A replayed `StartTransaction` answered with an `idTagInfo.status` other than
      `Accepted` ends a running session with reason `DeAuthorized` (OCPP 1.6 §3.5.4).
    - The queue lives in memory. Offline starts are always allowed:
      `LocalAuthorizeOffline` and `AllowOfflineTxForUnknownId` are not consulted yet.
    - The first dial is not retried: a CSMS that cannot be reached at start-up is more
      likely a wrong `--csms` than an outage. A `BootNotification` the CSMS rejects after a
      reconnect makes the simulator exit non-zero.
    - Rules followed: OCPP 1.6 §3.7 (queue order) and §3.7.1 (retries).
    - For tests, `simulator.Options.ResumeWithoutBoot` makes a redial skip the boot and
      the status round, like the Alpitronic HYC50.
