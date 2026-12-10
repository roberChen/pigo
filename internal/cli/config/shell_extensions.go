// This file implements the session shell's harness-facing commands beyond the
// pigorc DSL: `vfs` (the read-only pigo:// tree), `sandbox` (what the shell does
// and does not restrict) and the agent-management subcommands the DSL's agent()
// delegates to. They exist because the session shell is meant to be a wrapper
// around the system *for the agent*: the agent reaches the harness's own world
// (built-in skills, agent definitions, the boundary it runs inside) through the
// same shell it runs commands in.
//
// What is not implemented says so. `sandbox` reports the boundary instead of
// pretending to enforce one, and the agent subcommands that need a running
// sub-agent registry report that they are not wired yet — a command that quietly
// does nothing is worse than one that says it cannot.
package config

import (
	"context"
	"fmt"
	"strings"

	"github.com/roberChen/pigo/internal/builtinskills"
	"github.com/roberChen/pigo/internal/sessionshell"
)

// vfsExtension reads the virtual tree pigo owns (`pigo://`).
type vfsExtension struct{}

func (vfsExtension) Name() string { return "vfs" }

func (vfsExtension) Run(ctx context.Context, inv sessionshell.Invocation) error {
	args := inv.Args[1:]
	if len(args) == 0 {
		fmt.Fprintln(inv.Stderr, vfsUsage)
		return sessionshell.Exit(2)
	}
	switch args[0] {
	case "cat":
		if len(args) != 2 {
			fmt.Fprintln(inv.Stderr, vfsUsage)
			return sessionshell.Exit(2)
		}
		data, err := builtinskills.ReadVirtual(args[1])
		if err != nil {
			fmt.Fprintln(inv.Stderr, "vfs:", err)
			return sessionshell.Exit(1)
		}
		_, _ = inv.Stdout.Write(data)
		return nil
	case "ls":
		dir := builtinskills.Scheme + builtinskills.VirtualRoot
		if len(args) == 2 {
			dir = args[1]
		} else if len(args) > 2 {
			fmt.Fprintln(inv.Stderr, vfsUsage)
			return sessionshell.Exit(2)
		}
		entries, err := builtinskills.ReadDirVirtual(dir)
		if err != nil {
			fmt.Fprintln(inv.Stderr, "vfs:", err)
			return sessionshell.Exit(1)
		}
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() {
				name += "/"
			}
			fmt.Fprintln(inv.Stdout, name)
		}
		return nil
	case "stat":
		if len(args) != 2 {
			fmt.Fprintln(inv.Stderr, vfsUsage)
			return sessionshell.Exit(2)
		}
		info, err := builtinskills.StatVirtual(args[1])
		if err != nil {
			fmt.Fprintln(inv.Stderr, "vfs:", err)
			return sessionshell.Exit(1)
		}
		fmt.Fprintf(inv.Stdout, "%s\t%d bytes\n", info.Name(), info.Size())
		return nil
	default:
		fmt.Fprintln(inv.Stderr, vfsUsage)
		return sessionshell.Exit(2)
	}
}

const vfsUsage = "vfs: usage: vfs cat <pigo://path> | vfs ls [pigo://dir] | vfs stat <pigo://path>"

// sandboxExtension reports the boundary the session shell runs inside.
type sandboxExtension struct{}

func (sandboxExtension) Name() string { return "sandbox" }

func (sandboxExtension) Run(ctx context.Context, inv sessionshell.Invocation) error {
	args := inv.Args[1:]
	action := "status"
	if len(args) > 0 {
		action = args[0]
	}
	if action != "status" {
		fmt.Fprintf(inv.Stderr, "sandbox: %q is not implemented: this session shell does not enforce path restrictions yet\n", action)
		return sessionshell.Exit(1)
	}
	fmt.Fprint(inv.Stdout, `session shell: no path restrictions are enforced
  - the in-process shell (builtins, redirections, pure-Go coreutils) runs with your privileges
  - external programs (git, go, npm, ...) run as real processes with your privileges
  - what gates side effects is admission control: directory trust, --approve, --allowed-tools
  - directory restrictions and a virtual-file policy are not implemented yet (see docs/sandboxing.md)
`)
	return nil
}

// agentExtension answers the agent subcommands the DSL does not define itself.
// It reads the session's live configuration store, so `agent list` shows what
// the session is configured with right now — including agents a command added a
// moment ago.
type agentExtension struct {
	store *SessionConfig
}

func (e *agentExtension) Name() string { return "__pigo_agent" }

func (e *agentExtension) Run(ctx context.Context, inv sessionshell.Invocation) error {
	args := inv.Args[1:]
	if len(args) == 0 {
		fmt.Fprintln(inv.Stderr, agentUsage)
		return sessionshell.Exit(2)
	}
	switch args[0] {
	case "list":
		agents := e.store.Pigorc().Agents
		if len(agents) == 0 {
			fmt.Fprintln(inv.Stdout, "no agents are defined in this session")
			return nil
		}
		for _, a := range agents {
			desc := a.Description
			if desc == "" {
				desc = "(no description)"
			}
			line := fmt.Sprintf("%s\t%s", a.Name, desc)
			if len(a.Tools) > 0 {
				line += "\ttools=" + strings.Join(a.Tools, ",")
			}
			if a.Model != "" {
				line += "\tmodel=" + a.Model
				// A definition may pin the gateway the id alone does not identify
				// (k3.1-pro exists on both Moonshot and Kimi Coding). Printing it
				// only when set keeps the common case short.
				if a.Provider != "" {
					line += " (" + a.Provider + ")"
				}
			} else if a.Provider != "" {
				line += "\tprovider=" + a.Provider + " (inherited model)"
			}
			fmt.Fprintln(inv.Stdout, line)
		}
		return nil
	case "run", "kill", "status":
		fmt.Fprintf(inv.Stderr, "agent %s: not implemented yet: managing a running sub-agent from the shell needs the sub-agent registry, which is not wired into the session shell\n", args[0])
		return sessionshell.Exit(1)
	default:
		fmt.Fprintln(inv.Stderr, agentUsage)
		return sessionshell.Exit(2)
	}
}

const agentUsage = "agent: usage: agent list | agent add <name> ... | agent hook <name> <event> --command CMD | agent remove <name>"
