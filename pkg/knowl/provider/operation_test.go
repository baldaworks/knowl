package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/baldaworks/runtime/v2/agentconfig"
	"github.com/metalagman/go-adk-acpagent/v2"
)

type maintenanceFactory struct {
	*closeRetryFactory
	kind string
}

func (f maintenanceFactory) GetAgentConfig(string) (agentconfig.Config, error) {
	return agentconfig.Config{Type: f.kind}, nil
}

func TestOperationACP(t *testing.T) {
	for _, tc := range []struct {
		kind   string
		remove bool
	}{
		{agentconfig.AgentTypeCodexACP, false},
		{agentconfig.AgentTypeGenericACP, true},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			dir := t.TempDir()
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			logPath := filepath.Join(dir, "methods")
			ag, err := acpagent.New(acpagent.Config{Context: t.Context(), WorkingDir: dir, Command: []string{exe, "-test.run=^TestMaintenancePeer$"}, Environment: append(os.Environ(), "KNOWL_PEER_LOG="+logPath, "KNOWL_PEER_KIND="+tc.kind)})
			if err != nil {
				t.Fatal(err)
			}
			factory := maintenanceFactory{&closeRetryFactory{agent: ag}, tc.kind}
			m, err := NewRuntimeMaintainer(factory, "custom-name", dir)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := m.Close(); err != nil {
					t.Error(err)
				}
			}()
			for range 2 {
				if _, err = m.Plan(context.Background(), testMaintenanceInput()); err != nil {
					t.Fatal(err)
				}
			}
			data, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			if err = json.Unmarshal(data, &got); err != nil {
				t.Fatal(err)
			}
			want := []string{"initialize"}
			for _, id := range []string{"1", "2"} {
				want = append(want, fmt.Sprintf("new ephemeral=%t", !tc.remove), "session/prompt "+id, "session/close "+id)
				if tc.remove {
					want = append(want, "session/delete "+id)
				}
			}
			if factory.builds != 1 || !slices.Equal(got, want) {
				t.Fatalf("builds=%d calls=%v want=%v", factory.builds, got, want)
			}
		})
	}
}

// TestMaintenancePeer runs as a separate stdio process. A failed delete must
// neither discard the plan nor cause the next operation to resume its thread.
func TestMaintenancePeer(t *testing.T) {
	path := os.Getenv("KNOWL_PEER_LOG")
	if path == "" {
		return
	}
	decoder, encoder := json.NewDecoder(os.Stdin), json.NewEncoder(os.Stdout)
	var methods []string
	count := 0
	for {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Session string `json:"sessionId"`
				Meta    struct {
					Codex struct {
						Ephemeral bool `json:"ephemeral"`
					} `json:"codex"`
				} `json:"_meta"`
			} `json:"params"`
		}
		if err := decoder.Decode(&req); err != nil {
			return
		}
		if req.ID == nil {
			continue
		}
		result := map[string]any{}
		response := map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result}
		id := req.Params.Session
		switch req.Method {
		case "initialize":
			caps := map[string]any{"close": map[string]any{}}
			if os.Getenv("KNOWL_PEER_KIND") == agentconfig.AgentTypeGenericACP {
				caps["delete"] = map[string]any{}
			}
			result["protocolVersion"] = 1
			result["agentCapabilities"] = map[string]any{"sessionCapabilities": caps}
			methods = append(methods, "initialize")
		case "session/new":
			count++
			result["sessionId"] = fmt.Sprint(count)
			methods = append(methods, fmt.Sprintf("new ephemeral=%t", req.Params.Meta.Codex.Ephemeral))
		case "session/prompt":
			methods = append(methods, req.Method+" "+id)
			content := map[string]any{"type": "text", "text": testSourcePlanJSON}
			update := struct {
				Kind    string         `json:"sessionUpdate"`
				Content map[string]any `json:"content"`
			}{"agent_message_chunk", content}
			if err := encoder.Encode(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": id, "update": update}}); err != nil {
				t.Fatal(err)
			}
			result["stopReason"] = "end_turn"
		case "session/close", "session/delete":
			methods = append(methods, req.Method+" "+id)
			if req.Method == "session/delete" {
				delete(response, "result")
				response["error"] = map[string]any{"code": -32603, "message": "delete refused"}
			}
		default:
			t.Fatalf("unexpected method %s", req.Method)
		}
		data, err := json.Marshal(methods)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		if err = encoder.Encode(response); err != nil {
			t.Fatal(err)
		}
	}
}
