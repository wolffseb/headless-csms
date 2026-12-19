package core

import (
	"sort"

	"github.com/wolffseb/cli-cpms/internal/state"
)

func priceToState(p Price) state.Price {
	out := state.Price{BeforeTaxes: p.BeforeTaxes, Taxes: make([]state.Tax, len(p.Taxes))}
	for i, t := range p.Taxes {
		out.Taxes[i] = state.Tax{Name: t.Name, Percentage: t.Percentage, Amount: t.Amount}
	}
	return out
}

func priceFromState(p state.Price) Price {
	out := Price{BeforeTaxes: p.BeforeTaxes}
	for _, t := range p.Taxes {
		out.Taxes = append(out.Taxes, Tax{Name: t.Name, Percentage: t.Percentage, Amount: t.Amount})
	}
	return out
}

func priceToStatePtr(p *Price) *state.Price {
	if p == nil {
		return nil
	}
	out := priceToState(*p)
	return &out
}

func priceFromStatePtr(p *state.Price) *Price {
	if p == nil {
		return nil
	}
	out := priceFromState(*p)
	return &out
}

// persistableCDRsLocked converts the CDRs to the store's DTOs, oldest first.
func (s *Service) persistableCDRsLocked() []state.CDR {
	all := make([]*CDR, 0, len(s.cdrs))
	for _, c := range s.cdrs {
		all = append(all, c)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].seq < all[j].seq })

	out := make([]state.CDR, 0, len(all))
	for _, c := range all {
		l, t := c.Location, c.Tariff
		d := state.CDR{
			ID: c.ID, SessionID: c.SessionID, CountryCode: c.CountryCode, PartyID: c.PartyID,
			StartedAt: c.StartedAt, EndedAt: c.EndedAt,
			Token:      *cdrTokenToState(&c.Token),
			AuthMethod: string(c.AuthMethod), AuthorizationReference: c.AuthorizationReference,
			Location: state.CDRLocation{
				ID: l.ID, Name: l.Name, Address: l.Address, City: l.City, PostalCode: l.PostalCode, Country: l.Country,
				Latitude: l.Latitude, Longitude: l.Longitude, EVSEUID: l.EVSEUID, EVSEID: l.EVSEID,
				ConnectorID: l.ConnectorID, ConnectorStandard: l.ConnectorStandard,
				ConnectorFormat: l.ConnectorFormat, ConnectorPowerType: l.ConnectorPowerType,
			},
			Currency: c.Currency,
			Tariff: state.CDRTariff{
				ID: t.ID, EnergyPrice: t.EnergyPrice, TimePrice: t.TimePrice, FlatFee: t.FlatFee, VAT: t.VAT,
				EnergyStepSize: t.EnergyStepSize, TimeStepSize: t.TimeStepSize, LastUpdated: t.LastUpdated,
			},
			Periods:       make([]state.CDRPeriod, len(c.Periods)),
			TotalCost:     priceToState(c.TotalCost),
			TotalEnergyWh: c.TotalEnergyWh, TotalEnergy: priceToStatePtr(c.TotalEnergy),
			TotalTimeE4: c.TotalTimeE4, TotalTime: priceToStatePtr(c.TotalTime),
			TotalFixedCost: priceToStatePtr(c.TotalFixedCost),
			Credit:         c.Credit, CreditReferenceID: c.CreditReferenceID, LastUpdated: c.LastUpdated,
			Send: state.CDRSend{
				State: string(c.Send.State), Attempts: c.Send.Attempts, LastAttemptAt: c.Send.LastAttemptAt,
				LastError: c.Send.LastError, Unconfirmed: c.Send.Unconfirmed,
				AcceptedAt: c.Send.AcceptedAt, Location: c.Send.Location,
			},
		}
		for i, p := range c.Periods {
			d.Periods[i] = state.CDRPeriod{Start: p.Start, EnergyWh: p.EnergyWh, TimeE4: p.TimeE4}
		}
		out = append(out, d)
	}
	return out
}

// loadCDRsLocked restores the CDRs of an earlier run.
func (s *Service) loadCDRsLocked(st state.State) {
	for _, d := range st.CDRs {
		l, t := d.Location, d.Tariff
		c := &CDR{
			ID: d.ID, SessionID: d.SessionID, CountryCode: d.CountryCode, PartyID: d.PartyID,
			StartedAt: d.StartedAt, EndedAt: d.EndedAt,
			Token:      *cdrTokenFromState(&d.Token),
			AuthMethod: AuthMethod(d.AuthMethod), AuthorizationReference: d.AuthorizationReference,
			Location: CDRLocation{
				ID: l.ID, Name: l.Name, Address: l.Address, City: l.City, PostalCode: l.PostalCode, Country: l.Country,
				Latitude: l.Latitude, Longitude: l.Longitude, EVSEUID: l.EVSEUID, EVSEID: l.EVSEID,
				ConnectorID: l.ConnectorID, ConnectorStandard: l.ConnectorStandard,
				ConnectorFormat: l.ConnectorFormat, ConnectorPowerType: l.ConnectorPowerType,
			},
			Currency: d.Currency,
			Tariff: CDRTariff{
				ID: t.ID, EnergyPrice: t.EnergyPrice, TimePrice: t.TimePrice, FlatFee: t.FlatFee, VAT: t.VAT,
				EnergyStepSize: t.EnergyStepSize, TimeStepSize: t.TimeStepSize, LastUpdated: t.LastUpdated,
			},
			TotalCost:     priceFromState(d.TotalCost),
			TotalEnergyWh: d.TotalEnergyWh, TotalEnergy: priceFromStatePtr(d.TotalEnergy),
			TotalTimeE4: d.TotalTimeE4, TotalTime: priceFromStatePtr(d.TotalTime),
			TotalFixedCost: priceFromStatePtr(d.TotalFixedCost),
			Credit:         d.Credit, CreditReferenceID: d.CreditReferenceID, LastUpdated: d.LastUpdated,
			Send: CDRSend{
				State: CDRSendState(d.Send.State), Attempts: d.Send.Attempts, LastAttemptAt: d.Send.LastAttemptAt,
				LastError: d.Send.LastError, Unconfirmed: d.Send.Unconfirmed,
				AcceptedAt: d.Send.AcceptedAt, Location: d.Send.Location,
			},
		}
		for _, p := range d.Periods {
			c.Periods = append(c.Periods, CDRPeriod{Start: p.Start, EnergyWh: p.EnergyWh, TimeE4: p.TimeE4})
		}
		s.cdrSeq++
		c.seq = s.cdrSeq
		s.cdrs[c.ID] = c
	}
}
