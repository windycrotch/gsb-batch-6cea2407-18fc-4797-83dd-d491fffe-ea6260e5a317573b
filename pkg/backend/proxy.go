package backend

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"go.uber.org/zap"
)

var MCPClientInitTimeout = 1 * time.Minute

// setupProxy builds the per-generation MCP bridge: it connects an MCP client
// over the given bidirectional transport, performs initialization and
// discovers tools/prompts/resources, then exposes a stateless Streamable HTTP
// handler whose tool/prompt/resource callbacks are bound to THAT client.
//
// The returned (client, handler) pair belongs to one backend generation. The
// supervisor owns its lifecycle: when the child process exits the generation
// is torn down (client closed) and a fresh pair is created for the relaunched
// process.
func setupProxy(ctx context.Context, logger *zap.Logger, tr transport.BidirectionalInterface) (*client.Client, http.Handler, error) {
	c := client.NewClient(tr)
	if err := c.Start(ctx); err != nil {
		return nil, nil, fmt.Errorf("failed to start MCP client: %w", err)
	}
	initCtx, cancel := context.WithTimeout(ctx, MCPClientInitTimeout)
	defer cancel()

	initRequest := mcp.InitializeRequest{
		Params: mcp.InitializeParams{
			ProtocolVersion: mcp.LATEST_PROTOCOL_VERSION,
			ClientInfo: mcp.Implementation{
				Name:    "mcp-auth-proxy",
				Version: "dev",
			},
		},
	}
	init, err := c.Initialize(initCtx, initRequest)
	if err != nil {
		c.Close()
		return nil, nil, fmt.Errorf("failed to initialize MCP client: %w", err)
	}
	s := server.NewMCPServer(init.ServerInfo.Name, init.ServerInfo.Version)
	if init.Capabilities.Tools != nil {
		tools, err := listToolsPreservingSchema(ctx, tr)
		if err != nil {
			logger.Warn("raw tools/list failed; falling back to typed relay", zap.Error(err))
			typed, terr := c.ListTools(ctx, mcp.ListToolsRequest{})
			if terr != nil {
				c.Close()
				return nil, nil, fmt.Errorf("failed to list tools: %w", terr)
			}
			tools = typed.Tools
		}
		for _, tool := range tools {
			s.AddTool(tool, c.CallTool)
		}
	}
	if init.Capabilities.Prompts != nil {
		prompts, err := c.ListPrompts(ctx, mcp.ListPromptsRequest{})
		if err != nil {
			c.Close()
			return nil, nil, fmt.Errorf("failed to list prompts: %w", err)
		}
		for _, prompt := range prompts.Prompts {
			s.AddPrompt(prompt, c.GetPrompt)
		}
	}
	if init.Capabilities.Resources != nil {
		resources, err := c.ListResources(ctx, mcp.ListResourcesRequest{})
		if err != nil {
			c.Close()
			return nil, nil, fmt.Errorf("failed to list resources: %w", err)
		}
		for _, resource := range resources.Resources {
			s.AddResource(resource, func(ctx context.Context, request mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
				res, err := c.ReadResource(ctx, request)
				if err != nil {
					return nil, err
				}
				return res.Contents, nil
			})
		}
	}
	ss := server.NewStreamableHTTPServer(
		s,
		server.WithEndpointPath("/mcp"),
		server.WithStateLess(true),
		server.WithLogger(&zapLogger{logger}),
	)
	return c, ss, nil
}

type zapLogger struct {
	logger *zap.Logger
}

func (l *zapLogger) Infof(format string, v ...any) {
	l.logger.Info(fmt.Sprintf(format, v...))
}

func (l *zapLogger) Errorf(format string, v ...any) {
	l.logger.Error(fmt.Sprintf(format, v...))
}
