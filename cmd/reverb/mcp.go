package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/laravel/reverb-go/internal/mcpsrv"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// runMCP serves the Model Context Protocol over stdio so an AI agent can
// provision apps and debug a running server.
//
// This is a client of the daemon, not the daemon itself: an stdio MCP server
// is spawned by the agent, while reverb runs separately in the background, so
// every tool call goes out over the admin API. That means `reverb mcp` needs
// to be told where the server is, and needs its token when the admin API is
// gated.
//
// Nothing is written to stdout except protocol frames — stdout is the
// transport. Diagnostics go to stderr.
func runMCP(args []string, build buildInfo) error {
	fs := flag.NewFlagSet("reverb mcp", flag.ContinueOnError)
	var (
		url    = fs.String("url", "", "base URL of the running reverb server (default http://127.0.0.1:8080, or $REVERB_URL)")
		prefix = fs.String("admin-prefix", "", "admin URL prefix (default /_reverb, or $REVERB_ADMIN_PREFIX)")
		path   = fs.String("path", "", "server URL prefix, if reverb was started with --path (or $REVERB_SERVER_PATH)")
		token  = fs.String("token", "", "admin API bearer token (or $REVERB_ADMIN_API_TOKEN)")
	)
	fs.Usage = func() {
		fmt.Fprintf(os.Stderr, `Usage: reverb mcp [flags]

Serves MCP over stdio for AI agents. Point it at a running reverb server.

Register with Claude Code:
  claude mcp add reverb -- reverb mcp

Register manually (claude_desktop_config.json or .mcp.json):
  {"mcpServers": {"reverb": {"command": "reverb", "args": ["mcp"],
    "env": {"REVERB_URL": "http://127.0.0.1:8080"}}}}

Flags:
`)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return err
	}

	resolve := func(flagVal, env, def string) string {
		if flagVal != "" {
			return flagVal
		}
		if v := os.Getenv(env); v != "" {
			return v
		}
		return def
	}
	baseURL := resolve(*url, "REVERB_URL", "http://127.0.0.1:8080")
	adminPrefix := resolve(*prefix, "REVERB_ADMIN_PREFIX", "/_reverb")
	serverPath := resolve(*path, "REVERB_SERVER_PATH", "")
	apiToken := resolve(*token, "REVERB_ADMIN_API_TOKEN", "")

	client := mcpsrv.NewClient(baseURL, adminPrefix, serverPath, apiToken)
	srv := mcpsrv.New(client, build.Version)

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	fmt.Fprintf(os.Stderr, "reverb-go mcp %s → %s%s\n", build.Version, baseURL, adminPrefix)
	return srv.Run(ctx, &mcp.StdioTransport{})
}
