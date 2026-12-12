package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/omacom/omarchy-maclab/internal/api"
)

func TestMCPDisplayAndExecDisplayForwarding(t *testing.T) {
	var gotDisplay api.DisplayArgs
	var gotExec api.ExecArgs
	c := labAt(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /api/devices/m4-max/display":
			if err := json.NewDecoder(r.Body).Decode(&gotDisplay); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			on := gotDisplay.Mode == api.DisplayOn
			json.NewEncoder(w).Encode(api.DisplayResult{Mode: gotDisplay.Mode, DisplayOn: &on, IdleOffSec: 300})
		case "POST /api/devices/m4-max/exec":
			if err := json.NewDecoder(r.Body).Decode(&gotExec); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			json.NewEncoder(w).Encode(api.ExecResult{ExitCode: 0, Stdout: "ok\n", Via: "agent"})
		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusBadRequest)
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st, ct := mcp.NewInMemoryTransports()
	if _, err := newMCP(c).Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "lab_display",
		Arguments: map[string]any{"device": "m4-max", "mode": "on"},
	})
	if err != nil || res.IsError {
		t.Fatalf("lab_display: err=%v res=%+v", err, res)
	}
	if gotDisplay.Mode != api.DisplayOn {
		t.Fatalf("lab_display sent mode=%q, want on", gotDisplay.Mode)
	}

	res, err = session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "lab_exec",
		Arguments: map[string]any{"device": "m4-max", "command": "hyprctl monitors", "display": "on"},
	})
	if err != nil || res.IsError {
		t.Fatalf("lab_exec: err=%v res=%+v", err, res)
	}
	if gotExec.Display != api.DisplayOn || !strings.Contains(gotExec.Command, "hyprctl") {
		t.Fatalf("lab_exec sent %+v", gotExec)
	}
}
