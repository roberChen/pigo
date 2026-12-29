// Package logging is pigo's structured runtime logging: standard-library
// log/slog records written as one JSON object per line into a per-process
// directory (tasks/spec-subagent-dispatch-reliability.md §3.8).
//
// The design in one paragraph: every process gets its own directory
// <root>/p-<pid>-<startUnixNano>-r<reqSeq>/ holding owner.lock, owner.meta and
// rotating part-N.jsonl files. The directory is created 0700 and the files 0600;
// symbolic links are refused. The process holds a non-blocking owner lock for
// its lifetime (internal/processlock), so any other process can prove whether it
// is still alive without waiting and without trusting a timestamp. Logging is
// discard until Configure is called: an unconfigured process writes nothing and
// creates no directory. Each record is capped at 64 KiB, truncated at UTF-8
// boundaries with valid JSON, and its message and string attributes pass through
// internal/redact first. Nothing is written to stdout or stderr — user-facing
// diagnostics stay on diag.Diagf.
//
// Concurrency: a configured logger is a plain *slog.Logger over an immutable
// handler and one mutex-protected writer, so it is safe from any goroutine.
// Tests and concurrent work should prefer WithLogger/FromContext over mutating
// the process-wide configuration.
package logging
