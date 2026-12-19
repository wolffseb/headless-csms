# Send a broken or duplicate message on demand

The **fault switch** makes the running `cpms run` send the next messages of an OCPI module
**broken** or **twice**, so that a partner's receiver can be tested for what it does with them.
It is for negative tests: does the partner's Sessions receiver refuse a Session without
`last_updated`? Does its CDRs receiver cope with the same CDR twice?

```sh
cpms fault arm broken --module sessions            # the next Session message, also broken
cpms fault arm duplicate --module cdrs --count 2   # the next two CDRs, each twice
cpms fault status                                   # what is armed, and how much is left
cpms fault clear                                    # disarm
```

!!! warning "A real partner receives these messages"
    A faulty message is a real message on the wire. Arm it only against a partner you mean to
    test, never against a production partner by accident.

## It cannot go off by accident

- **Off by default.** Nothing is armed at start. There is no config key for it and nothing in
  `state.json`.
- **Only armed at runtime**, by `cpms fault arm`, which needs both the fault and the module.
- **Not persisted.** A restart of `cpms run` disarms everything.
- **Counted.** `--count N` (default 1, at most 100) faults the next N messages of the module, and
  it is off again after them. A module has one fault at a time: arming it again replaces the
  first.
- **Loud.** Arming, clearing, and every faulty message are logged at WARN, and `cpms status`
  shows `FAULT SWITCH ARMED` and what is left while anything is armed.

## What the faults do

The modules whose outgoing messages can be faulty:

| `--module` | Messages | The corruption of `broken` |
|---|---|---|
| `sessions` | the `PUT` and `PATCH` of a [Session](ocpi-sessions.md) | the required field `last_updated` is removed (the `PUT`'s Session has it with cardinality 1; "Any request to the `PATCH` method SHALL contain the `last_updated` field") |
| `cdrs` | the `POST` of a [CDR](ocpi-cdrs.md), including a resend and a credit CDR | `total_energy` is sent as a string instead of a number |
| `locations` | the `PATCH` of an EVSE [status](ocpi-push.md) | `status` is `NOT_A_STATUS`, which is none of the EVSE statuses |

Each module has one corruption, always the same, so a test knows what to expect. Only the bytes
that go out are changed: the object cpms keeps is not.

**`duplicate`**: the message goes out as it is, and then once more, right after the answer to the
first: the same URL and the same bytes. The second is a request of its own with its own
`X-Request-ID`, as a retry is. The caller sees the answer to the first only.

**`broken`**: a corrupted copy of the message goes out **first**, and then the real message follows,
unchanged. So:

- the real object is **never lost**: it is sent as it always was;
- cpms **does not repair** anything, and nothing hides the fault: the answer to the broken copy
  (a strict receiver says `2001` and does not store it) is only logged, and the sender never sees
  it. The sender's own rules, retry and backoff, apply to the real message only;
- the real state follows with the very next message, which is the one that went out anyway.

A message that cannot be corrupted (it has no such field) is sent once, as it is, with a warning.

### What a receiver sees

| Fault | The receiver gets | A compliant receiver |
|---|---|---|
| `broken`, `sessions` | a `PUT`/`PATCH` without `last_updated`, then the real one | answers a client error (`2001`) to the first and stores the second |
| `duplicate`, `sessions` | the same `PUT` twice | the `PUT` replaces the object, so nothing changes |
| `duplicate`, `sessions` (a `PATCH` with periods) | the same `PATCH` twice | has to notice: a `PATCH` *adds* its `charging_periods`, so applying it twice doubles a period |
| `broken`, `cdrs` | a CDR with a string `total_energy`, then the real CDR | refuses the first (`2001`), takes the second |
| `duplicate`, `cdrs` | the same CDR `id` twice | "a CDR cannot be changed or replaced once sent": answers the second as the first, keeps one |
| `broken`, `locations` | a status `PATCH` with an unknown status, then the real one | refuses the first |

The compliance suite runs all of these against a [strict mock eMSP](../compliance.md) and checks that
it records each as a *broken* or *duplicate* violation, and nothing else.

## The commands

See the [CLI reference](../reference/cli.md#cpms-fault-arm).

`cpms fault status --json` prints `{"armed": [{"module", "mode", "remaining", "sent"}]}`, and
`cpms status --json` has the same under `ocpi.faults` while anything is armed.
