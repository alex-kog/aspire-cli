package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

// Minimal JSON-RPC 2.0 / MCP server over stdio. Nothing but protocol frames may
// ever reach stdout — diagnostics go to stderr.

const defaultProtocolVersion = "2025-06-18"

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type toolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
	handler     func(ctx context.Context, c *Client, args map[string]any) (any, error)
}

type mcpServer struct {
	client *Client
	tools  []toolDef
	out    *json.Encoder
}

func obj(props map[string]any, required ...string) map[string]any {
	if required == nil {
		required = []string{}
	}
	return map[string]any{
		"type":       "object",
		"properties": props,
		"required":   required,
	}
}

func str(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }

func argStr(args map[string]any, key string) string {
	if v, ok := args[key].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

func argInt(args map[string]any, key string, def int) int {
	if v, ok := args[key].(float64); ok {
		return int(v)
	}
	return def
}

func argBool(args map[string]any, key string) bool {
	v, _ := args[key].(bool)
	return v
}

func (s *mcpServer) buildTools() {
	s.tools = []toolDef{
		{
			Name: "aspire_accounts",
			Description: "List all Aspire accounts with their available balances, currency, " +
				"type and status. Balances are returned in minor units (cents) plus a " +
				"formatted major-unit value. Use this first to discover account IDs.",
			InputSchema: obj(map[string]any{}),
			handler: func(ctx context.Context, c *Client, _ map[string]any) (any, error) {
				accounts, err := c.Accounts(ctx)
				if err != nil {
					return nil, err
				}
				out := make([]map[string]any, 0, len(accounts))
				for _, a := range accounts {
					minor := numToInt64(a.AvailableBalance)
					out = append(out, map[string]any{
						"account_id":              a.ID,
						"currency_code":           a.CurrencyCode,
						"available_balance_minor": minor,
						"available_balance":       formatMoney(minor, a.CurrencyCode),
						"account_type":            a.AccountType,
						"account_status":          a.AccountStatus,
					})
				}
				return out, nil
			},
		},
		{
			Name:        "aspire_balance",
			Description: "Check the available balance of one Aspire account by its account ID.",
			InputSchema: obj(map[string]any{"account_id": str("Aspire account UUID")}, "account_id"),
			handler: func(ctx context.Context, c *Client, args map[string]any) (any, error) {
				b, err := c.Balance(ctx, argStr(args, "account_id"))
				if err != nil {
					return nil, err
				}
				minor := numToInt64(b.AvailableBalance)
				return map[string]any{
					"account_id":              b.AccountID,
					"account_name":            b.AccountName,
					"currency_code":           b.CurrencyCode,
					"available_balance_minor": minor,
					"available_balance":       formatMoney(minor, b.CurrencyCode),
					"account_type":            b.AccountType,
				}, nil
			},
		},
		{
			Name: "aspire_transactions",
			Description: "List transactions over a date range, following pagination automatically. " +
				"start_date is required. Amounts are in minor units; negative means debit " +
				"(money out). Optional filters narrow by account, currency, direction, or channel.",
			InputSchema: obj(map[string]any{
				"start_date":     str("Required. YYYY-MM-DD, RFC3339, or relative shorthand like 30d, 6m, 2y."),
				"end_date":       str("Optional end of range, same formats."),
				"account_id":     str("Optional account UUID filter."),
				"currency_code":  str("Optional 3-letter ISO-4217 code."),
				"type":           str("Optional direction: debit or credit."),
				"channel":        str("Optional channel: banktransfer or card."),
				"card_id":        str("Optional card UUID filter."),
				"is_fx_transfer": str("Optional: TRUE or FALSE."),
				"limit":          map[string]any{"type": "integer", "description": "Optional cap on rows returned (newest first)."},
			}, "start_date"),
			handler: func(ctx context.Context, c *Client, args map[string]any) (any, error) {
				start, err := parseSince(argStr(args, "start_date"))
				if err != nil {
					return nil, err
				}
				end := ""
				if raw := argStr(args, "end_date"); raw != "" {
					if end, err = parseSince(raw); err != nil {
						return nil, err
					}
				}
				txns, err := c.Transactions(ctx, TxQuery{
					StartDate: start, EndDate: end,
					AccountID:    argStr(args, "account_id"),
					CurrencyCode: argStr(args, "currency_code"),
					Type:         argStr(args, "type"),
					Channel:      argStr(args, "channel"),
					CardID:       argStr(args, "card_id"),
					IsFXTransfer: argStr(args, "is_fx_transfer"),
					MaxPages:     100,
				})
				if err != nil {
					return nil, err
				}
				if n := argInt(args, "limit", 0); n > 0 && len(txns) > n {
					txns = txns[:n]
				}
				return map[string]any{"count": len(txns), "from": start, "transactions": txns}, nil
			},
		},
		{
			Name: "aspire_counterparty_summary",
			Description: "Find every transaction involving a counterparty (substring match on " +
				"the counterparty name) and total it by year, currency and direction. " +
				"If nothing matches, returns similar names as suggestions. Use this for " +
				"questions like 'how much did we pay X last year'.",
			InputSchema: obj(map[string]any{
				"name":       str("Counterparty name or fragment, case-insensitive."),
				"start_date": str("Optional start of range; defaults to 2 years back."),
				"detail":     map[string]any{"type": "boolean", "description": "Include every matching transaction, not just totals."},
			}, "name"),
			handler: func(ctx context.Context, c *Client, args map[string]any) (any, error) {
				since := argStr(args, "start_date")
				if since == "" {
					since = "2y"
				}
				start, err := parseSince(since)
				if err != nil {
					return nil, err
				}
				txns, err := c.Transactions(ctx, TxQuery{StartDate: start, MaxPages: 100})
				if err != nil {
					return nil, err
				}
				return summariseCounterparty(txns, argStr(args, "name"), start, argBool(args, "detail")), nil
			},
		},
		{
			Name:        "aspire_cards",
			Description: "List all cards on the Aspire account. Does not return sensitive card numbers.",
			InputSchema: obj(map[string]any{}),
			handler: func(ctx context.Context, c *Client, _ map[string]any) (any, error) {
				return c.Cards(ctx)
			},
		},
		{
			Name:        "aspire_card",
			Description: "View one card's metadata by card ID. Does not return sensitive card details.",
			InputSchema: obj(map[string]any{"card_id": str("Card UUID")}, "card_id"),
			handler: func(ctx context.Context, c *Client, args map[string]any) (any, error) {
				return c.Card(ctx, argStr(args, "card_id"))
			},
		},
		{
			Name:        "aspire_users",
			Description: "List users on the Aspire account.",
			InputSchema: obj(map[string]any{}),
			handler: func(ctx context.Context, c *Client, _ map[string]any) (any, error) {
				return c.Users(ctx)
			},
		},
		{
			Name:        "aspire_reporting_fields",
			Description: "List the reporting fields configured on the Aspire account.",
			InputSchema: obj(map[string]any{}),
			handler: func(ctx context.Context, c *Client, _ map[string]any) (any, error) {
				return c.ReportingFields(ctx)
			},
		},
		{
			Name:        "aspire_transfer_status",
			Description: "Check the status of a single transfer by transfer ID.",
			InputSchema: obj(map[string]any{"transfer_id": str("Transfer UUID")}, "transfer_id"),
			handler: func(ctx context.Context, c *Client, args map[string]any) (any, error) {
				return c.TransferStatus(ctx, argStr(args, "transfer_id"))
			},
		},
		{
			Name:        "aspire_bulk_transfer_status",
			Description: "Check the status of a bulk transfer by bulk transfer ID.",
			InputSchema: obj(map[string]any{"bulk_transfer_id": str("Bulk transfer UUID")}, "bulk_transfer_id"),
			handler: func(ctx context.Context, c *Client, args map[string]any) (any, error) {
				return c.BulkTransferStatus(ctx, argStr(args, "bulk_transfer_id"))
			},
		},
		{
			Name:        "aspire_fx_quote",
			Description: "Check an existing FX quote by quote ID. Does not create quotes.",
			InputSchema: obj(map[string]any{"quote_id": str("FX quote ID")}, "quote_id"),
			handler: func(ctx context.Context, c *Client, args map[string]any) (any, error) {
				return c.FXQuote(ctx, argStr(args, "quote_id"))
			},
		},
	}
}

func (s *mcpServer) send(resp rpcResponse) {
	resp.JSONRPC = "2.0"
	if err := s.out.Encode(resp); err != nil {
		fmt.Fprintf(os.Stderr, "aspire-mcp: write failed: %v\n", err)
	}
}

func (s *mcpServer) sendResult(id json.RawMessage, result any) {
	s.send(rpcResponse{ID: id, Result: result})
}

func (s *mcpServer) sendError(id json.RawMessage, code int, msg string) {
	s.send(rpcResponse{ID: id, Error: &rpcError{Code: code, Message: msg}})
}

func runMCP(ctx context.Context, args []string) error {
	var g globals
	env := ""
	for i := 0; i < len(args); i++ {
		if args[i] == "--env" && i+1 < len(args) {
			env = args[i+1]
		}
	}
	g.env = env

	c, err := clientFor(&g)
	if err != nil {
		// Surface config problems on stderr; the transport itself still starts so
		// the host sees a clean protocol error rather than a dead pipe.
		fmt.Fprintf(os.Stderr, "aspire-mcp: %v\n", err)
		return err
	}

	s := &mcpServer{client: c, out: json.NewEncoder(os.Stdout)}
	s.buildTools()

	fmt.Fprintf(os.Stderr, "aspire-mcp: ready (env=%s, %d tools, read-only)\n", c.cfg.Env, len(s.tools))

	dec := json.NewDecoder(os.Stdin)
	for {
		var req rpcRequest
		if err := dec.Decode(&req); err != nil {
			if err == io.EOF {
				return nil
			}
			fmt.Fprintf(os.Stderr, "aspire-mcp: decode error: %v\n", err)
			return nil
		}
		s.handle(ctx, req)
	}
}

func (s *mcpServer) handle(ctx context.Context, req rpcRequest) {
	isNotification := len(req.ID) == 0 || string(req.ID) == "null"

	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		json.Unmarshal(req.Params, &p)
		version := p.ProtocolVersion
		if version == "" {
			version = defaultProtocolVersion
		}
		s.sendResult(req.ID, map[string]any{
			"protocolVersion": version,
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo":      map[string]any{"name": "aspire", "version": version_},
			"instructions": "Read-only access to the Aspire banking API: accounts, balances, " +
				"transactions, counterparty summaries, cards and users. Amounts are in the " +
				"currency's minor unit (cents); negative amounts are debits. This server " +
				"cannot move money.",
		})

	case "notifications/initialized", "notifications/cancelled":
		// No response for notifications.

	case "ping":
		if !isNotification {
			s.sendResult(req.ID, map[string]any{})
		}

	case "tools/list":
		list := make([]map[string]any, 0, len(s.tools))
		for _, t := range s.tools {
			list = append(list, map[string]any{
				"name":        t.Name,
				"description": t.Description,
				"inputSchema": t.InputSchema,
			})
		}
		s.sendResult(req.ID, map[string]any{"tools": list})

	case "tools/call":
		var p struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			s.sendError(req.ID, -32602, "invalid params: "+err.Error())
			return
		}
		s.callTool(ctx, req.ID, p.Name, p.Arguments)

	default:
		if !isNotification {
			s.sendError(req.ID, -32601, "method not found: "+req.Method)
		}
	}
}

func (s *mcpServer) callTool(ctx context.Context, id json.RawMessage, name string, args map[string]any) {
	var tool *toolDef
	for i := range s.tools {
		if s.tools[i].Name == name {
			tool = &s.tools[i]
			break
		}
	}
	if tool == nil {
		s.sendError(id, -32602, "unknown tool: "+name)
		return
	}
	if args == nil {
		args = map[string]any{}
	}

	callCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()

	result, err := tool.handler(callCtx, s.client, args)
	if err != nil {
		// Tool failures are reported in-band so the model can react to them.
		s.sendResult(id, map[string]any{
			"content": []map[string]any{{"type": "text", "text": "Error: " + err.Error()}},
			"isError": true,
		})
		return
	}

	payload, err := json.MarshalIndent(result, "", " ")
	if err != nil {
		s.sendResult(id, map[string]any{
			"content": []map[string]any{{"type": "text", "text": "Error encoding result: " + err.Error()}},
			"isError": true,
		})
		return
	}

	s.sendResult(id, map[string]any{
		"content": []map[string]any{{"type": "text", "text": string(payload)}},
	})
}
