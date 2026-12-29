// This file implements the goal run-config regression: /goal dispatches
// sub-agents from the host's current session, never an empty SessionID.
package goal

import (
	"bufio"
	"io"
	"sync"
	"testing"

	"github.com/roberChen/pigo/internal/cli"
	"github.com/roberChen/pigo/internal/provider"
	"github.com/roberChen/pigo/internal/session"
	"github.com/roberChen/pigo/internal/trust"
)

type goalConfigHost struct {
	cli.Host
	header session.SessionHeader
}

func (h *goalConfigHost) Header() session.SessionHeader { return h.header }
func (h *goalConfigHost) Live() *cli.LiveConfig {
	return &cli.LiveConfig{Model: "m", ProviderName: "p"}
}
func (h *goalConfigHost) Creds() *provider.CredentialStore { return provider.NewCredentialStore(nil) }
func (h *goalConfigHost) Trust() *trust.Manager            { return nil }
func (h *goalConfigHost) Cwd() string                      { return "" }
func (h *goalConfigHost) Input() *bufio.Reader             { return nil }
func (h *goalConfigHost) ConfirmMu() *sync.Mutex           { return nil }

func TestGoalRunConfigSetsSessionID(t *testing.T) {
	host := &goalConfigHost{header: session.SessionHeader{ID: "goal-session-origin"}}
	cfg := goalRunConfig(host, nil, nil, io.Discard)
	if cfg.SessionID != "goal-session-origin" {
		t.Fatalf("goal RunConfig.SessionID = %q, want host session id", cfg.SessionID)
	}
}
