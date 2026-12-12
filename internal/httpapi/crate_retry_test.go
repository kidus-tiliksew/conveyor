package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

func TestExplicitBaseRetryAfterRetarget(t *testing.T) {
	for _, tc := range []struct {
		base string
		join bool
	}{
		{"main", false},
		{"feature/wave", false},
		{"main", true},
	} {
		t.Run(fmt.Sprintf("%s/join=%t", tc.base, tc.join), func(t *testing.T) {
			st := store.NewMemory()
			ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
			crates := st.(store.CrateStore)
			crate, err := crates.CreateCrate(ctx, store.CrateInput{Name: "Wave", Branch: crateText("feature/wave")})
			if err != nil {
				t.Fatal(err)
			}
			server := NewServer(st)
			server.Workspace, server.Repos = "demo", []string{"api"}
			server.GenerateTaskTitle = func(context.Context, core.Task) (string, error) { return "Retry", nil }
			req := createTaskReq{Body: "retry", Repo: "api", BaseBranch: tc.base}
			if !tc.join {
				req.CrateID = crate.ID
			}
			first, err := server.createTaskRecord(ctx, req, "key", "mcp")
			if err != nil {
				t.Fatal(err)
			}
			bases := map[string]string{"api": "main"}
			if tc.join {
				if _, _, err := crates.JoinTaskCrate(ctx, first.Task.ID, crate.ID, bases); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := crates.UpdateCrate(ctx, crate.ID, store.CratePatch{BranchSet: true, Branch: crateText("feature/next"), RepoBases: bases}); err != nil {
				t.Fatal(err)
			}
			for _, legacy := range []bool{false, true} {
				if legacy {
					server.Store = legacyBaseStore{st}
				}
				retry, err := server.createTaskRecord(ctx, req, "key", "mcp")
				if err != nil || retry.Created || retry.Task.ID != first.Task.ID || retry.Task.BaseBranch != "feature/next" {
					t.Fatalf("legacy=%t retry=%+v err=%v", legacy, retry, err)
				}
				changed := req
				changed.BaseBranch = "feature/next"
				_, err = server.createTaskRecord(ctx, changed, "key", "mcp")
				var refused *taskCreateError
				if !errors.As(err, &refused) || refused.Status != http.StatusConflict {
					t.Fatalf("legacy=%t changed base: want conflict, got %v", legacy, err)
				}
			}
		})
	}
}

// Simulate the reference-only task.created payload before it included the base.
type legacyBaseStore struct{ store.Store }

func (s legacyBaseStore) ListCompactEvents(ctx context.Context, id string) ([]core.Event, error) {
	events, err := s.Store.ListCompactEvents(ctx, id)
	for i, event := range events {
		if event.Kind == "task.created" {
			var created store.TaskCreatedEvent
			if err := json.Unmarshal(event.Payload, &created); err != nil {
				return nil, err
			}
			created.BaseBranch = ""
			events[i].Payload = core.JSONPayload(created)
		}
	}
	return events, err
}
