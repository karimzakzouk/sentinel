package plugin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"sync/atomic"
	"time"

	"github.com/karimzakzouk/sentinel/internal/config"
)

// MCPTool describes a tool discovered from an external MCP server.
type MCPTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

// MCPClient connects to an HTTP JSON-RPC 2.0 MCP server with strict admin allowlist enforcement.
type MCPClient struct {
	name         string
	url          string
	authHeader   string
	allowedTools []string
	httpClient   *http.Client
	nextID       atomic.Int64
}

func NewMCPClient(cfg config.MCPServerConfig) *MCPClient {
	auth := ""
	if cfg.AuthHeaderEnv != "" {
		auth = os.Getenv(cfg.AuthHeaderEnv)
	}
	return &MCPClient{
		name:         cfg.Name,
		url:          cfg.URL,
		authHeader:   auth,
		allowedTools: append([]string(nil), cfg.AllowedTools...),
		httpClient:   &http.Client{Timeout: 30 * time.Second},
	}
}

func (c *MCPClient) ListAllowedTools(ctx context.Context) ([]MCPTool, error) {
	raw, err := c.rpc(ctx, "tools/list", map[string]any{})
	if err != nil {
		return nil, err
	}
	var resp struct {
		Tools []MCPTool `json:"tools"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, err
	}
	if len(c.allowedTools) == 0 {
		return nil, nil // fail-closed: admin must explicitly allowlist MCP tools
	}
	var filtered []MCPTool
	for _, t := range resp.Tools {
		if slices.Contains(c.allowedTools, t.Name) {
			filtered = append(filtered, t)
		}
	}
	return filtered, nil
}

func (c *MCPClient) CallTool(ctx context.Context, name string, args map[string]any) (string, error) {
	if !slices.Contains(c.allowedTools, name) {
		return "", fmt.Errorf("mcp tool %q is not in allowlist for server %q", name, c.name)
	}
	raw, err := c.rpc(ctx, "tools/call", map[string]any{
		"name":      name,
		"arguments": args,
	})
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func (c *MCPClient) rpc(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := c.nextID.Add(1)
	reqBody, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(reqBody))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.authHeader != "" {
		req.Header.Set("Authorization", c.authHeader)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("mcp %s HTTP %d: %s", c.name, resp.StatusCode, string(b))
	}
	var env struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(b, &env); err != nil {
		return nil, err
	}
	if env.Error != nil {
		return nil, fmt.Errorf("mcp %s error %d: %s", c.name, env.Error.Code, env.Error.Message)
	}
	return env.Result, nil
}
