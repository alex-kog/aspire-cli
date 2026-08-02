package main

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
)

// zeroDecimal lists currencies Aspire quotes without a minor unit. The API
// returns amounts "in the lowest denomination of the currency" — cents for SGD
// and USD, but whole Rupiah for IDR — so the exponent has to vary.
var zeroDecimal = map[string]bool{
	"BIF": true, "CLP": true, "DJF": true, "GNF": true, "IDR": true,
	"ISK": true, "JPY": true, "KMF": true, "KRW": true, "PYG": true,
	"RWF": true, "UGX": true, "VND": true, "VUV": true, "XAF": true,
	"XOF": true, "XPF": true,
}

func minorUnits(currency string) int {
	if zeroDecimal[strings.ToUpper(currency)] {
		return 0
	}
	return 2
}

// toMajor converts an integer minor-unit amount into its major-unit value.
func toMajor(minor int64, currency string) float64 {
	if minorUnits(currency) == 0 {
		return float64(minor)
	}
	return float64(minor) / 100
}

func numToInt64(n json.Number) int64 {
	if n == "" {
		return 0
	}
	if i, err := n.Int64(); err == nil {
		return i
	}
	if f, err := n.Float64(); err == nil {
		return int64(math.Round(f))
	}
	return 0
}

// formatMoney renders a minor-unit amount with thousands separators.
func formatMoney(minor int64, currency string) string {
	dec := minorUnits(currency)
	neg := minor < 0
	if neg {
		minor = -minor
	}

	whole := minor
	var frac int64
	if dec == 2 {
		whole, frac = minor/100, minor%100
	}

	s := addThousands(fmt.Sprintf("%d", whole))
	if dec == 2 {
		s = fmt.Sprintf("%s.%02d", s, frac)
	}
	if neg {
		s = "-" + s
	}
	return s
}

func addThousands(s string) string {
	n := len(s)
	if n <= 3 {
		return s
	}
	var b strings.Builder
	pre := n % 3
	if pre > 0 {
		b.WriteString(s[:pre])
	}
	for i := pre; i < n; i += 3 {
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		b.WriteString(s[i : i+3])
	}
	return b.String()
}

// ------------------------------------------------------- counterparty summary

type BucketKey struct {
	Year     string `json:"year"`
	Currency string `json:"currency"`
	Type     string `json:"type"`
}

type Bucket struct {
	BucketKey
	Count      int     `json:"count"`
	TotalMinor int64   `json:"total_minor"`
	Total      float64 `json:"total"`
	TotalHuman string  `json:"total_formatted"`
}

type CounterpartySummary struct {
	Query        string        `json:"query"`
	Matched      []string      `json:"matched_counterparties"`
	Suggestions  []string      `json:"suggestions,omitempty"`
	Note         string        `json:"note,omitempty"`
	From         string        `json:"from"`
	Count        int           `json:"transaction_count"`
	Buckets      []Bucket      `json:"buckets"`
	Transactions []Transaction `json:"transactions,omitempty"`
}

// summariseCounterparty filters transactions by counterparty name and
// aggregates them by year, currency and direction.
func summariseCounterparty(txns []Transaction, query, from string, includeDetail bool) CounterpartySummary {
	q := strings.ToLower(strings.TrimSpace(query))
	s := CounterpartySummary{Query: query, From: from}

	var matched []Transaction
	names := map[string]bool{}
	for _, t := range txns {
		if strings.Contains(strings.ToLower(t.CounterpartyName), q) {
			matched = append(matched, t)
			names[t.CounterpartyName] = true
		}
	}

	// No direct hit: offer near-misses so a typo doesn't look like "no data".
	if len(matched) == 0 {
		s.Suggestions = suggestNames(txns, q)
		if len(s.Suggestions) > 0 {
			s.Note = "no exact match; the closest counterparty names are listed in suggestions"
		} else {
			s.Note = "no counterparty matched, and no similar names were found in this date range"
		}
		return s
	}

	for n := range names {
		s.Matched = append(s.Matched, n)
	}
	sort.Strings(s.Matched)
	s.Count = len(matched)

	agg := map[BucketKey]*Bucket{}
	for _, t := range matched {
		year := "unknown"
		if len(t.Datetime) >= 4 {
			year = t.Datetime[:4]
		}
		k := BucketKey{Year: year, Currency: t.CurrencyCode, Type: t.Type}
		b, ok := agg[k]
		if !ok {
			b = &Bucket{BucketKey: k}
			agg[k] = b
		}
		b.Count++
		b.TotalMinor += numToInt64(t.Amount)
	}

	for _, b := range agg {
		b.Total = toMajor(b.TotalMinor, b.Currency)
		b.TotalHuman = formatMoney(b.TotalMinor, b.Currency)
		s.Buckets = append(s.Buckets, *b)
	}
	sort.Slice(s.Buckets, func(i, j int) bool {
		a, b := s.Buckets[i], s.Buckets[j]
		if a.Year != b.Year {
			return a.Year < b.Year
		}
		if a.Currency != b.Currency {
			return a.Currency < b.Currency
		}
		return a.Type < b.Type
	})

	sort.Slice(matched, func(i, j int) bool { return matched[i].Datetime < matched[j].Datetime })
	if includeDetail {
		s.Transactions = matched
	}
	return s
}

// suggestNames finds counterparties sharing a word or a long substring with the
// query — enough to catch a misremembered spelling.
func suggestNames(txns []Transaction, q string) []string {
	if q == "" {
		return nil
	}
	seen := map[string]bool{}
	var out []string

	for _, t := range txns {
		name := t.CounterpartyName
		if name == "" || seen[name] {
			continue
		}
		if namesSimilar(strings.ToLower(name), q) {
			seen[name] = true
			out = append(out, name)
		}
	}
	sort.Strings(out)
	if len(out) > 10 {
		out = out[:10]
	}
	return out
}

func namesSimilar(name, q string) bool {
	for _, word := range strings.Fields(q) {
		if len(word) >= 3 && strings.Contains(name, word) {
			return true
		}
	}
	// Edit distance catches transpositions and dropped letters that a prefix or
	// substring test misses — "umberella" vs "umbrella", say.
	for _, qw := range strings.Fields(q) {
		if len([]rune(qw)) < 4 {
			continue
		}
		for _, nw := range strings.Fields(name) {
			if len([]rune(nw)) < 4 {
				continue
			}
			if levenshtein(qw, nw) <= 2 {
				return true
			}
		}
	}
	return false
}

// levenshtein returns the edit distance between two strings, comparing runes so
// accented names behave sensibly.
func levenshtein(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	if len(ra) == 0 {
		return len(rb)
	}
	if len(rb) == 0 {
		return len(ra)
	}

	prev := make([]int, len(rb)+1)
	curr := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}

	for i := 1; i <= len(ra); i++ {
		curr[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			curr[j] = min(prev[j]+1, min(curr[j-1]+1, prev[j-1]+cost))
		}
		prev, curr = curr, prev
	}
	return prev[len(rb)]
}
