package cdrs

import (
	"encoding/json"

	"github.com/wolffseb/cli-cpms/internal/config"
	"github.com/wolffseb/cli-cpms/internal/core"
	"github.com/wolffseb/cli-cpms/internal/ocpi"
)

// The OCPI CDR as it goes over the wire (mod_cdrs.asciidoc, "CDR Object"),
// with the Tariff it carries (mod_tariffs.asciidoc, "Tariff Object") and the
// Price of OCPI 2.3.0 (types.asciidoc, "Price class": before_taxes and a list
// of TaxAmount).
//
// Numbers are JSON numbers written from exact integers, never from a float:
// "Numbers in OCPI are formatted as JSON numbers. Unless mentioned otherwise,
// numbers use 4 decimals". A json.Number prints as the text it holds.
// Optional fields without a value are left out.

type cdr struct {
	CountryCode            string      `json:"country_code"`
	PartyID                string      `json:"party_id"`
	ID                     string      `json:"id"`
	StartDateTime          string      `json:"start_date_time"`
	EndDateTime            string      `json:"end_date_time"`
	SessionID              string      `json:"session_id"`
	CdrToken               cdrToken    `json:"cdr_token"`
	AuthMethod             string      `json:"auth_method"`
	AuthorizationReference string      `json:"authorization_reference,omitempty"`
	CdrLocation            cdrLocation `json:"cdr_location"`
	Currency               string      `json:"currency"`
	Tariffs                []tariff    `json:"tariffs"`
	ChargingPeriods        []period    `json:"charging_periods"`
	TotalCost              price       `json:"total_cost"`
	TotalFixedCost         *price      `json:"total_fixed_cost,omitempty"`
	TotalEnergy            json.Number `json:"total_energy"`
	TotalEnergyCost        *price      `json:"total_energy_cost,omitempty"`
	TotalTime              json.Number `json:"total_time"`
	TotalTimeCost          *price      `json:"total_time_cost,omitempty"`
	Credit                 bool        `json:"credit,omitempty"`
	CreditReferenceID      string      `json:"credit_reference_id,omitempty"`
	LastUpdated            string      `json:"last_updated"`
}

type cdrToken struct {
	CountryCode string `json:"country_code"`
	PartyID     string `json:"party_id"`
	UID         string `json:"uid"`
	Type        string `json:"type"`
	ContractID  string `json:"contract_id"`
}

type cdrLocation struct {
	ID                 string      `json:"id"`
	Name               string      `json:"name,omitempty"`
	Address            string      `json:"address"`
	City               string      `json:"city"`
	PostalCode         string      `json:"postal_code,omitempty"`
	Country            string      `json:"country"`
	Coordinates        geoLocation `json:"coordinates"`
	EVSEUID            string      `json:"evse_uid"`
	EVSEID             string      `json:"evse_id"`
	ConnectorID        string      `json:"connector_id"`
	ConnectorStandard  string      `json:"connector_standard"`
	ConnectorFormat    string      `json:"connector_format"`
	ConnectorPowerType string      `json:"connector_power_type"`
}

type geoLocation struct {
	Latitude  string `json:"latitude"`
	Longitude string `json:"longitude"`
}

type period struct {
	StartDateTime string      `json:"start_date_time"`
	Dimensions    []dimension `json:"dimensions"`
	TariffID      string      `json:"tariff_id"`
}

type dimension struct {
	Type   string      `json:"type"`
	Volume json.Number `json:"volume"`
}

type price struct {
	BeforeTaxes json.Number `json:"before_taxes"`
	Taxes       []tax       `json:"taxes"`
}

type tax struct {
	Name       string      `json:"name"`
	Percentage json.Number `json:"percentage,omitempty"`
	Amount     json.Number `json:"amount"`
}

type tariff struct {
	CountryCode string    `json:"country_code"`
	PartyID     string    `json:"party_id"`
	ID          string    `json:"id"`
	Currency    string    `json:"currency"`
	Elements    []element `json:"elements"`
	TaxIncluded string    `json:"tax_included"`
	LastUpdated string    `json:"last_updated"`
}

type element struct {
	PriceComponents []priceComponent `json:"price_components"`
}

type priceComponent struct {
	Type     string      `json:"type"`
	Price    json.Number `json:"price"`
	VAT      json.Number `json:"vat,omitempty"`
	StepSize int         `json:"step_size"`
}

// dec writes a count of ten-thousandths as a JSON number.
func dec(units int64) json.Number { return json.Number(config.FormatDecimal(units)) }

// kwh writes an energy in Wh as kWh: 7300 Wh are 7.3.
func kwh(wh int) json.Number { return dec(int64(wh) * 10) }

func priceOf(p core.Price) price {
	out := price{BeforeTaxes: dec(p.BeforeTaxes), Taxes: make([]tax, len(p.Taxes))}
	for i, t := range p.Taxes {
		out.Taxes[i] = tax{Name: t.Name, Percentage: dec(t.Percentage), Amount: dec(t.Amount)}
	}
	return out
}

func priceOfPtr(p *core.Price) *price {
	if p == nil {
		return nil
	}
	out := priceOf(*p)
	return &out
}

// tariffOf is the Tariff the CDR was billed with: one element without
// restrictions, with a price component for each price the tariff has, or, for
// a tariff that prices nothing, OCPI's Free of Charge tariff: "one Tariff
// Element with no restrictions containing one Price Component with type =
// FLAT and price = 0.00". Prices exclude VAT, which is stated per component
// and so tax_included is NO; a tariff with no VAT has none to add or include,
// which is N/A.
func tariffOf(c core.CDR) tariff {
	t := c.Tariff
	var comps []priceComponent
	vat := func() json.Number {
		if t.VAT == 0 {
			return ""
		}
		return dec(t.VAT)
	}
	if t.HasEnergy() {
		comps = append(comps, priceComponent{Type: "ENERGY", Price: dec(t.EnergyPrice), VAT: vat(), StepSize: t.EnergyStepSize})
	}
	if t.HasTime() {
		comps = append(comps, priceComponent{Type: "TIME", Price: dec(t.TimePrice), VAT: vat(), StepSize: t.TimeStepSize})
	}
	if t.HasFlat() {
		comps = append(comps, priceComponent{Type: "FLAT", Price: dec(t.FlatFee), VAT: vat(), StepSize: 1})
	}
	if len(comps) == 0 {
		comps = []priceComponent{{Type: "FLAT", Price: dec(0), StepSize: 1}}
	}
	included := "N/A"
	if t.VAT > 0 && !t.Free() {
		included = "NO"
	}
	return tariff{
		CountryCode: c.CountryCode, PartyID: c.PartyID, ID: t.ID, Currency: c.Currency,
		Elements:    []element{{PriceComponents: comps}},
		TaxIncluded: included,
		LastUpdated: ocpi.FormatDateTimeMillis(t.LastUpdated),
	}
}

// wire is the CDR to POST.
func wire(c core.CDR) cdr {
	l := c.Location
	out := cdr{
		CountryCode: c.CountryCode, PartyID: c.PartyID, ID: c.ID,
		StartDateTime: ocpi.FormatDateTimeMillis(c.StartedAt), EndDateTime: ocpi.FormatDateTimeMillis(c.EndedAt),
		SessionID: c.SessionID,
		CdrToken: cdrToken{
			CountryCode: c.Token.CountryCode, PartyID: c.Token.PartyID, UID: c.Token.UID,
			Type: c.Token.Type, ContractID: c.Token.ContractID,
		},
		AuthMethod: string(c.AuthMethod), AuthorizationReference: c.AuthorizationReference,
		CdrLocation: cdrLocation{
			ID: l.ID, Name: l.Name, Address: l.Address, City: l.City, PostalCode: l.PostalCode, Country: l.Country,
			Coordinates: geoLocation{Latitude: l.Latitude, Longitude: l.Longitude},
			EVSEUID:     l.EVSEUID, EVSEID: l.EVSEID, ConnectorID: l.ConnectorID,
			ConnectorStandard: l.ConnectorStandard, ConnectorFormat: l.ConnectorFormat, ConnectorPowerType: l.ConnectorPowerType,
		},
		Currency:  c.Currency,
		Tariffs:   []tariff{tariffOf(c)},
		TotalCost: priceOf(c.TotalCost), TotalFixedCost: priceOfPtr(c.TotalFixedCost),
		TotalEnergy: kwh(c.TotalEnergyWh), TotalEnergyCost: priceOfPtr(c.TotalEnergy),
		TotalTime: dec(c.TotalTimeE4), TotalTimeCost: priceOfPtr(c.TotalTime),
		Credit: c.Credit, CreditReferenceID: c.CreditReferenceID,
		LastUpdated: ocpi.FormatDateTimeMillis(c.LastUpdated),
	}
	for _, p := range c.Periods {
		dims := []dimension{{Type: "ENERGY", Volume: kwh(p.EnergyWh)}}
		if c.Tariff.HasTime() {
			dims = append(dims, dimension{Type: "TIME", Volume: dec(p.TimeE4)})
		}
		out.ChargingPeriods = append(out.ChargingPeriods, period{
			StartDateTime: ocpi.FormatDateTimeMillis(p.Start), Dimensions: dims, TariffID: c.Tariff.ID,
		})
	}
	return out
}
