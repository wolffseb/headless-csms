package ocpischema

import (
	"encoding/json"
	"fmt"
	"math/big"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Spec references used by more than one rule.
const (
	refCiString       = "types.asciidoc § CiString type"
	refString         = "types.asciidoc § string type"
	refDateTime       = "types.asciidoc § DateTime type"
	refNumber         = "types.asciidoc § number type"
	refURL            = "types.asciidoc § URL type"
	refPrice          = "types.asciidoc § Price class"
	refTaxAmount      = "types.asciidoc § TaxAmount class"
	refDisplayText    = "types.asciidoc § DisplayText class"
	refRole           = "types.asciidoc § Role enum"
	refResponseFormat = "transport_and_format.asciidoc § Response format"
	refStatusCodes    = "status_codes.asciidoc § Status codes"
	refEnum           = "types.asciidoc § enum"
	refOpenEnum       = "types.asciidoc § OpenEnum type"
)

// CiString is CiString(n): "Case Insensitive String. Only printable ASCII
// allowed." n is the most characters; 0 means no limit.
func CiString(n int) Type { return ciString{n} }

type ciString struct{ n int }

func (t ciString) check(c *Checker, path string, v any) {
	s, ok := v.(string)
	if !ok {
		c.Fail(path, "expected a CiString (JSON string)", refCiString, v)
		return
	}
	for _, r := range s {
		if r < 0x20 || r > 0x7e {
			c.Fail(path, fmt.Sprintf("CiString allows printable ASCII only, found %U", r), refCiString, v)
			break
		}
	}
	if t.n > 0 && utf8.RuneCountInString(s) > t.n {
		c.Fail(path, fmt.Sprintf("CiString(%d) is at most %d characters, got %d", t.n, t.n, utf8.RuneCountInString(s)), refCiString, v)
	}
}

// String is string(n): "Case Sensitive String. Only printable UTF-8
// allowed. (Non-printable characters like: Carriage returns, Tabs, Line
// breaks, etc are not allowed)". n counts characters; 0 means no limit.
func String(n int) Type { return str{n} }

type str struct{ n int }

func (t str) check(c *Checker, path string, v any) {
	s, ok := v.(string)
	if !ok {
		c.Fail(path, "expected a string (JSON string)", refString, v)
		return
	}
	if !utf8.ValidString(s) {
		c.Fail(path, "string must be valid UTF-8", refString, v)
		return
	}
	for _, r := range s {
		if !unicode.IsPrint(r) {
			c.Fail(path, fmt.Sprintf("string allows printable characters only, found %U", r), refString, v)
			break
		}
	}
	if t.n > 0 && utf8.RuneCountInString(s) > t.n {
		c.Fail(path, fmt.Sprintf("string(%d) is at most %d characters, got %d", t.n, t.n, utf8.RuneCountInString(s)), refString, v)
	}
}

// dateTimeRe is the only shape types.asciidoc § DateTime type allows: "All
// timestamps are formatted as string(25) following RFC 3339 ... All timestamps
// SHALL be in UTC. The absence of the timezone designator implies a UTC
// timestamp. Fractional seconds MAY be used. ... other formats/patterns are
// not allowed", and "+00:00 is not the same as UTC".
var dateTimeRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?Z?$`)

// DateTime is the OCPI DateTime.
func DateTime() Type { return dateTime{} }

type dateTime struct{}

func (dateTime) check(c *Checker, path string, v any) {
	s, ok := v.(string)
	if !ok {
		c.Fail(path, "expected a DateTime (JSON string)", refDateTime, v)
		return
	}
	if _, err := ParseDateTime(s); err != nil {
		c.Fail(path, err.Error(), refDateTime, v)
	}
}

// ParseDateTime parses an OCPI DateTime strictly, or says why it is not one.
func ParseDateTime(s string) (time.Time, error) {
	if len(s) > 25 {
		return time.Time{}, fmt.Errorf("DateTime is string(25), got %d characters", len(s))
	}
	if !dateTimeRe.MatchString(s) {
		return time.Time{}, fmt.Errorf("DateTime must be RFC 3339 in UTC as YYYY-MM-DDThh:mm:ss[.f][Z], no offset")
	}
	t, err := time.ParseInLocation("2006-01-02T15:04:05.999999999", strings.TrimSuffix(s, "Z"), time.UTC)
	if err != nil {
		return time.Time{}, fmt.Errorf("DateTime is not a valid date and time: %v", err)
	}
	return t, nil
}

// URL is the OCPI URL: "An URL a string(255) type following the w3.org
// spec." The credentials module adds that URLs "should be absolute URLs in
// any working implementation of OCPI", so a relative one is a problem too.
func URL() Type { return urlType{} }

type urlType struct{}

func (urlType) check(c *Checker, path string, v any) {
	s, ok := v.(string)
	if !ok {
		c.Fail(path, "expected a URL (JSON string)", refURL, v)
		return
	}
	str{255}.check(c, path, v)
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		c.Fail(path, "URL must be an absolute http(s) URL", refURL, v)
	}
}

// Int is the spec's int: a JSON number without a fraction or exponent.
func Int() Type { return intType{} }

type intType struct{}

func (intType) check(c *Checker, path string, v any) {
	n, ok := v.(json.Number)
	if !ok {
		c.Fail(path, "expected an int (JSON number)", refNumber, v)
		return
	}
	if strings.ContainsAny(n.String(), ".eE") {
		c.Fail(path, "expected an int, got a number with a fraction or exponent", refNumber, v)
		return
	}
	if _, err := n.Int64(); err != nil {
		c.Fail(path, "int out of range", refNumber, v)
	}
}

// Number is the spec's number: "Numbers in OCPI are formatted as JSON
// numbers. Unless mentioned otherwise, numbers use 4 decimals". Read
// strictly, a number has at most four decimal places.
func Number() Type { return number{} }

type number struct{}

func (number) check(c *Checker, path string, v any) {
	n, ok := v.(json.Number)
	if !ok {
		c.Fail(path, "expected a number (JSON number)", refNumber, v)
		return
	}
	r, ok := new(big.Rat).SetString(n.String())
	if !ok {
		c.Fail(path, "not a number", refNumber, v)
		return
	}
	scaled := new(big.Rat).Mul(r, big.NewRat(10000, 1))
	if !scaled.IsInt() {
		c.Fail(path, "numbers use at most 4 decimals", refNumber, v)
	}
}

// Bool is a JSON boolean.
func Bool() Type { return boolType{} }

type boolType struct{}

func (boolType) check(c *Checker, path string, v any) {
	if _, ok := v.(bool); !ok {
		c.Fail(path, "expected a boolean", "types.asciidoc § Types", v)
	}
}

// Enum is a closed enum: "a finite number of strings" "completely known at
// the time of writing of the specification".
func Enum(name, ref string, values ...string) Type {
	set := make(map[string]bool, len(values))
	for _, v := range values {
		set[v] = true
	}
	return enum{name: name, ref: ref, values: set, list: values}
}

type enum struct {
	name, ref string
	values    map[string]bool
	list      []string
}

func (e enum) check(c *Checker, path string, v any) {
	s, ok := v.(string)
	if !ok {
		c.Fail(path, "expected a "+e.name+" (JSON string)", refEnum, v)
		return
	}
	if !e.values[s] {
		// Enum values are case sensitive: "All strings in messages and
		// enumerations are case sensitive".
		c.Fail(path, fmt.Sprintf("%s must be one of %s", e.name, strings.Join(e.list, ", ")), e.ref, v)
	}
}

// OpenEnum is an OpenEnum: known values, but "room for them to use other
// values". Any string passes; an unknown value is a Note.
func OpenEnum(name, ref string, values ...string) Type {
	set := make(map[string]bool, len(values))
	for _, v := range values {
		set[v] = true
	}
	return openEnum{name: name, ref: ref, values: set}
}

type openEnum struct {
	name, ref string
	values    map[string]bool
}

func (e openEnum) check(c *Checker, path string, v any) {
	s, ok := v.(string)
	if !ok {
		c.Fail(path, "expected a "+e.name+" (JSON string)", refOpenEnum, v)
		return
	}
	if !e.values[s] {
		c.Notef(path, "%s value %q is not one OCPI 2.3.0 lists (allowed for an OpenEnum)", e.name, s)
	}
}

// Obj nests an Object.
func Obj(o *Object) Type { return objType{o} }

type objType struct{ o *Object }

func (t objType) check(c *Checker, path string, v any) { t.o.check(c, path, v) }

// Pattern is base with its value also matching re, as the spec gives a regex
// or a fixed format (ISO codes, coordinates, times of day).
func Pattern(base Type, re, rule, ref string) Type {
	return pattern{base: base, re: regexp.MustCompile(re), rule: rule, ref: ref}
}

type pattern struct {
	base      Type
	re        *regexp.Regexp
	rule, ref string
}

func (p pattern) check(c *Checker, path string, v any) {
	before := len(c.res.Problems)
	p.base.check(c, path, v)
	if len(c.res.Problems) > before {
		return
	}
	if s, _ := v.(string); !p.re.MatchString(s) {
		c.Fail(path, p.rule, p.ref, v)
	}
}

// Range is a number between min and max inclusive.
func Range(base Type, min, max float64, ref string) Type {
	return rangeType{base: base, min: min, max: max, ref: ref}
}

type rangeType struct {
	base     Type
	min, max float64
	ref      string
}

func (r rangeType) check(c *Checker, path string, v any) {
	before := len(c.res.Problems)
	r.base.check(c, path, v)
	if len(c.res.Problems) > before {
		return
	}
	if f, ok := NumberValue(v); ok && (f < r.min || f > r.max) {
		c.Fail(path, fmt.Sprintf("must be between %g and %g", r.min, r.max), r.ref, v)
	}
}

// NumberValue reads a json.Number (as Decode produces) as a float64.
func NumberValue(v any) (float64, bool) {
	n, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	f, err := n.Float64()
	return f, err == nil
}

// StringValue reads a string field of a decoded object.
func StringValue(m map[string]any, key string) (string, bool) {
	s, ok := m[key].(string)
	return s, ok
}
