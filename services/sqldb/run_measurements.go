package main

import (
	"database/sql"
	"errors"
	"math/big"
	"net/http"
	"regexp"
	"strings"
)

var measurementTraceID = regexp.MustCompile(`^[0-9a-f]{32}$`)

type runMeasurementAggregate struct {
	TraceID          string             `json:"trace_id"`
	Values           map[string]float64 `json:"values"`
	Costs            map[string]runCost `json:"costs"`
	Missing          []string           `json:"missing"`
	MeasurementCount int64              `json:"measurement_count"`
}

type runCost struct {
	AmountNumerator   string `json:"amount_numerator,omitempty"`
	AmountDenominator string `json:"amount_denominator,omitempty"`
	Amount            string `json:"amount,omitempty"`
	Missing           bool   `json:"missing"`
}

func (s *service) getRunMeasurements(w http.ResponseWriter, r *http.Request) {
	traceID := r.PathValue("trace_id")
	if !measurementTraceID.MatchString(traceID) {
		s.fail(w, http.StatusBadRequest, errors.New("trace id must be 32 lowercase hex characters"))
		return
	}
	const totals = `
		SELECT COUNT(*), SUM(input_tokens), SUM(output_tokens), SUM(cached_input_tokens),
		       SUM(uncached_input_tokens), SUM(reasoning_tokens), SUM(duration_ms)
		FROM measurements
		WHERE trace_id = ? AND status IN ('reported', 'derived', 'estimated')`
	var count int64
	var input, output, cached, uncached, reasoning, duration sql.NullFloat64
	if err := s.db.QueryRowContext(r.Context(), totals, traceID).Scan(
		&count, &input, &output, &cached, &uncached, &reasoning, &duration,
	); err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	aggregate := runMeasurementAggregate{
		TraceID: traceID, MeasurementCount: count, Values: map[string]float64{}, Costs: map[string]runCost{}, Missing: []string{},
	}
	for _, metric := range []struct {
		name  string
		value sql.NullFloat64
	}{
		{"input_tokens", input},
		{"output_tokens", output},
		{"cached_input_tokens", cached},
		{"uncached_input_tokens", uncached},
		{"reasoning_tokens", reasoning},
		{"duration_ms", duration},
	} {
		name, value := metric.name, metric.value
		if value.Valid {
			aggregate.Values[name] = value.Float64
		} else {
			aggregate.Missing = append(aggregate.Missing, name)
		}
	}
	const judges = `
		SELECT metric_name, SUM(number_value)
		FROM measurements
		WHERE trace_id = ? AND kind = 'judge' AND metric_name <> '' AND number_value IS NOT NULL
		  AND status IN ('reported', 'derived', 'estimated')
		GROUP BY metric_name ORDER BY metric_name`
	rows, err := s.db.QueryContext(r.Context(), judges, traceID)
	if err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	defer closeLogged(s.log, "closing run measurement rows", rows)
	for rows.Next() {
		var name string
		var value float64
		if err = rows.Scan(&name, &value); err != nil {
			s.fail(w, http.StatusInternalServerError, err)
			return
		}
		aggregate.Values["judge."+name] = value
	}
	if err = rows.Err(); err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	const costs = `
		SELECT COALESCE(c.currency,''), COALESCE(c.amount_numerator,''), COALESCE(c.amount_denominator,''), COALESCE(c.status,'')
		FROM measurements m LEFT JOIN costs c ON c.usage_id=m.id
		WHERE m.trace_id=? AND m.kind='usage' AND m.status IN ('reported','derived','estimated')
		ORDER BY COALESCE(c.currency,''),m.id`
	costRows, err := s.db.QueryContext(r.Context(), costs, traceID)
	if err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	defer closeLogged(s.log, "closing run cost rows", costRows)
	totalsByCurrency := map[string]*big.Rat{}
	missingByCurrency := map[string]bool{}
	for costRows.Next() {
		var currency, numerator, denominator, status string
		if err = costRows.Scan(&currency, &numerator, &denominator, &status); err != nil {
			s.fail(w, http.StatusInternalServerError, err)
			return
		}
		if _, ok := totalsByCurrency[currency]; !ok {
			totalsByCurrency[currency] = new(big.Rat)
		}
		if status != "available" || denominator == "" || denominator == "0" {
			missingByCurrency[currency] = true
			continue
		}
		num, numOK := new(big.Int).SetString(numerator, 10)
		den, denOK := new(big.Int).SetString(denominator, 10)
		if !numOK || !denOK || den.Sign() == 0 {
			missingByCurrency[currency] = true
			continue
		}
		totalsByCurrency[currency].Add(totalsByCurrency[currency], new(big.Rat).SetFrac(num, den))
	}
	if err = costRows.Err(); err != nil {
		s.fail(w, http.StatusInternalServerError, err)
		return
	}
	for currency, total := range totalsByCurrency {
		name := currency
		if name == "" {
			name = "unknown"
		}
		cost := runCost{Missing: missingByCurrency[currency]}
		if !cost.Missing {
			cost.AmountNumerator = total.Num().String()
			cost.AmountDenominator = total.Denom().String()
			cost.Amount = strings.TrimRight(strings.TrimRight(total.FloatString(18), "0"), ".")
		}
		aggregate.Costs[name] = cost
	}
	writeJSON(w, http.StatusOK, aggregate)
}
