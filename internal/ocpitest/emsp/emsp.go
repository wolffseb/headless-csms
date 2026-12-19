package emsp

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Version is the OCPI version the mock speaks.
const Version = "2.3.0"

// Module identifiers, version_information_endpoint.asciidoc § ModuleID OpenEnum.
const (
	ModCredentials = "credentials"
	ModLocations   = "locations"
	ModSessions    = "sessions"
	ModCDRs        = "cdrs"
	ModTokens      = "tokens"
	ModCommands    = "commands"
	// ModVersions names the versions and version details endpoints, which
	// are not a module in version details but are a Configuration Module.
	ModVersions = "versions"
)

// AllModules are the module endpoints the mock lists in its version details
// by default, each with the role an eMSP plays in it.
var AllModules = []string{ModCredentials, ModLocations, ModSessions, ModCDRs, ModTokens, ModCommands}

// moduleRoles are the eMSP's interface roles: it receives what the CPO owns
// (locations, sessions, CDRs) and sends what it owns (tokens) and the
// commands. version_information_endpoint.asciidoc § Endpoint class: for
// credentials "It is advised to send "SENDER"".
var moduleRoles = map[string]string{
	ModCredentials: "SENDER",
	ModLocations:   "RECEIVER",
	ModSessions:    "RECEIVER",
	ModCDRs:        "RECEIVER",
	ModTokens:      "SENDER",
	ModCommands:    "SENDER",
}

// configurationModules are not routed. transport_and_format.asciidoc §
// Message Routing Headers: "The requests/responses to/from Configuration
// Modules: Credentials, Versions and Hub Client Info are not to be routed ...
// Thus routing headers SHALL NOT be used with these modules."
var configurationModules = map[string]bool{ModVersions: true, ModCredentials: true, "hubclientinfo": true}

// IsFunctional reports whether module is a Functional Module, whose requests
// and responses carry the routing headers.
func IsFunctional(module string) bool { return !configurationModules[module] }

// Options configure the mock.
type Options struct {
	// CountryCode and PartyID are the mock's own party; defaults NL and ABC.
	CountryCode, PartyID string
	// BusinessName goes into its credentials; default "Mock eMSP".
	BusinessName string
	// Versions are the versions its versions endpoint lists; default
	// []string{"2.3.0"}. Only 2.3.0 has details.
	Versions []string
	// Modules are the module endpoints its version details list; default
	// AllModules. Credentials is always listed: it "has to be implemented by
	// all OCPI implementations".
	Modules []string
	// Addr is where to listen; default "127.0.0.1:0".
	Addr string
	// AcceptBroken makes the mock store an object it found broken and answer
	// success. By default it answers OCPI status 2001 and keeps it only in the
	// history, as the spec advises for invalid or missing parameters.
	AcceptBroken bool
	// HTTPTimeout bounds each call the mock makes; default 10 s.
	HTTPTimeout time.Duration
}

// EMSP is the mock eMSP. All methods are safe for concurrent use.
type EMSP struct {
	opts Options
	http *http.Client

	// mu guards everything below.
	mu          sync.Mutex
	ln          net.Listener
	srv         *http.Server
	addr        string
	unreachable bool
	conns       map[net.Conn]struct{}
	closed      bool

	reg registration

	violations []Violation
	notes      []Note
	exchanges  []string
	// requestIDs are the X-Request-IDs the CPO has used, to catch one used
	// twice.
	requestIDs map[string]string
	// received counts the CPO's requests by "module METHOD".
	received map[string]int
	// pulled counts the pages the mock fetched from the CPO, by module.
	pulled map[string]int

	faults []*faultRule
	auth   map[string]Authorization

	store store

	// changed is closed and replaced on every change a wait helper may be
	// waiting for.
	changed chan struct{}
	seq     int
}

// registration is the mock's view of its link with the CPO.
type registration struct {
	// tokenB is what the CPO must send to the mock; pendingB is a new one on
	// offer during a POST or PUT, accepted alongside until that finishes.
	tokenB, pendingB string
	// tokenC is what the mock sends to the CPO.
	tokenC string
	// tokenA is what the mock used to register, kept to test it is refused.
	tokenA string
	// issuedC are every TOKEN_C the CPO ever handed out, to see that a new
	// one is new.
	issuedC        []string
	cpoVersionsURL string
	cpoVersion     string
	cpoEndpoints   []Endpoint
	cpoRoles       []PartyRole
	registered     bool
}

// Endpoint is one entry of the CPO's version details.
type Endpoint struct {
	Identifier string `json:"identifier"`
	Role       string `json:"role"`
	URL        string `json:"url"`
}

// PartyRole is one of the CPO's CredentialsRoles.
type PartyRole struct {
	Role        string `json:"role"`
	CountryCode string `json:"country_code"`
	PartyID     string `json:"party_id"`
}

// New starts the mock.
func New(opts Options) (*EMSP, error) {
	if opts.CountryCode == "" {
		opts.CountryCode = "NL"
	}
	if opts.PartyID == "" {
		opts.PartyID = "ABC"
	}
	if opts.BusinessName == "" {
		opts.BusinessName = "Mock eMSP"
	}
	if len(opts.Versions) == 0 {
		opts.Versions = []string{Version}
	}
	if len(opts.Modules) == 0 {
		opts.Modules = AllModules
	}
	if opts.Addr == "" {
		opts.Addr = "127.0.0.1:0"
	}
	if opts.HTTPTimeout <= 0 {
		opts.HTTPTimeout = 10 * time.Second
	}
	e := &EMSP{
		opts:       opts,
		http:       &http.Client{Timeout: opts.HTTPTimeout},
		conns:      map[net.Conn]struct{}{},
		requestIDs: map[string]string{},
		received:   map[string]int{},
		auth:       map[string]Authorization{},
		changed:    make(chan struct{}),
		store:      newStore(),
	}
	e.reg.tokenB = randomToken()
	if err := e.listen(opts.Addr); err != nil {
		return nil, err
	}
	return e, nil
}

func (e *EMSP) listen(addr string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("emsp: listening on %s: %w", addr, err)
	}
	srv := &http.Server{
		Handler:           e,
		ReadHeaderTimeout: 10 * time.Second,
		ConnState: func(c net.Conn, s http.ConnState) {
			e.mu.Lock()
			defer e.mu.Unlock()
			switch s {
			case http.StateNew:
				e.conns[c] = struct{}{}
			case http.StateClosed, http.StateHijacked:
				delete(e.conns, c)
			}
		},
	}
	e.mu.Lock()
	e.ln, e.srv, e.addr = ln, srv, ln.Addr().String()
	e.mu.Unlock()
	go func() { _ = srv.Serve(ln) }()
	return nil
}

// Close stops the mock. Pending wait helpers return.
func (e *EMSP) Close() {
	e.mu.Lock()
	srv := e.srv
	e.closed = true
	e.srv = nil
	e.mu.Unlock()
	if srv != nil {
		_ = srv.Close()
	}
	e.notify()
}

// SetUnreachable takes the mock off the network (true): its listener closes
// and open connections are cut, so the CPO gets "connection refused". false
// listens again on the same address.
func (e *EMSP) SetUnreachable(off bool) error {
	e.mu.Lock()
	if off == e.unreachable || e.closed {
		e.mu.Unlock()
		return nil
	}
	e.unreachable = off
	srv, addr := e.srv, e.addr
	e.mu.Unlock()
	if off {
		// Close shuts the listener and every connection at once.
		return srv.Close()
	}
	return e.listen(addr)
}

// Addr is the address the mock listens on.
func (e *EMSP) Addr() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.addr
}

// BaseURL is the root under which the mock serves, e.g.
// "http://127.0.0.1:41234/ocpi/emsp".
func (e *EMSP) BaseURL() string { return "http://" + e.Addr() + "/ocpi/emsp" }

// VersionsURL is the mock's versions endpoint, the one handed to the CPO.
func (e *EMSP) VersionsURL() string { return e.BaseURL() + "/versions" }

// ModuleURL is the URL the mock lists for a module in its version details.
func (e *EMSP) ModuleURL(module string) string { return e.BaseURL() + "/" + Version + "/" + module }

// Party is the mock's country code and party id.
func (e *EMSP) Party() (countryCode, partyID string) { return e.opts.CountryCode, e.opts.PartyID }

// TokenB is the credentials token the CPO must use towards the mock.
func (e *EMSP) TokenB() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.reg.tokenB
}

// TokenC is the credentials token the CPO handed out, which the mock uses.
func (e *EMSP) TokenC() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.reg.tokenC
}

// CPOEndpoints are the endpoints the CPO listed in its version details at
// the last registration or update.
func (e *EMSP) CPOEndpoints() []Endpoint {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]Endpoint(nil), e.reg.cpoEndpoints...)
}

// CPORoles are the CredentialsRoles the CPO gave.
func (e *EMSP) CPORoles() []PartyRole {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]PartyRole(nil), e.reg.cpoRoles...)
}

// CPOEndpoint is the URL of one of the CPO's modules in a role.
func (e *EMSP) CPOEndpoint(module, role string) (string, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, ep := range e.reg.cpoEndpoints {
		if ep.Identifier == module && (role == "" || ep.Role == role) {
			return ep.URL, true
		}
	}
	return "", false
}

// cpoParty is the CPO's party to address: its first CPO role.
func (e *EMSP) cpoParty() (PartyRole, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, r := range e.reg.cpoRoles {
		if r.Role == "CPO" {
			return r, true
		}
	}
	return PartyRole{}, false
}

// isCPOParty reports whether cc/pid is one of the CPO's roles, without case
// (both are CiStrings).
func (e *EMSP) isCPOParty(cc, pid string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, r := range e.reg.cpoRoles {
		if strings.EqualFold(r.CountryCode, cc) && strings.EqualFold(r.PartyID, pid) {
			return true
		}
	}
	return false
}

// notify wakes the wait helpers.
func (e *EMSP) notify() {
	e.mu.Lock()
	close(e.changed)
	e.changed = make(chan struct{})
	e.mu.Unlock()
}

func (e *EMSP) waitChan() <-chan struct{} {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.changed
}

func (e *EMSP) logExchange(line string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.exchanges = append(e.exchanges, time.Now().UTC().Format("15:04:05.000")+" "+line)
}

// PulledPages is how many pages the mock has GET from module of the CPO
// (Pull and GetObject), so that a scenario can assert how many requests a
// crawl took.
func (e *EMSP) PulledPages(module string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.pulled[module]
}

// Received is how many requests the CPO sent to module with method ("" for
// any), counting those the mock refused. ModVersions counts versions and
// version details.
func (e *EMSP) Received(module, method string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	if method != "" {
		return e.received[module+" "+method]
	}
	n := 0
	for k, v := range e.received {
		if strings.HasPrefix(k, module+" ") {
			n += v
		}
	}
	return n
}

// Exchanges are one line per request the mock received or sent, oldest
// first.
func (e *EMSP) Exchanges() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.exchanges...)
}

func (e *EMSP) nextID(prefix string) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.seq++
	return prefix + strconv.Itoa(e.seq)
}

// randomToken is a credentials token: printable non-whitespace ASCII.
func randomToken() string {
	var b [24]byte
	_, _ = rand.Read(b[:])
	return "mock-" + base64.RawURLEncoding.EncodeToString(b[:])
}

func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// encodeToken is the Authorization header value for a credentials token:
// "After the literal 'Token', there SHALL be one space, followed by the
// 'encoded token' ... Base64 according to RFC 4648" (section 4, padded).
func encodeToken(token string) string {
	return "Token " + base64.StdEncoding.EncodeToString([]byte(token))
}

// decodeAuthorization reads a credentials token strictly, or says why the
// header is not one.
func decodeAuthorization(h string) (string, error) {
	if h == "" {
		return "", errors.New("the Authorization header is missing")
	}
	rest, ok := strings.CutPrefix(h, "Token ")
	if !ok {
		return "", errors.New(`the Authorization header must start with the literal "Token" and one space`)
	}
	if rest == "" || strings.HasPrefix(rest, " ") {
		return "", errors.New(`after "Token" there SHALL be one space, then the encoded token`)
	}
	tok, err := base64.StdEncoding.Strict().DecodeString(rest)
	if err != nil {
		return "", errors.New("the credentials token is not Base64 (RFC 4648 section 4) encoded")
	}
	return string(tok), nil
}

// envelope is the response format.
type envelope struct {
	Data          any    `json:"data,omitempty"`
	StatusCode    int    `json:"status_code"`
	StatusMessage string `json:"status_message,omitempty"`
	Timestamp     string `json:"timestamp"`
}

func formatDateTime(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05Z") }

// formatDateTimeMillis keeps milliseconds: DateTime allows fractional seconds.
func formatDateTimeMillis(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

// mustJSON marshals what the mock builds itself.
func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

// readBody reads at most 1 MiB.
func readBody(r io.Reader) ([]byte, error) {
	return io.ReadAll(io.LimitReader(r, 1<<20))
}
