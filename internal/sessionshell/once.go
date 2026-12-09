// This file implements the stateless entry point: one command on a throwaway
// session shell. It is what a caller with no session to belong to uses — a test,
// an embedded SDK call, a one-shot script — and it is deliberately the same code
// path as a session run, so behaviour cannot drift between the two.
package sessionshell

import (
	"context"
	"fmt"
)

// RunOnce executes script on a temporary shell and returns its exit status. The
// shell is created with base and the command runs with run; nothing survives
// the call.
func RunOnce(ctx context.Context, script string, base Options, run RunOptions) int {
	sh, err := New(base)
	if err != nil {
		if w := run.Stderr; w != nil {
			fmt.Fprintf(w, "shell: %v\n", err)
		}
		return 1
	}
	defer sh.Close()
	return sh.Run(ctx, script, run)
}
