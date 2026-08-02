package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"syscall"
)

const version_ = "0.1.0"

type command struct {
	name string
	run  func(ctx context.Context, args []string) error
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if len(os.Args) < 2 {
		usage(os.Stdout)
		os.Exit(1)
	}

	name, args := os.Args[1], os.Args[2:]

	commands := []command{
		{"accounts", cmdAccounts},
		{"balance", cmdBalance},
		{"transactions", cmdTransactions},
		{"counterparty", cmdCounterparty},
		{"token", cmdToken},
		{"mcp", runMCP},
		cmdRaw("cards", func(ctx context.Context, c *Client, _ string) (json.RawMessage, error) {
			return c.Cards(ctx)
		}, false, "aspire cards"),
		cmdRaw("card", func(ctx context.Context, c *Client, id string) (json.RawMessage, error) {
			return c.Card(ctx, id)
		}, true, "aspire card <card_id>"),
		cmdRaw("users", func(ctx context.Context, c *Client, _ string) (json.RawMessage, error) {
			return c.Users(ctx)
		}, false, "aspire users"),
		cmdRaw("reporting-fields", func(ctx context.Context, c *Client, _ string) (json.RawMessage, error) {
			return c.ReportingFields(ctx)
		}, false, "aspire reporting-fields"),
		cmdRaw("transfer-status", func(ctx context.Context, c *Client, id string) (json.RawMessage, error) {
			return c.TransferStatus(ctx, id)
		}, true, "aspire transfer-status <transfer_id>"),
		cmdRaw("bulk-status", func(ctx context.Context, c *Client, id string) (json.RawMessage, error) {
			return c.BulkTransferStatus(ctx, id)
		}, true, "aspire bulk-status <bulk_transfer_id>"),
		cmdRaw("fxquote", func(ctx context.Context, c *Client, id string) (json.RawMessage, error) {
			return c.FXQuote(ctx, id)
		}, true, "aspire fxquote <quote_id>"),
	}

	switch name {
	case "version", "--version", "-v":
		fmt.Println("aspire", version_)
		return
	case "help", "--help", "-h":
		usage(os.Stdout)
		return
	}

	for _, c := range commands {
		if c.name == name {
			if err := c.run(ctx, args); err != nil {
				fmt.Fprintf(os.Stderr, "%v\n", err)
				os.Exit(1)
			}
			return
		}
	}

	fmt.Fprintf(os.Stderr, "unknown command %q\n\n", name)
	usage(os.Stderr)
	os.Exit(1)
}
