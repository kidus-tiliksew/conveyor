package dispatch

import (
	"encoding/json"
	"strconv"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog"
	"github.com/kidus-tiliksew/conveyor/internal/queue"
	"github.com/kidus-tiliksew/conveyor/internal/queue/logqueue"
)

// testJob builds a queue job the way the runtime would hand it to a
// handler. The args types are plain structs, so marshalling cannot fail. The
// envelope's workspace is the one the arguments name, as for every job a
// producer enqueues; a refusal test sets another one on the returned job.
func testJob(args interface{ Kind() string }, id int64, attempt, maxAttempts int) queue.Job {
	encoded, err := json.Marshal(args)
	if err != nil {
		panic(err)
	}
	var named struct {
		WorkspaceID string `json:"workspace_id"`
	}
	if err := json.Unmarshal(encoded, &named); err != nil {
		panic(err)
	}
	return queue.Job{WorkspaceID: named.WorkspaceID, ID: strconv.FormatInt(id, 10), Kind: args.Kind(), Attempt: attempt, MaxAttempts: maxAttempts, Args: encoded}
}

// testRuntime builds the queue runtime the daemon would, with every
// registration bound and the store as its deadline source. adjust may rewrite a
// registration before it is bound, for tests that shorten a retry policy.
func testRuntime(t *testing.T, log eventlog.Store, d *Dispatcher, shutdown *ShutdownMarker, workspaces []string, configs map[string]*config.Config, adjust func(*queue.Registration)) (*logqueue.Runtime, error) {
	t.Helper()
	rescueAfter, err := QueueRescueThreshold(configs)
	if err != nil {
		return nil, err
	}
	runtime := logqueue.NewRuntime(log, logqueue.Options{
		Workspaces: workspaces, RescueStuckAfter: rescueAfter,
		Deadlines: StoreDeadlines(d.Store), WorkerID: "test", Logf: t.Logf,
	})
	for _, registration := range d.Registrations(shutdown) {
		if adjust != nil {
			adjust(&registration)
		}
		runtime.Register(registration)
	}
	return runtime, nil
}
