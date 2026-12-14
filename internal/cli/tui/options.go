package tui

// This file defines the TUI's own construction input (spec-tui-host-split §8 P3
// 3a0): everything about the *run* — model, provider, tools, prompts, skills,
// plugins, MCP, hooks, reloader — moved to agenthost.Spec, because the host owns
// the session. What is left here is what a full-screen front-end alone decides:
// the version the banner shows and the text the composer starts with.

// Options carries the presentation options of the TUI into Run.
type Options struct {
	// Version is the running build version (main.version), shown in the startup
	// banner. Empty or "dev"/"unknown" renders as-is with no update hint.
	Version string
	// InitialInput, when non-empty, pre-fills the composer on launch instead of
	// submitting it. cmd/pigo uses it for --image: the references land in the
	// editor so the user adds the question around them.
	InitialInput string
}
