// Command subagent_rpc is the real `pigo --subagent-rpc` server used by the
// process-isolation session tests. It imports the production handler so the test
// exercises the actual RPC loop, provider resolution seam, compaction wiring and
// child session persistence path.
package main

import (
	"context"
	"os"

	"github.com/roberChen/pigo/internal/cli/headless"
)

func main() {
	os.Exit(headless.RunSubAgentRPC(context.Background(), os.Stdin, os.Stdout, os.Stderr))
}
