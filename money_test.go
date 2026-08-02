package main

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
)

func TestFormatMoney(t *testing.T) {
	cases := []struct {
		minor    int64
		currency string
		want     string
	}{
		{123456, "USD", "1,234.56"},
		{7654321, "SGD", "76,543.21"},
		{-6000_00, "USD", "-6,000.00"},
		{0, "USD", "0.00"},
		{5, "USD", "0.05"},
		{999, "USD", "9.99"},
		{100000000, "USD", "1,000,000.00"},
		// IDR and JPY have no minor unit per Aspire's docs.
		{150000, "IDR", "150,000"},
		{1234, "JPY", "1,234"},
	}
	for _, c := range cases {
		if got := formatMoney(c.minor, c.currency); got != c.want {
			t.Errorf("formatMoney(%d, %s) = %q, want %q", c.minor, c.currency, got, c.want)
		}
	}
}

func TestToMajor(t *testing.T) {
	if got := toMajor(123456, "USD"); got != 1234.56 {
		t.Errorf("USD major = %v", got)
	}
	if got := toMajor(150000, "IDR"); got != 150000 {
		t.Errorf("IDR major = %v", got)
	}
}

func TestTruncateIsRuneSafe(t *testing.T) {
	// Byte slicing would split the Á and emit a replacement character.
	got := truncate("CAFÉ MÜNCHEN GMBH & CO", 10)
	if !strings.HasSuffix(got, "…") {
		t.Fatalf("expected ellipsis, got %q", got)
	}
	for _, r := range got {
		if r == '�' {
			t.Fatalf("truncate produced invalid UTF-8: %q", got)
		}
	}
	if n := len([]rune(got)); n != 10 {
		t.Errorf("truncate returned %d runes, want 10 (%q)", n, got)
	}
	if got := truncate("short", 40); got != "short" {
		t.Errorf("unexpected truncation: %q", got)
	}
}

func TestParseSince(t *testing.T) {
	if _, err := parseSince("2025-01-01"); err != nil {
		t.Errorf("ISO date: %v", err)
	}
	if _, err := parseSince("2025-01-01T00:00:00Z"); err != nil {
		t.Errorf("RFC3339: %v", err)
	}
	for _, s := range []string{"30d", "6m", "2y"} {
		if _, err := parseSince(s); err != nil {
			t.Errorf("relative %s: %v", s, err)
		}
	}
	if _, err := parseSince("last tuesday"); err == nil {
		t.Error("expected an error for unparseable input")
	}
	got, err := parseSince("2025-03-04")
	if err != nil || got != "2025-03-04T00:00:00Z" {
		t.Errorf("got %q, %v", got, err)
	}
}

func txn(date, name, cur, typ string, amount int64) Transaction {
	return Transaction{
		Datetime:         date,
		CounterpartyName: name,
		CurrencyCode:     cur,
		Type:             typ,
		Amount:           json.Number(strconv.FormatInt(amount, 10)),
	}
}

func TestSummariseCounterparty(t *testing.T) {
	txns := []Transaction{
		txn("2025-07-29T00:00:00Z", "Acme Consulting Ltd", "USD", "debit", -100000),
		txn("2025-08-31T00:00:00Z", "Acme Consulting Ltd", "USD", "debit", -250050),
		txn("2026-02-24T00:00:00Z", "Acme Consulting Ltd", "USD", "debit", -700000),
		txn("2025-07-01T00:00:00Z", "Globex Pte Ltd", "SGD", "debit", -500000),
		txn("2026-01-05T00:00:00Z", "SOME SHOP", "USD", "credit", 1234),
	}

	s := summariseCounterparty(txns, "acme", "2025-01-01T00:00:00Z", true)
	if s.Count != 3 {
		t.Fatalf("matched %d transactions, want 3", s.Count)
	}
	if len(s.Matched) != 1 || s.Matched[0] != "Acme Consulting Ltd" {
		t.Errorf("matched names = %v", s.Matched)
	}
	if len(s.Buckets) != 2 {
		t.Fatalf("got %d buckets, want 2 (one per year)", len(s.Buckets))
	}
	if s.Buckets[0].Year != "2025" || s.Buckets[0].TotalMinor != -350050 {
		t.Errorf("2025 bucket = %+v", s.Buckets[0])
	}
	if s.Buckets[1].Year != "2026" || s.Buckets[1].TotalHuman != "-7,000.00" {
		t.Errorf("2026 bucket = %+v", s.Buckets[1])
	}
	// Detail should be chronological.
	if s.Transactions[0].Datetime > s.Transactions[1].Datetime {
		t.Error("detail rows are not sorted by date")
	}
}

func TestSummariseCounterpartySuggestsOnTypo(t *testing.T) {
	txns := []Transaction{
		txn("2025-07-29T00:00:00Z", "Umbrella Corporation", "USD", "debit", -100000),
		txn("2025-07-29T00:00:00Z", "Initech Software", "USD", "debit", -2693),
	}
	// "Umberella" is a plausible misspelling: one inserted letter.
	s := summariseCounterparty(txns, "umberella", "2025-01-01T00:00:00Z", false)
	if s.Count != 0 {
		t.Fatalf("expected no exact match, got %d", s.Count)
	}
	found := false
	for _, n := range s.Suggestions {
		if n == "Umbrella Corporation" {
			found = true
		}
	}
	if !found {
		t.Errorf("expected 'Umbrella Corporation' among suggestions, got %v", s.Suggestions)
	}
}

func TestLevenshtein(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"umberella", "umbrella", 1},
		{"umbrella", "umbrella", 0},
		{"kitten", "sitting", 3},
		{"", "abc", 3},
		{"MÜNCHEN", "MUNCHEN", 1},
	}
	for _, c := range cases {
		if got := levenshtein(c.a, c.b); got != c.want {
			t.Errorf("levenshtein(%q,%q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

func TestNumToInt64HandlesFloats(t *testing.T) {
	if got := numToInt64(json.Number("123456")); got != 123456 {
		t.Errorf("int parse = %d", got)
	}
	if got := numToInt64(json.Number("123456.0")); got != 123456 {
		t.Errorf("float parse = %d", got)
	}
	if got := numToInt64(json.Number("")); got != 0 {
		t.Errorf("empty = %d", got)
	}
}
