package ocpi

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"
)

// StatusCode is an OCPI status code, the four-digit `status_code` of the
// response envelope. It is separate from the HTTP status: a request that
// reaches the OCPI layer answers in this vocabulary.
type StatusCode int

// The status codes of OCPI 2.3.0 (status_codes.asciidoc). Hub errors (4xxx)
// are left out: there is no hub in this setup.
const (
	// StatusSuccess is the generic success code.
	StatusSuccess StatusCode = 1000

	// StatusClientError is the generic client error: the data sent by the
	// client cannot be processed.
	StatusClientError StatusCode = 2000
	// StatusInvalidParameters means invalid or missing parameters, e.g. a
	// missing field or a body that is not valid JSON.
	StatusInvalidParameters StatusCode = 2001
	// StatusNotEnoughInformation means the request carried too little
	// information, e.g. an authorization request without enough detail.
	StatusNotEnoughInformation StatusCode = 2002
	// StatusUnknownLocation means the request named a Location the server
	// does not know, e.g. a START_SESSION command for an unknown location.
	StatusUnknownLocation StatusCode = 2003
	// StatusUnknownToken means the request named a Token the server does not
	// know, e.g. real-time authorization of an unknown token.
	StatusUnknownToken StatusCode = 2004

	// StatusServerError is the generic server error: the request was
	// syntactically correct but could not be processed.
	StatusServerError StatusCode = 3000
	// StatusClientAPIUnusable means we could not use the client's API, e.g.
	// a GET against the counterparty failed during the credentials POST.
	StatusClientAPIUnusable StatusCode = 3001
	// StatusUnsupportedVersion means the parties share no OCPI version.
	StatusUnsupportedVersion StatusCode = 3002
	// StatusNoMatchingEndpoints means the parties have no mutual modules or
	// endpoints, or the expected minimal set is missing, during registration.
	StatusNoMatchingEndpoints StatusCode = 3003
)

// MaxBodyBytes caps every request body. OCPI requests are small objects; a
// larger body is a mistake or an attack, and either way not worth buffering.
const MaxBodyBytes = 1 << 20

// Response is the OCPI response envelope every answer is wrapped in.
type Response struct {
	// Data is omitted when nil: the spec advises leaving it unset where it
	// does not say what goes there, which includes every error.
	Data          any        `json:"data,omitempty"`
	StatusCode    StatusCode `json:"status_code"`
	StatusMessage string     `json:"status_message,omitempty"`
	Timestamp     string     `json:"timestamp"`
}

// FormatDateTime renders t as an OCPI DateTime: RFC 3339 in UTC with a
// literal "Z". OCPI says "+00:00 is not the same as UTC", so the zone is never
// left to time.RFC3339's formatting of a non-UTC location.
func FormatDateTime(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05Z")
}

// FormatDateTimeMillis is FormatDateTime with milliseconds ("…:09.123Z", 24
// characters, within DateTime's string(25)). Objects whose last_updated must
// move on every change, such as sessions, need it: two changes in one second
// would otherwise carry the same value.
func FormatDateTimeMillis(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.000Z")
}

// WriteOK answers HTTP 200 with data in a success envelope.
func WriteOK(w http.ResponseWriter, data any) {
	writeEnvelope(w, http.StatusOK, Response{
		Data:          data,
		StatusCode:    StatusSuccess,
		StatusMessage: "Success",
	})
}

// WriteCreated answers HTTP 201 with a success envelope and no data: the
// object a client owns was created by its PUT ("HTTP 201 - Created when the
// object has been newly created in the server system", status_codes.asciidoc).
func WriteCreated(w http.ResponseWriter) {
	writeEnvelope(w, http.StatusCreated, Response{StatusCode: StatusSuccess, StatusMessage: "Created"})
}

// ParseDateTime reads an OCPI DateTime. OCPI writes UTC with or without a
// "Z" (no zone means UTC) and allows fractional seconds; an explicit offset
// is not OCPI but is unambiguous, so it is accepted too.
func ParseDateTime(s string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, nil
	}
	return time.ParseInLocation("2006-01-02T15:04:05.999999999", s, time.UTC)
}

// WriteStatus answers HTTP 200 with data under the given OCPI status code.
// It is for the one place where the spec wants both: a command naming an
// unknown location answers 2003 and a CommandResponse.
func WriteStatus(w http.ResponseWriter, code StatusCode, message string, data any) {
	writeEnvelope(w, http.StatusOK, Response{Data: data, StatusCode: code, StatusMessage: message})
}

// WriteError answers with an HTTP status and an OCPI status code. Use an HTTP
// error status only for failures on the transport layer (auth, unparseable
// JSON, unknown resource); a request that reached the OCPI layer answers 200
// with a 2xxx or 3xxx code.
func WriteError(w http.ResponseWriter, httpStatus int, code StatusCode, message string) {
	writeEnvelope(w, httpStatus, Response{StatusCode: code, StatusMessage: message})
}

// WriteUnauthorized is the one answer for every way of not being allowed in:
// a missing header, bad Base64, an unknown token, a token without enough
// access, or one that went stale. Which it was is a hint for whoever is
// guessing.
func WriteUnauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", "Token")
	WriteError(w, http.StatusUnauthorized, StatusClientError, "Unauthorized")
}

func writeEnvelope(w http.ResponseWriter, httpStatus int, resp Response) {
	resp.Timestamp = FormatDateTime(nowFor(w))
	body, err := json.Marshal(resp)
	if err != nil {
		// Only a handler passing unmarshalable data gets here, which is a
		// bug; answer with something the peer can still parse.
		resp = Response{StatusCode: StatusServerError, StatusMessage: "response could not be encoded", Timestamp: resp.Timestamp}
		httpStatus = http.StatusInternalServerError
		body, _ = json.Marshal(resp)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(httpStatus)
	_, _ = w.Write(append(body, '\n'))
}

// nowFor returns the clock of the Server that handed out w, so tests can pin
// timestamps without the helpers growing a clock parameter. A writer from
// anywhere else falls back to the wall clock.
func nowFor(w http.ResponseWriter) time.Time {
	if c, ok := w.(interface{ ocpiNow() time.Time }); ok {
		return c.ocpiNow()
	}
	return time.Now()
}

// DecodeJSON reads the request body into v. On failure it has already
// answered, and it returns whether the handler should go on:
//
//   - a body that is not one JSON value: HTTP 400 with 2001, and HTTP 413 for
//     one over MaxBodyBytes. "When a message does not contain a valid JSON
//     string, the HTTP error 400 - Bad request MUST be returned."
//   - valid JSON that does not fit v (a string where an object is wanted, a
//     number for a string field): HTTP 200 with 2001. "The transport layer
//     ends after a message is correctly parsed into a (semantically
//     unvalidated) JSON structure", and to a request that reached the OCPI
//     layer "an HTTP error status code MUST NOT be returned"
//     (status_codes.asciidoc § Status codes).
//
// Unknown fields are accepted on purpose: OCPI forbids rejecting a payload
// for fields the spec does not document, and peers add vendor fields.
func DecodeJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	var raw json.RawMessage
	dec := json.NewDecoder(r.Body)
	err := dec.Decode(&raw)
	if err == nil {
		// One value, and nothing after it but whitespace.
		switch _, terr := dec.Token(); {
		case terr == io.EOF:
		case terr != nil:
			err = terr
		default:
			err = errors.New("unexpected data after the JSON value")
		}
	}
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			WriteError(w, http.StatusRequestEntityTooLarge, StatusClientError, "request body too large")
			return false
		}
		WriteError(w, http.StatusBadRequest, StatusInvalidParameters, "request body is not valid JSON")
		return false
	}
	if err := json.Unmarshal(raw, v); err != nil {
		msg := "request body does not have the shape of the object"
		var ute *json.UnmarshalTypeError
		if errors.As(err, &ute) && ute.Field != "" {
			msg = "field " + ute.Field + " has the wrong type (got a JSON " + ute.Value + ")"
		}
		WriteStatus(w, StatusInvalidParameters, msg, nil)
		return false
	}
	return true
}
