// Package emsp is a strict mock OCPI 2.3.0 eMSP for tests. It is test
// tooling: nothing that cpms ships may import it (the compliance suite has a
// guard test for that).
//
// The mock plays both sides an eMSP plays against a CPO:
//
//   - It serves the eMSP's endpoints: versions and version details,
//     credentials (GET, and DELETE when the CPO unregisters), the Sessions
//     receiver (GET, PUT, PATCH), the CDRs receiver (POST, and GET at the
//     Location it answered), the Locations receiver (GET, PUT, PATCH), the
//     Tokens sender (GET list, and POST {uid}/authorize for real-time
//     authorization), and the Commands sender (the response_url of every
//     command it sent).
//   - It is a client of the CPO: it registers (Register, UpdateCredentials,
//     Unregister, CredentialsCall), pushes Tokens (PutToken, PatchToken,
//     GetToken), sends commands (SendCommand), and pulls Locations, Sessions
//     and CDRs (Pull, GetObject), following Link rel="next".
//
// Every request it receives and every response it gets is checked against
// the specification: the Authorization header and token, X-Request-ID and
// X-Correlation-ID, the routing headers (required on Functional Modules,
// forbidden on Configuration Modules), Content-Type, the response envelope
// and HTTP/OCPI status codes, pagination headers and paging, and every object
// through internal/ocpitest/ocpischema. Rules between messages are checked
// too: client owned object URLs, last_updated never going back, a COMPLETED
// Session not changing, a PATCH only for an object PUT before, a Session's
// kwh against its ENERGY, a CDR against its Session and its tariff, a credit
// CDR against the original, authorization_reference against what the mock
// gave in a command or a real-time authorization, a fresh TOKEN_C on every
// registration and update.
//
// Each breach becomes a Violation: Kind (Broken or Duplicate), Direction
// (DirRequest: a request the CPO sent; DirResponse: the CPO's answer to the
// mock), Module, Call, Rule, Ref (the spec section, "file § heading"), Path
// and Value. Violations() lists them, Consume takes the ones a scenario
// provoked on purpose, and RequireNoViolations fails a test with the rest and
// the exchange log. Unknown JSON fields are not violations: the spec forbids
// rejecting a payload for them (transport_and_format.asciidoc § Non-specified
// JSON fields); they are Notes.
//
// A broken object is answered with OCPI status 2001 and kept only in the
// history (Options.AcceptBroken stores it anyway). A CDR id POSTed again is a
// Duplicate and is answered as the first time, so that a CPO retrying after a
// lost answer stops.
//
// Scripting, for scenarios:
//
//   - InjectFault(module, method, Fault{Kind, HTTPStatus, OCPIStatus, Delay,
//     Times}): answer HTTP 5xx, answer an OCPI error, answer late, or drop
//     the connection, for the next Times requests.
//   - SetUnreachable(true/false): take the mock off the network and back on
//     the same address.
//   - SetAuthorization(uid, Authorization{Allowed, Reference, Token}): the
//     real-time authorization answer per token uid; a uid without one is
//     unknown (HTTP 404, status 2004, no data).
//
// What it received is kept for assertions: Sessions (each with Current and
// every Update), CDRs, RejectedCDRs, LocationUpdates, Commands (with their
// Results), AuthRequests, UnregisteredByCPO. WaitFor, WaitForSession,
// WaitForCDR, WaitForLocationUpdate and WaitForCommandResult block until a
// condition holds, re-checking whenever the mock records something, so tests
// need no sleeps.
package emsp
