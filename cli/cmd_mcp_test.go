package cli_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"testing"
	"time"

	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/jlrickert/siphon/cli"
	"github.com/stretchr/testify/require"
)

// mcpServer runs siphon mcp with args in h's sandbox, on pipes, and
// returns a function that sends one JSON-RPC message and, for a request,
// reads its response; and one that ends standard input and returns
// standard error and the command's error.
func mcpServer(t *testing.T, h *harness, args ...string) (rpc func(msg string) map[string]any, stop func() (string, error)) {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	var errOut bytes.Buffer
	require.NoError(t, h.rt.SetStream(&toolkit.Stream{In: inR, Out: outW, Err: &errOut}))
	done := make(chan error, 1)
	go func() {
		err := cli.Run(context.Background(), h.rt, testBuild, append([]string{"mcp"}, args...), fakeOps)
		_ = outW.Close()
		done <- err
	}()
	lines := bufio.NewScanner(outR)
	lines.Buffer(make([]byte, 1<<20), 1<<24)
	rpc = func(msg string) map[string]any {
		t.Helper()
		_, err := io.WriteString(inW, msg+"\n")
		require.NoError(t, err)
		var probe map[string]any
		require.NoError(t, json.Unmarshal([]byte(msg), &probe))
		if _, request := probe["id"]; !request {
			return nil
		}
		require.True(t, lines.Scan(), "a response to %s", msg)
		var resp map[string]any
		require.NoError(t, json.Unmarshal(lines.Bytes(), &resp), lines.Text())
		require.Equal(t, probe["id"], resp["id"])
		return resp
	}
	stop = func() (string, error) {
		t.Helper()
		require.NoError(t, inW.Close())
		select {
		case err := <-done:
			return errOut.String(), err
		case <-time.After(10 * time.Second):
			t.Fatal("siphon mcp did not end with its input")
		}
		return "", nil
	}
	return rpc, stop
}

func TestRun_MCP(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	rpc, stop := mcpServer(t, h)

	init := rpc(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`)
	result := init["result"].(map[string]any)
	require.Equal(t, "siphon", result["serverInfo"].(map[string]any)["name"])
	require.Equal(t, "1.2.3", result["serverInfo"].(map[string]any)["version"])
	require.Contains(t, result["instructions"], "only reads databases")
	rpc(`{"jsonrpc":"2.0","method":"notifications/initialized","params":{}}`)

	list := rpc(`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`)
	var names []string
	for _, tool := range list["result"].(map[string]any)["tools"].([]any) {
		names = append(names, tool.(map[string]any)["name"].(string))
	}
	require.ElementsMatch(t, []string{
		"connections", "conn_test", "inspect", "query", "transfer", "backup_create", "backup_list", "backup_verify", "restore",
	}, names)

	called := rpc(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"connections","arguments":{}}}`)
	content := called["result"].(map[string]any)["structuredContent"].(map[string]any)
	require.Len(t, content["connections"], 3)

	refused := rpc(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"transfer","arguments":{"from":"dev:shop","to":"dst:copy"}}}`)
	failed := refused["result"].(map[string]any)
	require.Equal(t, true, failed["isError"])
	require.NotContains(t, failed, "structuredContent", "the envelope is not the tool's result")
	var env map[string]any
	require.NoError(t, json.Unmarshal([]byte(failed["content"].([]any)[0].(map[string]any)["text"].(string)), &env))
	require.Equal(t, "writes-not-allowed", env["error"].(map[string]any)["code"])

	stderr, err := stop()
	require.NoError(t, err)
	require.Empty(t, stderr)
}

func TestRun_MCPAllowWrites(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	rpc, stop := mcpServer(t, h, "--allow-writes")
	init := rpc(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`)
	require.Contains(t, init["result"].(map[string]any)["instructions"], "may write to databases")
	_, err := stop()
	require.NoError(t, err)
}
