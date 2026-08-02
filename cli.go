package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
)

type globals struct {
	env      string
	asJSON   bool
	maxPages int
}

func registerGlobals(fs *flag.FlagSet, g *globals) {
	fs.StringVar(&g.env, "env", "", "environment: prod or sandbox (default prod, or $ASPIRE_ENV)")
	fs.BoolVar(&g.asJSON, "json", false, "emit raw JSON instead of a table")
	fs.IntVar(&g.maxPages, "max-pages", 100, "maximum pages to fetch when paginating")
}

// parseArgs parses flags that appear anywhere in the argument list, not just
// before the first positional. Go's flag package stops at the first non-flag
// token, which would turn `counterparty acme --since 18m` into the three-word
// query "acme --since 18m".
func parseArgs(fs *flag.FlagSet, args []string) []string {
	var positional []string
	for {
		if err := fs.Parse(args); err != nil {
			return positional
		}
		if fs.NArg() == 0 {
			return positional
		}
		positional = append(positional, fs.Arg(0))
		args = fs.Args()[1:]
	}
}

func newTabWriter() *tabwriter.Writer {
	return tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
}

func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// printRaw pretty-prints an already-encoded JSON payload.
func printRaw(v json.RawMessage) error {
	var out any
	if err := json.Unmarshal(v, &out); err != nil {
		fmt.Println(string(v))
		return nil
	}
	return printJSON(out)
}

// parseSince accepts an ISO date, a full RFC3339 timestamp, or a relative
// shorthand such as 30d, 6m, 2y.
func parseSince(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Now().AddDate(0, 0, -30).UTC().Format("2006-01-02T15:04:05Z"), nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC().Format("2006-01-02T15:04:05Z"), nil
	}
	if t, err := time.Parse("2006-01-02", s); err == nil {
		return t.UTC().Format("2006-01-02T15:04:05Z"), nil
	}

	if n, err := strconv.Atoi(s[:len(s)-1]); err == nil && len(s) > 1 {
		now := time.Now().UTC()
		switch s[len(s)-1] {
		case 'd':
			return now.AddDate(0, 0, -n).Format("2006-01-02T15:04:05Z"), nil
		case 'm':
			return now.AddDate(0, -n, 0).Format("2006-01-02T15:04:05Z"), nil
		case 'y':
			return now.AddDate(-n, 0, 0).Format("2006-01-02T15:04:05Z"), nil
		}
	}
	return "", fmt.Errorf("cannot parse date %q (want YYYY-MM-DD, RFC3339, or 30d/6m/2y)", s)
}

func clientFor(g *globals) (*Client, error) {
	cfg, err := loadConfig(g.env)
	if err != nil {
		return nil, err
	}
	return NewClient(cfg), nil
}

// ------------------------------------------------------------------- commands

func cmdAccounts(ctx context.Context, args []string) error {
	var g globals
	fs := flag.NewFlagSet("accounts", flag.ExitOnError)
	registerGlobals(fs, &g)
	details := fs.Bool("details", false, "show funding rails (bank name, account number, SWIFT)")
	parseArgs(fs, args)

	c, err := clientFor(&g)
	if err != nil {
		return err
	}
	accounts, err := c.Accounts(ctx)
	if err != nil {
		return err
	}
	if g.asJSON {
		return printJSON(accounts)
	}

	w := newTabWriter()
	fmt.Fprintln(w, "ACCOUNT ID\tCURRENCY\tBALANCE\tTYPE\tSTATUS")
	for _, a := range accounts {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", a.ID, a.CurrencyCode,
			formatMoney(numToInt64(a.AvailableBalance), a.CurrencyCode),
			a.AccountType, a.AccountStatus)
	}
	w.Flush()

	if *details {
		for _, a := range accounts {
			rails := append(append([]BankDetail{}, a.DebitDetails...), a.AdvanceDetails...)
			if len(rails) == 0 {
				continue
			}
			fmt.Printf("\n%s (%s)\n", a.ID, a.CurrencyCode)
			dw := newTabWriter()
			fmt.Fprintln(dw, "  FUNDING\tACCOUNT NUMBER\tSWIFT\tBANK\tCOUNTRY")
			for _, d := range rails {
				fmt.Fprintf(dw, "  %s\t%s\t%s\t%s\t%s\n",
					d.FundingType, d.AccountNumber, d.BankSwift, d.BankName, d.BankCountry)
			}
			dw.Flush()
		}
	}
	return nil
}

func cmdBalance(ctx context.Context, args []string) error {
	var g globals
	fs := flag.NewFlagSet("balance", flag.ExitOnError)
	registerGlobals(fs, &g)
	pos := parseArgs(fs, args)

	c, err := clientFor(&g)
	if err != nil {
		return err
	}

	// With no account id, /accounts already carries balances — one call, not N+1.
	if len(pos) == 0 {
		accounts, err := c.Accounts(ctx)
		if err != nil {
			return err
		}
		if g.asJSON {
			return printJSON(accounts)
		}
		w := newTabWriter()
		fmt.Fprintln(w, "CURRENCY\tAVAILABLE\tACCOUNT ID")
		for _, a := range accounts {
			fmt.Fprintf(w, "%s\t%s\t%s\n", a.CurrencyCode,
				formatMoney(numToInt64(a.AvailableBalance), a.CurrencyCode), a.ID)
		}
		return w.Flush()
	}

	b, err := c.Balance(ctx, pos[0])
	if err != nil {
		return err
	}
	if g.asJSON {
		return printJSON(b)
	}
	fmt.Printf("%s  %s\n  account   %s\n  holder    %s\n  type      %s\n",
		b.CurrencyCode, formatMoney(numToInt64(b.AvailableBalance), b.CurrencyCode),
		b.AccountID, b.AccountName, b.AccountType)
	return nil
}

func cmdTransactions(ctx context.Context, args []string) error {
	var g globals
	fs := flag.NewFlagSet("transactions", flag.ExitOnError)
	registerGlobals(fs, &g)
	since := fs.String("since", "30d", "start date: YYYY-MM-DD, RFC3339, or 30d/6m/2y (required by the API)")
	until := fs.String("until", "", "end date (optional)")
	account := fs.String("account", "", "filter by account id")
	currency := fs.String("currency", "", "filter by 3-letter currency code")
	txType := fs.String("type", "", "filter by type: debit or credit")
	channel := fs.String("channel", "", "filter by channel: banktransfer or card")
	card := fs.String("card", "", "filter by card id")
	fx := fs.String("fx", "", "filter FX transfers: TRUE or FALSE")
	limit := fs.Int("limit", 0, "show only the newest N rows (0 = all)")
	parseArgs(fs, args)

	start, err := parseSince(*since)
	if err != nil {
		return err
	}
	end := ""
	if *until != "" {
		if end, err = parseSince(*until); err != nil {
			return err
		}
	}

	c, err := clientFor(&g)
	if err != nil {
		return err
	}
	txns, err := c.Transactions(ctx, TxQuery{
		StartDate: start, EndDate: end, AccountID: *account,
		CurrencyCode: *currency, Type: *txType, Channel: *channel,
		CardID: *card, IsFXTransfer: *fx, MaxPages: g.maxPages,
	})
	if err != nil {
		return err
	}

	sort.Slice(txns, func(i, j int) bool { return txns[i].Datetime > txns[j].Datetime })
	if *limit > 0 && len(txns) > *limit {
		txns = txns[:*limit]
	}
	if g.asJSON {
		return printJSON(txns)
	}

	w := newTabWriter()
	fmt.Fprintln(w, "DATE\tTYPE\tCUR\tAMOUNT\tSTATUS\tCHANNEL\tCOUNTERPARTY\tREFERENCE")
	for _, t := range txns {
		date := t.Datetime
		if len(date) >= 10 {
			date = date[:10]
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			date, t.Type, t.CurrencyCode,
			formatMoney(numToInt64(t.Amount), t.CurrencyCode),
			t.Status, t.Channel, truncate(t.CounterpartyName, 34), truncate(t.Reference, 28))
	}
	w.Flush()
	fmt.Printf("\n%d transaction(s) since %s\n", len(txns), start[:10])
	return nil
}

func cmdCounterparty(ctx context.Context, args []string) error {
	var g globals
	fs := flag.NewFlagSet("counterparty", flag.ExitOnError)
	registerGlobals(fs, &g)
	since := fs.String("since", "2y", "start date: YYYY-MM-DD, RFC3339, or 30d/6m/2y")
	detail := fs.Bool("detail", false, "list every matching transaction")
	pos := parseArgs(fs, args)

	if len(pos) == 0 {
		return fmt.Errorf("usage: aspire counterparty <name> [--since 2y] [--detail]")
	}
	query := strings.Join(pos, " ")

	start, err := parseSince(*since)
	if err != nil {
		return err
	}
	c, err := clientFor(&g)
	if err != nil {
		return err
	}
	txns, err := c.Transactions(ctx, TxQuery{StartDate: start, MaxPages: g.maxPages})
	if err != nil {
		return err
	}

	s := summariseCounterparty(txns, query, start, *detail)
	if g.asJSON {
		return printJSON(s)
	}

	if s.Count == 0 {
		fmt.Printf("No transactions matched %q since %s.\n", query, start[:10])
		if len(s.Suggestions) > 0 {
			fmt.Println("\nDid you mean:")
			for _, n := range s.Suggestions {
				fmt.Printf("  %s\n", n)
			}
		}
		return nil
	}

	fmt.Printf("%s — %d transaction(s) since %s\n", strings.Join(s.Matched, ", "), s.Count, start[:10])
	fmt.Println()
	w := newTabWriter()
	fmt.Fprintln(w, "YEAR\tDIRECTION\tCUR\tCOUNT\tTOTAL")
	for _, b := range s.Buckets {
		fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%s\n", b.Year, b.Type, b.Currency, b.Count, b.TotalHuman)
	}
	w.Flush()

	if *detail {
		fmt.Println()
		dw := newTabWriter()
		fmt.Fprintln(dw, "DATE\tTYPE\tCUR\tAMOUNT\tSTATUS\tREFERENCE")
		for _, t := range s.Transactions {
			date := t.Datetime
			if len(date) >= 10 {
				date = date[:10]
			}
			fmt.Fprintf(dw, "%s\t%s\t%s\t%s\t%s\t%s\n", date, t.Type, t.CurrencyCode,
				formatMoney(numToInt64(t.Amount), t.CurrencyCode), t.Status, truncate(t.Reference, 34))
		}
		dw.Flush()
	}
	return nil
}

// cmdRaw backs the simple pass-through endpoints.
func cmdRaw(name string, fetch func(context.Context, *Client, string) (json.RawMessage, error), needsArg bool, usage string) command {
	return command{
		name: name,
		run: func(ctx context.Context, args []string) error {
			var g globals
			fs := flag.NewFlagSet(name, flag.ExitOnError)
			registerGlobals(fs, &g)
			pos := parseArgs(fs, args)

			if needsArg && len(pos) == 0 {
				return fmt.Errorf("usage: %s", usage)
			}
			c, err := clientFor(&g)
			if err != nil {
				return err
			}
			arg := ""
			if len(pos) > 0 {
				arg = pos[0]
			}
			v, err := fetch(ctx, c, arg)
			if err != nil {
				return err
			}
			return printRaw(v)
		},
	}
}

func cmdToken(ctx context.Context, args []string) error {
	var g globals
	fs := flag.NewFlagSet("token", flag.ExitOnError)
	registerGlobals(fs, &g)
	refresh := fs.Bool("refresh", false, "discard the cached token and log in again")
	show := fs.Bool("show", false, "print the access token (treat it as a secret)")
	parseArgs(fs, args)

	c, err := clientFor(&g)
	if err != nil {
		return err
	}
	if *refresh {
		c.ClearToken()
	}
	t, err := c.Token(ctx)
	if err != nil {
		return err
	}

	fmt.Printf("env        %s\n", c.cfg.Env)
	fmt.Printf("base url   %s\n", c.baseURL)
	fmt.Printf("token type %s\n", t.TokenType)
	fmt.Printf("expires    %s (in %s)\n", t.ExpiresAt.Format(time.RFC3339),
		time.Until(t.ExpiresAt).Round(time.Second))
	fmt.Printf("cache      %s\n", c.tokenCachePath())
	if *show {
		fmt.Printf("token      %s\n", t.AccessToken)
	}
	return nil
}

// truncate shortens to n runes, not bytes, so multi-byte names such as
// "MÜNCHEN" are never cut mid-character.
func truncate(s string, n int) string {
	s = strings.TrimSpace(s)
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	if n <= 1 {
		return string(r[:n])
	}
	return string(r[:n-1]) + "…"
}

func usage(w io.Writer) {
	fmt.Fprint(w, `aspire — read-only CLI and MCP server for the Aspire API

Usage:
  aspire <command> [flags]

Commands:
  accounts        List accounts with balances (--details for funding rails)
  balance [id]    Balances for all accounts, or one account
  transactions    List transactions (--since, --until, --account, --type, ...)
  counterparty    Summarise transactions for a counterparty by year/currency
  cards           List cards
  card <id>       View one card
  users           List users
  reporting-fields
                  List reporting fields
  transfer-status <id>
                  Check a transfer's status
  bulk-status <id>
                  Check a bulk transfer's status
  fxquote <id>    Check an FX quote
  token           Show cached token status (--refresh, --show)
  mcp             Run as an MCP server over stdio
  version         Print version

Global flags:
  --env prod|sandbox   Target environment (default prod, or $ASPIRE_ENV)
  --json               Emit raw JSON
  --max-pages N        Cap pagination (default 100)

Credentials are read from ASPIRE_CLIENT_ID / ASPIRE_CLIENT_SECRET, or from
.aspire.env, ~/.config/aspire/config.env, or ~/.aspire.env.

This tool is read-only: it never creates transfers or modifies cards.
`)
}
