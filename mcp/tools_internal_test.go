package mcp

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/ops"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

// keys maps the json keys of a struct's fields, embedded structs
// flattened as encoding/json flattens them, to their field indexes.
func keys(t reflect.Type) map[string][]int {
	out := map[string][]int{}
	for _, f := range reflect.VisibleFields(t) {
		if f.Anonymous || !f.IsExported() {
			continue
		}
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "-" {
			continue
		}
		if name == "" {
			name = f.Name
		}
		out[name] = f.Index
	}
	return out
}

func properties(t *testing.T, schema any) map[string]*jsonschema.Schema {
	t.Helper()
	s, ok := schema.(*jsonschema.Schema)
	require.True(t, ok)
	return s.Properties
}

// setByServer are the request fields no key gives, which the server sets
// from the call (each is checked in a test of its own).
var setByServer = map[string]string{
	"TransferRequest.Given": "the keys the call sent (TestTransfer_ProfileGivenFalse)",
}

// Every field of a tool's ops request is something the tool takes, or is
// left out on purpose, with why. A field added to a request fails here
// until its tool takes it or says why not.
func TestTools_EveryRequestFieldIsReachableOrExcluded(t *testing.T) {
	t.Parallel()
	for _, opts := range []Options{{}, {AllowWrites: true}} {
		s := &server{opts: opts}
		for _, tool := range s.tools() {
			t.Run(tool.name, func(t *testing.T) {
				require.Equal(t, reflect.TypeFor[ops.Options]().PkgPath(), tool.request.PkgPath(), "the input holds an ops request")
				props := properties(t, tool.input)
				request := keys(tool.request)
				for key := range request {
					why, excluded := tool.excluded[key]
					_, taken := props[key]
					require.True(t, taken != excluded, "%s of %s must be taken or excluded, not both or neither", key, tool.request.Name())
					if excluded {
						require.NotEmpty(t, why, key)
					}
				}
				for key := range tool.excluded {
					require.Contains(t, request, key, "%s excludes %s, which its request does not have", tool.name, key)
				}
				// A field no call can give is one the server sets itself.
				for _, f := range reflect.VisibleFields(tool.request) {
					if f.IsExported() && f.Tag.Get("json") == "-" {
						require.Contains(t, setByServer, tool.request.Name()+"."+f.Name,
							"%s.%s takes no key; the server must set it, or say why not", tool.request.Name(), f.Name)
					}
				}
				// What the input takes beyond its request is its own.
				input := keys(tool.in)
				for key := range props {
					require.Contains(t, input, key)
				}
			})
		}
	}
}

// Every key a tool's schema offers arrives in the request: a value for
// each, read the way the server reads a call, sets its field.
func TestTools_EveryKeyArrives(t *testing.T) {
	t.Parallel()
	s := &server{}
	for _, tool := range s.tools() {
		t.Run(tool.name, func(t *testing.T) {
			schema := tool.input
			arguments := map[string]any{}
			for key, prop := range schema.Properties {
				arguments[key] = sample(t, prop)
			}
			resolved, err := schema.Resolve(nil)
			require.NoError(t, err)
			require.NoError(t, resolved.Validate(arguments))

			raw, err := json.Marshal(arguments)
			require.NoError(t, err)
			in := reflect.New(tool.in)
			require.NoError(t, json.Unmarshal(raw, in.Interface()))
			fields := keys(tool.in)
			for key := range arguments {
				require.False(t, in.Elem().FieldByIndex(fields[key]).IsZero(), "%s did not arrive", key)
			}

			// And an excluded key is refused, before the tool runs.
			for key := range tool.excluded {
				with := map[string]any{key: "x"}
				for _, required := range schema.Required {
					with[required] = arguments[required]
				}
				require.Error(t, resolved.Validate(with), key)
			}
		})
	}
}

// sample is a value of a property's type that is not its zero value.
func sample(t *testing.T, s *jsonschema.Schema) any {
	t.Helper()
	typ := s.Type
	for _, candidate := range s.Types {
		if candidate != "null" {
			typ = candidate
		}
	}
	switch typ {
	case "string":
		return "x"
	case "boolean":
		return true
	case "integer":
		return 2
	case "array":
		return []any{sample(t, s.Items)}
	case "object":
		return map[string]any{"k": sample(t, s.AdditionalProperties)}
	}
	t.Fatalf("no sample for %v", s)
	return nil
}

// The output schemas say what the results are written as.
func TestTools_OutputSchemas(t *testing.T) {
	t.Parallel()
	s := &server{}
	for _, tool := range s.tools() {
		out := tool.output.(*jsonschema.Schema)
		require.Equal(t, "object", out.Type, tool.name)
	}
	transfer := (&server{}).tools()[4]
	require.Equal(t, ToolTransfer, transfer.name)
	elapsed := properties(t, transfer.output)["elapsed"]
	require.Equal(t, "string", elapsed.Type, "a duration is written as 1.25s")

	connections := properties(t, (&server{}).tools()[0].output)["connections"].Items.Properties
	var names []string
	for name := range connections {
		names = append(names, name)
	}
	require.ElementsMatch(t, []string{"name", "engine", "database", "readonly"}, names)
}

func TestProgress_Rises(t *testing.T) {
	t.Parallel()
	var sent []*sdk.ProgressNotificationParams
	p := &progress{token: "t", send: func(n *sdk.ProgressNotificationParams) { sent = append(sent, n) }}
	data := engine.Coverage{Kind: engine.CoverTable, Table: "orders"}
	p.wait(ops.Wait{Entry: "prod", For: ops.WaitUnlock, Until: time.Date(2026, 12, 21, 10, 31, 0, 0, time.UTC)})
	p.wait(ops.Wait{Entry: "prod", For: ops.WaitApproval})
	p.wait(ops.Wait{Entry: "prod", For: ops.WaitDone})
	p.event(engine.Event{Kind: engine.EventStarted, Phase: "data", Covers: data, Total: 3})
	p.event(engine.Event{Kind: engine.EventProgress, Phase: "data", Covers: data, Bytes: 1_500_000, Total: 3})
	p.event(engine.Event{Kind: engine.EventFinished, Phase: "data", Covers: data, Bytes: 2_000_000, Status: engine.StatusDone, Finished: 1, Total: 3, Elapsed: 1250 * time.Millisecond})
	p.event(engine.Event{Kind: engine.EventStarted, Phase: "data", Covers: data, Chunk: 2, Finished: 1, Total: 3})
	p.event(engine.Event{Kind: engine.EventFinished, Phase: "data", Covers: data, Chunk: 2, Status: engine.StatusFailed, Err: errors.New("ERROR 1\n---\nboom"), Finished: 2, Total: 3})
	// One reported late, from another worker, does not take it back.
	p.event(engine.Event{Kind: engine.EventFinished, Phase: "views", Covers: engine.Coverage{Kind: engine.CoverViews}, Status: engine.StatusSkipped, Finished: 1, Total: 3})
	p.event(engine.Event{Kind: engine.EventFinished, Phase: "triggers", Covers: engine.Coverage{Kind: engine.CoverTriggers}, Status: engine.StatusDone, Finished: 3, Total: 3})

	var messages []string
	for i, n := range sent {
		require.Equal(t, "t", n.ProgressToken)
		if i > 0 {
			require.Greater(t, n.Progress, sent[i-1].Progress)
		}
		messages = append(messages, n.Message)
	}
	require.Equal(t, float64(3), sent[len(sent)-1].Progress)
	require.Equal(t, float64(3), sent[len(sent)-1].Total)
	require.Equal(t, float64(1), sent[5].Progress)
	require.Equal(t, []string{
		"waiting for the agent to be unlocked (siphon agent unlock) to log in with prod, until 10:31:00",
		"waiting for a person to approve the use of prod in the agent",
		"the agent logged in with prod",
		"data orders: started",
		"data orders: 1.5 MB",
		"data orders: done, 2.0 MB in 1.25s (1 of 3)",
		"data orders#2: started",
		"data orders#2: failed (2 of 3): ERROR 1 boom",
		"views: skipped (1 of 3)",
		"triggers: done, 0 B in 0s (3 of 3)",
	}, messages)
}

func TestCommandLine(t *testing.T) {
	t.Parallel()
	req := &sdk.CallToolRequest{Params: &sdk.CallToolParamsRaw{Arguments: json.RawMessage(`{ "from": "src",
		"to": "dst" }`)}}
	require.Equal(t, `siphon mcp transfer {"from":"src","to":"dst"}`, commandLine("transfer", req))
	require.Equal(t, "siphon mcp connections", commandLine("connections", &sdk.CallToolRequest{Params: &sdk.CallToolParamsRaw{}}))
	require.Equal(t, "siphon mcp connections", commandLine("connections", &sdk.CallToolRequest{Params: &sdk.CallToolParamsRaw{Arguments: json.RawMessage(`{}`)}}))
	require.Equal(t, "an MCP client, through siphon mcp", via(&sdk.CallToolRequest{}))
}
