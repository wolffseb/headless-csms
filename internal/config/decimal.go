package config

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// DecimalPlaces is how many decimals a Decimal keeps. It is OCPI's own
// precision: "numbers use 4 decimals" (types.asciidoc, "number type").
const DecimalPlaces = 4

// decimalScale is 10^DecimalPlaces.
const decimalScale = 10_000

// maxDecimalUnits bounds a Decimal so that arithmetic on it cannot overflow
// an int64: 10^9 of the unit, far above any price or percentage.
const maxDecimalUnits = 1_000_000_000 * decimalScale

var decimalRe = regexp.MustCompile(`^-?[0-9]+(\.[0-9]{1,4})?$`)

// Decimal is a decimal number written in YAML, such as a price, kept exact:
// as text, and as an integer count of ten-thousandths. A float would turn
// 0.35 into 0.34999999999999997, and money must not.
//
// Like Duration it keeps the raw text and parses at validation, so an error
// names the field and not the line.
type Decimal struct {
	raw   string
	units int64
}

// NewDecimal returns a Decimal of units ten-thousandths, for tests and
// defaults: NewDecimal(3500) is 0.35.
func NewDecimal(units int64) Decimal {
	d := Decimal{units: units}
	d.raw = FormatDecimal(units)
	return d
}

// Units is the value in ten-thousandths. It is only meaningful after the
// config has passed validation.
func (d Decimal) Units() int64 { return d.units }

// String is the value as the operator wrote it.
func (d Decimal) String() string { return d.raw }

func (d Decimal) unset() bool { return d.raw == "" }

// UnmarshalYAML captures the scalar as written.
func (d *Decimal) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode {
		d.raw = node.Value
	}
	return nil
}

// MarshalYAML writes the value back as it was given.
func (d Decimal) MarshalYAML() (any, error) { return d.raw, nil }

// parse resolves the raw text. An unset value is zero.
func (d *Decimal) parse() error {
	if d.raw == "" {
		d.units = 0
		return nil
	}
	if !decimalRe.MatchString(d.raw) {
		return fmt.Errorf("%q is not a decimal number with at most %d decimals, such as 0.35", d.raw, DecimalPlaces)
	}
	whole, frac, _ := strings.Cut(strings.TrimPrefix(d.raw, "-"), ".")
	frac += strings.Repeat("0", DecimalPlaces-len(frac))
	w, err := strconv.ParseInt(whole, 10, 64)
	if err != nil || w > maxDecimalUnits/decimalScale {
		return fmt.Errorf("%q is too large", d.raw)
	}
	f, _ := strconv.ParseInt(frac, 10, 64)
	d.units = w*decimalScale + f
	if strings.HasPrefix(d.raw, "-") {
		d.units = -d.units
	}
	return nil
}

// FormatDecimal renders a count of ten-thousandths as the shortest decimal
// text: 3500 is "0.35", 20000 is "2", -5 is "-0.0005".
func FormatDecimal(units int64) string {
	sign := ""
	if units < 0 {
		sign, units = "-", -units
	}
	s := fmt.Sprintf("%s%d", sign, units/decimalScale)
	if frac := units % decimalScale; frac != 0 {
		s += strings.TrimRight(fmt.Sprintf(".%04d", frac), "0")
	}
	return s
}
