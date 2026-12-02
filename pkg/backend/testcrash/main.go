// Command testcrash is a stdio MCP fixture used by the backend restart tests.
//
// It behaves like a normal MCP server (instance_id/echo/slow tools) but can
// also terminate itself mid-request to simulate a backend process crash:
//
//   - the "crash_midcall" tool sleeps for a configurable delay and then calls
//     os.Exit without sending a JSON-RPC response;
//   - when CRASH_CONTROL_FILE is set, a watcher exits the process as soon as
//     the file appears (and removes it first so a relaunched generation with
//     the same inherited environment does not crash immediately);
//   - when SLOW_STARTED_FILE is set, the "slow" tool creates that file once it
//     is actually running, so tests can sequence an external crash against an
//     in-flight request deterministically.
//
// Each process generation advertises a fresh random instance id via the
// "instance_id" and "echo" tools, letting tests prove that post-restart
// responses come from the new process and never from the old one.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

func instanceID() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("pid-%d", os.Getpid())
	}
	return hex.EncodeToString(b[:])
}

func main() {
	id := instanceID()

	if controlFile := os.Getenv("CRASH_CONTROL_FILE"); controlFile != "" {
		go watchCrashControlFile(controlFile)
	}

	s := server.NewMCPServer("testcrash", "1.0")

	s.AddTool(
		mcp.NewTool("instance_id", mcp.WithDescription("returns this process generation's unique id")),
		func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("instance=" + id), nil
		},
	)

	s.AddTool(
		mcp.NewTool("echo",
			mcp.WithDescription("echoes the message together with this generation id"),
			mcp.WithString("message", mcp.Required(), mcp.Description("message to echo")),
		),
		func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			message, _ := request.GetArguments()["message"].(string)
			return mcp.NewToolResultText(fmt.Sprintf("echo:%s:instance=%s", message, id)), nil
		},
	)

	s.AddTool(
		mcp.NewTool("slow",
			mcp.WithDescription("sleeps for the requested duration before answering"),
			mcp.WithNumber("duration_ms", mcp.Description("sleep duration in milliseconds")),
		),
		func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			durationMS := 2000
			args := request.GetArguments()
			if raw, ok := args["duration_ms"]; ok {
				switch v := raw.(type) {
				case float64:
					durationMS = int(v)
				case string:
					if n, err := strconv.Atoi(v); err == nil {
						durationMS = n
					}
				}
			}
			if startedFile := os.Getenv("SLOW_STARTED_FILE"); startedFile != "" {
				_ = os.WriteFile(startedFile, []byte(id), 0o644)
			}
			select {
			case <-time.After(time.Duration(durationMS) * time.Millisecond):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return mcp.NewToolResultText(fmt.Sprintf("slow-done:instance=%s", id)), nil
		},
	)

	s.AddTool(
		mcp.NewTool("crash_midcall",
			mcp.WithDescription("sleeps briefly and then exits the process without responding"),
			mcp.WithNumber("delay_ms", mcp.Description("delay before exit in milliseconds")),
		),
		func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			delayMS := 300
			args := request.GetArguments()
			if raw, ok := args["delay_ms"]; ok {
				if v, ok := raw.(float64); ok {
					delayMS = int(v)
				}
			}
			select {
			case <-time.After(time.Duration(delayMS) * time.Millisecond):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			fmt.Fprintf(os.Stderr, "testcrash generation %s exiting mid-call\n", id)
			os.Exit(42)
			return nil, nil // unreachable
		},
	)

	if err := server.ServeStdio(s); err != nil {
		fmt.Fprintf(os.Stderr, "testcrash server error: %v\n", err)
		os.Exit(1)
	}
}

// watchCrashControlFile polls path and terminates the process once the file
// appears. The file is removed first so a relaunched generation inheriting
// the same environment does not observe a stale trigger.
func watchCrashControlFile(path string) {
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for range ticker.C {
		if _, err := os.Stat(path); err == nil {
			_ = os.Remove(path)
			fmt.Fprintf(os.Stderr, "testcrash control file %s detected; exiting\n", path)
			os.Exit(43)
		}
	}
}
