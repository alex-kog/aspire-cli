package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// paginationDelay keeps multi-page reads comfortably under Aspire's 100 RPM
// per-endpoint read limit.
const paginationDelay = 700 * time.Millisecond

// tokenSkew re-authenticates slightly before expiry rather than racing it.
const tokenSkew = 60 * time.Second

type Client struct {
	cfg     Config
	baseURL string
	http    *http.Client

	mu  sync.Mutex
	tok *cachedToken
}

type cachedToken struct {
	AccessToken string    `json:"access_token"`
	TokenType   string    `json:"token_type"`
	ExpiresAt   time.Time `json:"expires_at"`
}

func (t *cachedToken) valid() bool {
	return t != nil && t.AccessToken != "" && time.Now().Add(tokenSkew).Before(t.ExpiresAt)
}

func NewClient(cfg Config) *Client {
	base, _ := url.Parse(baseURLs[cfg.Env])

	return &Client{
		cfg:     cfg,
		baseURL: baseURLs[cfg.Env],
		http: &http.Client{
			Timeout: 60 * time.Second,
			// net/http already drops Authorization on a cross-host redirect, but
			// state that requirement here rather than depending on it: refuse to
			// follow any redirect off the API host at all.
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if base != nil && !strings.EqualFold(req.URL.Host, base.Host) {
					return fmt.Errorf("refusing redirect to unexpected host %q", req.URL.Host)
				}
				if len(via) >= 5 {
					return fmt.Errorf("too many redirects")
				}
				return nil
			},
		},
	}
}

// APIError is a structured error returned by the Aspire API.
type APIError struct {
	Status    int
	Code      string
	Message   string
	RequestID string
	Details   map[string]any
}

func (e *APIError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "aspire: HTTP %d", e.Status)
	if e.Code != "" {
		fmt.Fprintf(&b, " %s", e.Code)
	}
	if e.Message != "" {
		fmt.Fprintf(&b, ": %s", e.Message)
	}
	for k, v := range e.Details {
		if k == "aspire-request-id" {
			continue
		}
		fmt.Fprintf(&b, " (%s: %v)", k, v)
	}
	if e.RequestID != "" {
		fmt.Fprintf(&b, " [request-id %s]", e.RequestID)
	}
	switch e.Status {
	case 401:
		b.WriteString("\n  -> credentials rejected: check the key matches this environment and is active")
	case 403:
		b.WriteString("\n  -> forbidden: the API key may be missing the required scope")
	case 429:
		b.WriteString("\n  -> rate limited: reads are capped near 100 rpm per endpoint")
	}
	return b.String()
}

// ---------------------------------------------------------------- token cache

func (c *Client) tokenCachePath() string {
	sum := sha256.Sum256([]byte(c.cfg.ClientID))
	name := fmt.Sprintf("token-%s-%s.json", c.cfg.Env, hex.EncodeToString(sum[:4]))

	dir, err := os.UserCacheDir()
	if err != nil {
		dir = os.TempDir()
	}
	return filepath.Join(dir, "aspire-cli", name)
}

func (c *Client) loadCachedToken() {
	b, err := os.ReadFile(c.tokenCachePath())
	if err != nil {
		return
	}
	var t cachedToken
	if json.Unmarshal(b, &t) == nil && t.valid() {
		c.tok = &t
	}
}

func (c *Client) saveCachedToken(t *cachedToken) {
	p := c.tokenCachePath()
	if os.MkdirAll(filepath.Dir(p), 0o700) != nil {
		return
	}
	b, err := json.Marshal(t)
	if err != nil {
		return
	}

	// Write to a fresh 0600 temp file and rename over the target. os.WriteFile
	// would honour the mode only when creating the file, leaving a pre-existing
	// world-readable cache readable — and a partial write could otherwise be
	// observed by a concurrent reader. The token is a bearer credential.
	tmp, err := os.CreateTemp(filepath.Dir(p), ".token-*")
	if err != nil {
		return
	}
	defer os.Remove(tmp.Name())

	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return
	}
	if err := tmp.Close(); err != nil {
		return
	}
	os.Rename(tmp.Name(), p)
}

// ClearToken drops the cached token, forcing a fresh login.
func (c *Client) ClearToken() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.tok = nil
	os.Remove(c.tokenCachePath())
}

// Token returns a valid bearer token, logging in only when the cached one is
// missing or close to expiry.
func (c *Client) Token(ctx context.Context) (*cachedToken, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if !c.tok.valid() {
		c.loadCachedToken()
	}
	if c.tok.valid() {
		return c.tok, nil
	}

	body, _ := json.Marshal(map[string]string{
		"grant_type":    "client_credentials",
		"client_id":     c.cfg.ClientID,
		"client_secret": c.cfg.ClientSecret,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/login", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	raw, err := c.send(req)
	if err != nil {
		return nil, err
	}

	var lr struct {
		AccessToken string `json:"access_token"`
		TokenType   string `json:"token_type"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.Unmarshal(raw, &lr); err != nil {
		return nil, fmt.Errorf("decoding login response: %w", err)
	}
	if lr.AccessToken == "" {
		return nil, fmt.Errorf("login succeeded but returned no access_token")
	}

	// Rely on expires_in rather than assuming a fixed TTL; Aspire has shipped
	// both 900s and 1800s.
	t := &cachedToken{
		AccessToken: lr.AccessToken,
		TokenType:   lr.TokenType,
		ExpiresAt:   time.Now().Add(time.Duration(lr.ExpiresIn) * time.Second),
	}
	c.tok = t
	c.saveCachedToken(t)
	return t, nil
}

// ------------------------------------------------------------------ transport

// send performs the request, retrying on 429 and 5xx, and converts non-2xx
// responses into *APIError.
func (c *Client) send(req *http.Request) ([]byte, error) {
	const maxAttempts = 3

	var body []byte
	if req.Body != nil && req.GetBody != nil {
		rc, err := req.GetBody()
		if err == nil {
			body, _ = io.ReadAll(rc)
			rc.Close()
		}
	}

	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if body != nil {
			req.Body = io.NopCloser(bytes.NewReader(body))
		}

		resp, err := c.http.Do(req)
		if err != nil {
			lastErr = fmt.Errorf("request failed: %w\n  -> if this is a timeout or reset, "+
				"your IP may not be whitelisted for the %s environment", err, c.cfg.Env)
			if attempt < maxAttempts {
				time.Sleep(time.Duration(attempt) * time.Second)
				continue
			}
			return nil, lastErr
		}

		raw, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if readErr != nil {
			return nil, readErr
		}

		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return raw, nil
		}

		if (resp.StatusCode == 429 || resp.StatusCode >= 500) && attempt < maxAttempts {
			wait := time.Duration(attempt*2) * time.Second
			if ra := resp.Header.Get("Retry-After"); ra != "" {
				if secs, err := strconv.Atoi(ra); err == nil {
					wait = time.Duration(secs) * time.Second
				}
			}
			time.Sleep(wait)
			continue
		}

		return nil, parseAPIError(resp.StatusCode, raw)
	}
	return nil, lastErr
}

func parseAPIError(status int, raw []byte) error {
	e := &APIError{Status: status}

	var body struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
		Metadata map[string]any `json:"metadata"`
	}
	if json.Unmarshal(raw, &body) == nil {
		e.Code = body.Error.Code
		e.Message = body.Error.Message
		if id, ok := body.Metadata["aspire-request-id"].(string); ok {
			e.RequestID = id
		}
		if len(body.Metadata) > 0 {
			e.Details = body.Metadata
		}
	}
	if e.Code == "" && e.Message == "" {
		e.Message = strings.TrimSpace(string(raw))
		if len(e.Message) > 300 {
			e.Message = e.Message[:300] + "…"
		}
	}
	return e
}

// Meta is the pagination / diagnostics envelope returned alongside data.
type Meta struct {
	Total       int     `json:"total"`
	PerPage     int     `json:"per_page"`
	CurrentPage int     `json:"current_page"`
	NextPageURL *string `json:"next_page_url"`
	RequestID   string  `json:"aspire-request-id"`
}

// get issues an authenticated GET and decodes the "data" field into T.
func get[T any](ctx context.Context, c *Client, path string, q url.Values) (T, Meta, error) {
	u := c.baseURL + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	return getURL[T](ctx, c, u)
}

// sameOrigin reports whether a URL is HTTPS and points at the configured API
// host. Pagination follows next_page_url, which is server-supplied data; without
// this check a compromised or spoofed response could redirect the next request —
// carrying the bearer token in its Authorization header — to an arbitrary host.
func (c *Client) sameOrigin(raw string) error {
	base, err := url.Parse(c.baseURL)
	if err != nil {
		return err
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("refusing to follow malformed URL: %w", err)
	}
	if u.Scheme != "https" {
		return fmt.Errorf("refusing to send credentials over %q to %s", u.Scheme, raw)
	}
	if !strings.EqualFold(u.Host, base.Host) {
		return fmt.Errorf("refusing to send credentials to unexpected host %q (expected %q)", u.Host, base.Host)
	}
	return nil
}

func getURL[T any](ctx context.Context, c *Client, fullURL string) (T, Meta, error) {
	var zero T

	if err := c.sameOrigin(fullURL); err != nil {
		return zero, Meta{}, err
	}

	tok, err := c.Token(ctx)
	if err != nil {
		return zero, Meta{}, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fullURL, nil)
	if err != nil {
		return zero, Meta{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+tok.AccessToken)

	raw, err := c.send(req)
	if err != nil {
		// A rejected token mid-flight is worth exactly one retry.
		var apiErr *APIError
		if ok := asAPIError(err, &apiErr); ok && apiErr.Status == 401 {
			c.ClearToken()
			if tok2, err2 := c.Token(ctx); err2 == nil {
				req2, _ := http.NewRequestWithContext(ctx, http.MethodGet, fullURL, nil)
				req2.Header.Set("Content-Type", "application/json")
				req2.Header.Set("Accept", "application/json")
				req2.Header.Set("Authorization", "Bearer "+tok2.AccessToken)
				raw, err = c.send(req2)
			}
		}
		if err != nil {
			return zero, Meta{}, err
		}
	}

	var env struct {
		Data     T    `json:"data"`
		Metadata Meta `json:"metadata"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return zero, Meta{}, fmt.Errorf("decoding response from %s: %w", fullURL, err)
	}
	return env.Data, env.Metadata, nil
}

func asAPIError(err error, target **APIError) bool {
	if e, ok := err.(*APIError); ok {
		*target = e
		return true
	}
	return false
}

// --------------------------------------------------------------- API surface
//
// Read-only by design. Money movement (POST /transfer/create, bulk transfers,
// card freeze/cancel) is deliberately absent so neither the CLI nor an LLM
// driving the MCP server can move funds.

type BankDetail struct {
	AccountName   string `json:"account_name"`
	FundingType   string `json:"funding_type"`
	AccountNumber string `json:"account_number"`
	BankSwift     string `json:"bank_swift"`
	BankCode      string `json:"bank_code"`
	BankName      string `json:"bank_name"`
	BankAddress   string `json:"bank_address"`
	BankCountry   string `json:"bank_country"`
}

type Account struct {
	ID               string       `json:"id"`
	AccountStatus    string       `json:"account_status"`
	AccountType      string       `json:"account_type"`
	AvailableBalance json.Number  `json:"available_balance"`
	CurrencyCode     string       `json:"currency_code"`
	DebitDetails     []BankDetail `json:"debit_details"`
	AdvanceDetails   []BankDetail `json:"advance_details"`
}

type Balance struct {
	AccountID        string      `json:"account_id"`
	AccountType      string      `json:"account_type"`
	AvailableBalance json.Number `json:"available_balance"`
	CurrencyCode     string      `json:"currency_code"`
	AccountName      string      `json:"account_name"`
}

type Transaction struct {
	ID               string          `json:"id"`
	OriginalID       string          `json:"original_id"`
	AccountID        string          `json:"account_id"`
	RefCode          string          `json:"ref_code"`
	Datetime         string          `json:"datetime"`
	Type             string          `json:"type"`
	IsFXTransfer     bool            `json:"is_fx_transfer"`
	Channel          string          `json:"channel"`
	Status           string          `json:"status"`
	CurrencyCode     string          `json:"currency_code"`
	Amount           json.Number     `json:"amount"`
	Reference        string          `json:"reference"`
	CounterpartyName string          `json:"counterparty_name"`
	CounterpartyID   string          `json:"counterparty_id"`
	Balance          json.Number     `json:"balance"`
	InternalNotes    string          `json:"internal_notes"`
	AdditionalInfo   map[string]any  `json:"additional_info"`
	Files            json.RawMessage `json:"files"`
}

func (c *Client) Accounts(ctx context.Context) ([]Account, error) {
	v, _, err := get[[]Account](ctx, c, "/accounts", nil)
	return v, err
}

func (c *Client) Balance(ctx context.Context, accountID string) (Balance, error) {
	v, _, err := get[Balance](ctx, c, "/accounts/"+url.PathEscape(accountID)+"/balance", nil)
	return v, err
}

// TxQuery mirrors the documented filters on GET /transactions.
type TxQuery struct {
	StartDate    string // required, ISO 8601
	EndDate      string
	AccountID    string
	CurrencyCode string
	Type         string // debit | credit
	Channel      string // banktransfer | card
	CardID       string
	IsFXTransfer string // TRUE | FALSE
	MaxPages     int
}

func (q TxQuery) values() url.Values {
	v := url.Values{}
	v.Set("start_date", q.StartDate)
	for key, val := range map[string]string{
		"end_date":       q.EndDate,
		"account_id":     q.AccountID,
		"currency_code":  q.CurrencyCode,
		"type":           q.Type,
		"channel":        q.Channel,
		"card_id":        q.CardID,
		"is_fx_transfer": q.IsFXTransfer,
	} {
		if val != "" {
			v.Set(key, val)
		}
	}
	return v
}

// Transactions walks every page, following next_page_url as the API directs.
func (c *Client) Transactions(ctx context.Context, q TxQuery) ([]Transaction, error) {
	if q.StartDate == "" {
		return nil, fmt.Errorf("start_date is required by GET /transactions")
	}
	maxPages := q.MaxPages
	if maxPages <= 0 {
		maxPages = 100
	}

	var all []Transaction
	rows, meta, err := get[[]Transaction](ctx, c, "/transactions", q.values())
	if err != nil {
		return nil, err
	}
	all = append(all, rows...)

	for pages := 1; meta.NextPageURL != nil && *meta.NextPageURL != "" && pages < maxPages; pages++ {
		select {
		case <-ctx.Done():
			return all, ctx.Err()
		case <-time.After(paginationDelay):
		}
		rows, meta, err = getURL[[]Transaction](ctx, c, *meta.NextPageURL)
		if err != nil {
			return all, err
		}
		all = append(all, rows...)
	}
	return all, nil
}

func (c *Client) Transaction(ctx context.Context, id string) (json.RawMessage, error) {
	v, _, err := get[json.RawMessage](ctx, c, "/transactions/"+url.PathEscape(id), nil)
	return v, err
}

func (c *Client) Cards(ctx context.Context) (json.RawMessage, error) {
	v, _, err := get[json.RawMessage](ctx, c, "/cards", nil)
	return v, err
}

func (c *Client) Card(ctx context.Context, id string) (json.RawMessage, error) {
	v, _, err := get[json.RawMessage](ctx, c, "/cards/"+url.PathEscape(id)+"/", nil)
	return v, err
}

func (c *Client) Users(ctx context.Context) (json.RawMessage, error) {
	v, _, err := get[json.RawMessage](ctx, c, "/users", nil)
	return v, err
}

func (c *Client) ReportingFields(ctx context.Context) (json.RawMessage, error) {
	v, _, err := get[json.RawMessage](ctx, c, "/reporting-fields", nil)
	return v, err
}

func (c *Client) TransferStatus(ctx context.Context, id string) (json.RawMessage, error) {
	v, _, err := get[json.RawMessage](ctx, c, "/transfer/"+url.PathEscape(id)+"/status", nil)
	return v, err
}

func (c *Client) BulkTransferStatus(ctx context.Context, id string) (json.RawMessage, error) {
	v, _, err := get[json.RawMessage](ctx, c, "/bulktransfer/"+url.PathEscape(id)+"/status", nil)
	return v, err
}

func (c *Client) FXQuote(ctx context.Context, id string) (json.RawMessage, error) {
	v, _, err := get[json.RawMessage](ctx, c, "/fxquote/"+url.PathEscape(id), nil)
	return v, err
}
