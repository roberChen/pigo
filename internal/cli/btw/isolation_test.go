// This file implements tests for the /btw ephemeral isolation view: a side
// thread gets its own background-job registry and cloned sub-agent tools, so
// the main session's jobs are invisible and side jobs never reach the main
// registry.
package btw

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agenttool"
	"github.com/roberChen/pigo/internal/runtime"
)

func TestSideViewClonesSubAgentToolsToPrivateJobs(t *testing.T) {
	mainJobs := runtime.NewSubAgentJobs()
	mainJobs.Start("task", "main job", "work", context.Background(), func(ctx context.Context, jobID string) (string, string, error) {
		return "main report", "main-child", nil
	})
	waitFor := func(cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if cond() {
				return
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatal("condition not reached")
	}
	waitFor(func() bool {
		list := mainJobs.List()
		if len(list) == 0 {
			return false
		}
		status, _, _, _, _ := list[0].Snapshot()
		return status != runtime.JobRunning
	})

	mainTask := runtime.NewTaskTool(nil, nil, mainJobs).WithResolve(func(runtime.SubAgentOverrides) (runtime.SubAgentSpec, error) {
		return runtime.SubAgentSpec{Name: "task", Jobs: mainJobs}, nil
	})
	base := agenttool.NewToolRegistry()
	if err := base.Register(mainTask); err != nil {
		t.Fatalf("register task: %v", err)
	}
	if err := base.Register(&runtime.TaskOutputTool{Jobs: mainJobs}); err != nil {
		t.Fatalf("register task_output: %v", err)
	}
	if err := base.Register(&runtime.SessionLogTool{Jobs: mainJobs, SessionDir: t.TempDir()}); err != nil {
		t.Fatalf("register session_log: %v", err)
	}

	view := newSideView(base)
	defer view.shutdown()

	// The cloned task tool and its resolver both point at the private registry.
	gotTask, ok := view.registry.Get("task")
	if !ok {
		t.Fatal("side view missing task tool")
	}
	st := gotTask.(*runtime.SubAgentTool)
	if st.Spec().Jobs == mainJobs {
		t.Fatal("side view task tool still points at the main job registry")
	}
	if st.Spec().Jobs != view.jobs {
		t.Fatal("side view task tool does not point at the side registry")
	}
	if st.Spec().Resolve == nil {
		t.Fatal("side view task tool lost its resolver")
	}
	resolved, err := st.Spec().Resolve(runtime.SubAgentOverrides{})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if resolved.Jobs == mainJobs || resolved.Jobs != view.jobs {
		t.Fatal("side task resolver leaked the main job registry")
	}

	// task_output on the side view lists nothing and rejects the main job id.
	gotOut, ok := view.registry.Get("task_output")
	if !ok {
		t.Fatal("side view missing task_output tool")
	}
	out := gotOut.(*runtime.TaskOutputTool)
	if out.Jobs == mainJobs || out.Jobs != view.jobs {
		t.Fatal("side view task_output does not point at the private registry")
	}
	if _, err := out.Execute(context.Background(), "call-1", json.RawMessage(`{}`), nil); err == nil {
		t.Fatal("side task_output listed the main session's job")
	}
	if _, err := out.Execute(context.Background(), "call-2", json.RawMessage(`{"job_id":"job-1"}`), nil); err == nil {
		t.Fatal("side task_output read the main session's job by id")
	}

	gotLog, ok := view.registry.Get("session_log")
	if !ok {
		t.Fatal("side view missing session_log tool")
	}
	logTool := gotLog.(*runtime.SessionLogTool)
	if logTool.Jobs == mainJobs || logTool.Jobs != view.jobs {
		t.Fatal("side session_log does not point at the private registry")
	}

	if len(mainJobs.List()) != 1 {
		t.Fatalf("main job registry mutated by side view: %d jobs", len(mainJobs.List()))
	}
}
