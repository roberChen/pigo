// This file implements declarative skills (US-028, #45): a skill is a markdown
// file with a YAML frontmatter block (mirrors SKILL.md) that names a reusable
// capability. Loading a skill parses its metadata (name, description, optional
// tool allow-list and model) and its markdown body (the skill's system prompt),
// then materializes it as a sub-agent tool — so invoking a skill runs its body
// as the system prompt of a child agent loop, reusing the SubAgentTool
// abstraction rather than introducing a second execution path. Each skill's
// description is surfaced in the parent's capability list so the model can
// choose to delegate to it.
package runtime

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/builtinskills"
	"github.com/roberChen/pigo/internal/diag"
	"gopkg.in/yaml.v3"
)

// SkillFrontmatter is the YAML metadata block at the head of a skill file.
type SkillFrontmatter struct {
	// Name is the skill identifier; it becomes the spawnable tool name. When
	// omitted it defaults to the file's base name (without extension).
	Name string `yaml:"name"`
	// Description tells the model what the skill does and when to use it. It is
	// injected into the capability list, so it should be action-oriented.
	Description string `yaml:"description"`
	// AllowedTools optionally restricts the tools the skill's sub-agent may use,
	// by tool name. Empty means "inherit the provided tool set as-is". Real
	// Claude Code skills write this either as a YAML list or as a single
	// scalar string (e.g. "Bash(foo:*), Read"), so it tolerates both forms.
	AllowedTools stringList `yaml:"allowed-tools"`
	// Model optionally pins the skill to a specific model; empty inherits.
	Model string `yaml:"model"`
	// DisableModelInvocation, when true, keeps the skill out of the system
	// prompt's <available_skills> list so the model cannot auto-invoke it; it
	// remains reachable only via its explicit "/name" slash command (mirrors pi's
	// disable-model-invocation frontmatter key). Defaults to false.
	DisableModelInvocation bool `yaml:"disable-model-invocation"`
}

// Agent Skills spec limits (mirrors pi/agentskills.io): a skill name is a short
// slug and a description is a single sentence, both bounded so they stay cheap
// to inject into the system prompt.
const (
	maxSkillNameLength        = 64
	maxSkillDescriptionLength = 1024
)

// skillNamePattern matches a valid skill name per the Agent Skills spec:
// lowercase ASCII letters, digits, and hyphens only.
var skillNamePattern = regexp.MustCompile(`^[a-z0-9-]+$`)

// validateSkillName reports why name violates the Agent Skills spec, or nil
// when it is valid: lowercase a-z/0-9/hyphen only, at most maxSkillNameLength
// characters, and no leading, trailing, or consecutive hyphens.
func validateSkillName(name string) error {
	if len(name) > maxSkillNameLength {
		return fmt.Errorf("name exceeds %d characters (%d)", maxSkillNameLength, len(name))
	}
	if !skillNamePattern.MatchString(name) {
		return fmt.Errorf("name %q contains invalid characters (allowed: lowercase a-z, 0-9, hyphen)", name)
	}
	if strings.HasPrefix(name, "-") || strings.HasSuffix(name, "-") {
		return fmt.Errorf("name %q must not start or end with a hyphen", name)
	}
	if strings.Contains(name, "--") {
		return fmt.Errorf("name %q must not contain consecutive hyphens", name)
	}
	return nil
}

// validateSkillDescription reports why description violates the spec, or nil
// when it is valid: non-empty and at most maxSkillDescriptionLength characters.
func validateSkillDescription(description string) error {
	if strings.TrimSpace(description) == "" {
		return errors.New("frontmatter missing required 'description'")
	}
	if len(description) > maxSkillDescriptionLength {
		return fmt.Errorf("description exceeds %d characters (%d)", maxSkillDescriptionLength, len(description))
	}
	return nil
}

// stringList is a []string that unmarshals from either a YAML sequence
// (- a\n- b) or a single scalar. A scalar is split on commas so the common
// Claude Code form `allowed-tools: Bash(foo:*), Read` parses into two entries.
// This tolerance matters: a strict []string field rejects the scalar form and,
// because LoadSkillsDir aborts on the first parse error, one such skill would
// hide every other skill in the directory.
type stringList []string

// UnmarshalYAML accepts a scalar or a sequence node.
func (l *stringList) UnmarshalYAML(node *yaml.Node) error {
	switch node.Kind {
	case yaml.ScalarNode:
		var s string
		if err := node.Decode(&s); err != nil {
			return err
		}
		parts := strings.Split(s, ",")
		out := make([]string, 0, len(parts))
		for _, p := range parts {
			if t := strings.TrimSpace(p); t != "" {
				out = append(out, t)
			}
		}
		*l = out
		return nil
	case yaml.SequenceNode:
		var ss []string
		if err := node.Decode(&ss); err != nil {
			return err
		}
		*l = ss
		return nil
	default:
		// An empty/null node leaves the list nil (no restriction).
		return nil
	}
}

// Skill is a parsed skill file: its metadata plus the markdown body that serves
// as the sub-agent's system prompt.
type Skill struct {
	Frontmatter SkillFrontmatter
	// Body is the markdown after the frontmatter block — the skill's instructions,
	// used as the child agent's system prompt.
	Body string
	// Path is the source file, retained for diagnostics.
	Path string
}

// ParseSkill parses a skill's raw file content into a Skill. The file must open
// with a YAML frontmatter block delimited by lines containing only "---"; the
// remainder is the markdown body. A missing or malformed frontmatter block is
// an error, since name/description drive discovery.
func ParseSkill(path string, content []byte) (*Skill, error) {
	fm, body, err := splitFrontmatter(content)
	if err != nil {
		return nil, fmt.Errorf("skill %s: %w", path, err)
	}
	var meta SkillFrontmatter
	if err := yaml.Unmarshal(fm, &meta); err != nil {
		return nil, fmt.Errorf("skill %s: parse frontmatter: %w", path, err)
	}
	if meta.Name == "" {
		base := filepath.Base(path)
		meta.Name = strings.TrimSuffix(base, filepath.Ext(base))
	}
	if err := validateSkillName(meta.Name); err != nil {
		return nil, fmt.Errorf("skill %s: %w", path, err)
	}
	if err := validateSkillDescription(meta.Description); err != nil {
		return nil, fmt.Errorf("skill %s: %w", path, err)
	}
	return &Skill{Frontmatter: meta, Body: strings.TrimSpace(string(body)), Path: path}, nil
}

// splitFrontmatter separates a leading "---"-delimited YAML block from the rest
// of the document. It returns the frontmatter bytes (without the fences) and
// the remaining body. It errors if the document does not open with a fence or
// the closing fence is missing.
func splitFrontmatter(content []byte) (frontmatter, body []byte, err error) {
	text := string(content)
	// Tolerate a UTF-8 BOM and leading blank lines before the opening fence.
	text = strings.TrimPrefix(text, "\ufeff")
	trimmed := strings.TrimLeft(text, "\r\n")
	if !strings.HasPrefix(trimmed, "---") {
		return nil, nil, fmt.Errorf("missing YAML frontmatter (file must start with '---')")
	}
	lines := strings.Split(trimmed, "\n")
	// lines[0] is the opening fence. Find the closing fence.
	var fmLines []string
	closeIdx := -1
	for i := 1; i < len(lines); i++ {
		if strings.TrimRight(lines[i], "\r") == "---" {
			closeIdx = i
			break
		}
		fmLines = append(fmLines, lines[i])
	}
	if closeIdx == -1 {
		return nil, nil, fmt.Errorf("unterminated YAML frontmatter (missing closing '---')")
	}
	bodyLines := lines[closeIdx+1:]
	return []byte(strings.Join(fmLines, "\n")), []byte(strings.Join(bodyLines, "\n")), nil
}

// LoadSkillsDir loads every "*.md" skill file in dir (non-recursively) plus any
// "<name>/SKILL.md" nested layout (mirrors the SKILL.md convention). It returns the
// parsed skills sorted by name. A missing directory yields no skills and no
// error (skills are optional).
//
// A malformed skill file does NOT abort the load: the file is skipped and its
// error accumulated, so one bad skill cannot hide every other skill in the
// directory (a real ~/.agents/skills holds 100+ skills authored to varying
// conventions). The successfully parsed skills are always returned; the error,
// when non-nil, joins every skip reason for the caller to surface as a
// non-fatal warning.
func LoadSkillsDir(dir string) ([]*Skill, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read skills dir %s: %w", dir, err)
	}
	var skills []*Skill
	var errs []error
	for _, e := range entries {
		var path string
		switch {
		case e.IsDir():
			// Nested layout: <dir>/<name>/SKILL.md.
			candidate := filepath.Join(dir, e.Name(), "SKILL.md")
			if _, statErr := os.Stat(candidate); statErr != nil {
				continue
			}
			path = candidate
		case strings.EqualFold(filepath.Ext(e.Name()), ".md"):
			path = filepath.Join(dir, e.Name())
		default:
			continue
		}
		content, readErr := os.ReadFile(path)
		if readErr != nil {
			errs = append(errs, fmt.Errorf("read skill %s: %w", path, readErr))
			continue
		}
		skill, parseErr := ParseSkill(path, content)
		if parseErr != nil {
			errs = append(errs, parseErr)
			continue
		}
		skills = append(skills, skill)
	}
	sort.Slice(skills, func(i, j int) bool {
		return skills[i].Frontmatter.Name < skills[j].Frontmatter.Name
	})
	return skills, errors.Join(errs...)
}

// LoadBuiltinSkills parses the skills compiled into the binary. Their Path is a
// `pigo://skills/<name>/SKILL.md` address rather than a disk path, so the
// system prompt advertises a location the read tool resolves out of the embedded
// tree; nothing is installed on disk.
//
// A malformed built-in is skipped and reported, matching LoadSkillsDir: shipping
// one bad skill must not hide the rest.
func LoadBuiltinSkills() ([]*Skill, error) {
	var skills []*Skill
	var errs []error
	for _, name := range builtinskills.BuiltinSkillNames() {
		loc := builtinskills.VirtualPath(name, "SKILL.md")
		content, err := builtinskills.ReadVirtual(loc)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		skill, parseErr := ParseSkill(loc, content)
		if parseErr != nil {
			errs = append(errs, parseErr)
			continue
		}
		skills = append(skills, skill)
	}
	sort.Slice(skills, func(i, j int) bool {
		return skills[i].Frontmatter.Name < skills[j].Frontmatter.Name
	})
	return skills, errors.Join(errs...)
}

// MergeSkills combines built-in and on-disk skills. A disk skill whose name matches
// a built-in one is only used when the name appears in overrides: an allowed copy
// shadows the built-in (that is how a shipped skill is customised), while an
// unlisted copy is dropped and returned in ignored.
//
// The allow-list is not friction for its own sake. Older pigo versions copied their
// built-in skills into the user's skills directory, so on an upgraded install those
// stale copies would otherwise replace the new built-ins — silently, permanently,
// and invisibly in /skill. A name in overrides says "yes, use MY copy of this one".
// Both results are sorted by name so the prompt listing is stable.
func MergeSkills(builtin, disk []*Skill, overrides []string) (merged, ignored []*Skill) {
	allowed := make(map[string]bool, len(overrides))
	for _, name := range overrides {
		if name = strings.ToLower(strings.TrimSpace(name)); name != "" {
			allowed[name] = true
		}
	}
	byName := make(map[string]*Skill, len(builtin)+len(disk))
	order := make([]string, 0, len(builtin)+len(disk))
	builtinNames := make(map[string]bool, len(builtin))
	add := func(s *Skill) {
		if s == nil {
			return
		}
		name := s.Frontmatter.Name
		if _, seen := byName[name]; !seen {
			order = append(order, name)
		}
		byName[name] = s
	}
	for _, s := range builtin {
		if s != nil {
			builtinNames[s.Frontmatter.Name] = true
		}
		add(s)
	}
	for _, s := range disk {
		if s == nil {
			continue
		}
		if builtinNames[s.Frontmatter.Name] && !allowed[s.Frontmatter.Name] {
			ignored = append(ignored, s)
			continue
		}
		add(s) // an allowed disk skill wins: it is added later
	}
	merged = make([]*Skill, 0, len(order))
	for _, name := range order {
		merged = append(merged, byName[name])
	}
	sort.Slice(merged, func(i, j int) bool {
		return merged[i].Frontmatter.Name < merged[j].Frontmatter.Name
	})
	sort.Slice(ignored, func(i, j int) bool {
		return ignored[i].Frontmatter.Name < ignored[j].Frontmatter.Name
	})
	return merged, ignored
}

// SubAgentSpec turns a skill into a sub-agent spec: the skill body becomes the
// child's system prompt, the description is surfaced to the model, and the tool
// set is the provided tools filtered by AllowedTools (when set). newRunConfig
// builds each child run's configuration; it receives the resolved tool set so
// the caller can wire a matching registry.
func (s *Skill) SubAgentSpec(tools []agentcore.AgentTool, newRunConfig func(tools []agentcore.AgentTool) RunConfig) SubAgentSpec {
	resolved := filterToolsByName(tools, s.Frontmatter.AllowedTools)
	return SubAgentSpec{
		Name:         s.Frontmatter.Name,
		Description:  s.Frontmatter.Description,
		SystemPrompt: s.Body,
		Tools:        resolved,
		NewRunConfig: func() RunConfig { return newRunConfig(resolved) },
	}
}

// SkillTool materializes a skill as an invocable sub-agent tool.
func (s *Skill) SkillTool(tools []agentcore.AgentTool, newRunConfig func(tools []agentcore.AgentTool) RunConfig) *SubAgentTool {
	return NewSubAgentTool(s.SubAgentSpec(tools, newRunConfig))
}

// ExpandArgs expands the skill body against already-tokenized arguments. It is
// the path the TUI's skill chips use: the /skill form collects one value per
// SkillParam and passes the tokens straight to the template engine.
func (s *Skill) ExpandArgs(args []string) string {
	return ExpandTemplate(s.Body, args)
}

// SlashCommand builds the prompt command for this skill: its instructions (the
// markdown body) expanded with any arguments. /skill <name> uses it for the
// REPL's immediate invocation, and the TUI's selected-skills chips expand the
// body through ExpandArgs, so both paths produce the same text. It is a prompt
// command (not an action): the expanded text is fed to the agent loop as the
// next user turn.
func (s *Skill) SlashCommand() SlashCommand {
	return SlashCommand{
		Name:        s.Frontmatter.Name,
		Description: s.Frontmatter.Description,
		Source:      SourceUser,
		Expand: func(args string) string {
			tokens, err := SplitArgs(args)
			if err != nil {
				// An unparseable argument string (e.g. an unterminated quote)
				// stays usable as one literal token.
				if strings.TrimSpace(args) == "" {
					return s.ExpandArgs(nil)
				}
				tokens = []string{args}
			}
			return s.ExpandArgs(tokens)
		},
	}
}

// FormatSkillsForPrompt renders the visible skills as an <available_skills>
// XML block for injection into the system prompt (mirrors pi's
// formatSkillsForPrompt). It implements progressive disclosure: only each
// skill's name, description, and location (the absolute SKILL.md path) are
// listed, so the model can read the file on demand rather than carrying every
// skill body in context.
//
// Skills with DisableModelInvocation == true are excluded (they remain
// reachable only via their explicit "/name" slash command). When no visible
// skill remains, it returns the empty string so callers can append
// unconditionally without altering a skill-free prompt.
func FormatSkillsForPrompt(skills []*Skill) string {
	visible := make([]*Skill, 0, len(skills))
	for _, s := range skills {
		if s != nil && !s.Frontmatter.DisableModelInvocation {
			visible = append(visible, s)
		}
	}
	if len(visible) == 0 {
		return ""
	}
	lines := []string{
		"\n\nThe following skills provide specialized instructions for specific tasks.",
		"Use the read tool to load a skill's file when the task matches its description.",
		"When a skill file references a relative path, resolve it against the skill directory (parent of SKILL.md / dirname of the path) and use that absolute path in tool commands.",
		"",
		"<available_skills>",
	}
	for _, s := range visible {
		lines = append(lines,
			"  <skill>",
			"    <name>"+escapeXML(s.Frontmatter.Name)+"</name>",
			"    <description>"+escapeXML(s.Frontmatter.Description)+"</description>",
			"    <location>"+escapeXML(skillLocation(s.Path))+"</location>",
			"  </skill>",
		)
	}
	lines = append(lines, "</available_skills>")
	return strings.Join(lines, "\n")
}

// skillLocation returns the absolute path to a skill file so the model can load
// it with the read tool regardless of the working directory. It falls back to
// the original path if resolution fails.
func skillLocation(path string) string {
	// A built-in skill's location is a pigo:// address the read tool resolves out
	// of the binary. It must survive verbatim: filepath.Abs would mangle it into
	// "<cwd>/pigo:/skills/...", a path that exists nowhere.
	if builtinskills.IsVirtual(path) {
		return path
	}
	if abs, err := filepath.Abs(path); err == nil {
		return abs
	}
	return path
}

// SkillIndexMode selects how model-invocable skills are advertised in the
// system prompt. The default ("compact") keeps the per-request fixed cost low
// while still giving the model enough signal to decide which skill to read;
// "full" preserves the original XML block, and "names" lists names only.
type SkillIndexMode string

const (
	// SkillIndexCompact lists each skill as one line: name, a short one-sentence
	// summary of its description, and its file location.
	SkillIndexCompact SkillIndexMode = "compact"
	// SkillIndexNames lists each skill by name and location only.
	SkillIndexNames SkillIndexMode = "names"
	// SkillIndexFull renders the original <available_skills> XML block with the
	// complete description of every skill.
	SkillIndexFull SkillIndexMode = "full"
)

// SkillIndexOptions configures FormatSkillsIndex. The zero value means compact
// with DefaultSkillSummaryBytes.
type SkillIndexOptions struct {
	Mode SkillIndexMode
}

// DefaultSkillSummaryBytes bounds the one-sentence summary printed per skill in
// the compact index. 160 bytes is roughly one line (~40 tokens); descriptions
// are truncated on a sentence or word boundary with an ellipsis.
const DefaultSkillSummaryBytes = 160

// ParseSkillIndexMode normalizes a configured mode name. Empty and unknown
// values fall back to compact so a typo cannot silently disable the saving.
func ParseSkillIndexMode(s string) SkillIndexMode {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case string(SkillIndexNames):
		return SkillIndexNames
	case string(SkillIndexFull):
		return SkillIndexFull
	default:
		if strings.ToLower(strings.TrimSpace(s)) != string(SkillIndexCompact) {
			diag.Diagf("skills.index: unknown mode %q; using compact", s)
		}
		return SkillIndexCompact
	}
}

// visibleSkills returns the model-invocable skills in their existing order.
func visibleSkills(skills []*Skill) []*Skill {
	visible := make([]*Skill, 0, len(skills))
	for _, s := range skills {
		if s != nil && !s.Frontmatter.DisableModelInvocation {
			visible = append(visible, s)
		}
	}
	return visible
}

// SummarizeSkillDescription shortens a skill description to at most maxBytes
// UTF-8 bytes (including the ellipsis). It prefers the first complete sentence
// (keeping its punctuation), extends to a second sentence when the first is very
// short, and otherwise cuts on a word boundary with an ellipsis. The result is
// always valid UTF-8 and never exceeds maxBytes.
func SummarizeSkillDescription(desc string, maxBytes int) string {
	desc = strings.Join(strings.Fields(desc), " ")
	if maxBytes <= 0 {
		maxBytes = DefaultSkillSummaryBytes
	}
	if len(desc) <= maxBytes {
		return desc
	}
	// Try sentence boundaries first: a complete first sentence is the most
	// readable summary, and most skill descriptions start with one.
	if sentence, rest, ok := firstSentence(desc); ok && len(sentence) <= maxBytes {
		if len(sentence) < maxBytes/4 && rest != "" {
			// A very short first sentence ("Use it.") says little on its own.
			// Prefer two sentences; if they do not fit, fall through to a plain
			// truncation of the full description rather than returning the stub.
			if next, _, ok2 := firstSentence(rest); ok2 && len(sentence)+1+len(next) <= maxBytes {
				return sentence + " " + next
			}
		} else {
			return sentence
		}
	}
	return truncateWithEllipsis(desc, maxBytes)
}

// firstSentence splits s at the first sentence-ending punctuation that is
// followed by whitespace or end of string. The returned sentence includes its
// terminator; rest is the trimmed remainder.
func firstSentence(s string) (string, string, bool) {
	for i, r := range s {
		switch r {
		case '.', '!', '?', '。', '！', '？':
			next := i + utf8.RuneLen(r)
			if next >= len(s) {
				return strings.TrimSpace(s[:next]), "", true
			}
			if r == '。' || r == '！' || r == '？' || isSpaceByte(s[next]) {
				return strings.TrimSpace(s[:next]), strings.TrimSpace(s[next:]), true
			}
		}
	}
	return "", "", false
}

// truncateWithEllipsis cuts s so the result is at most maxBytes, reserving room
// for the ellipsis and preferring a word boundary.
func truncateWithEllipsis(s string, maxBytes int) string {
	const ellipsis = "…" // 3 bytes
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	if maxBytes <= len(ellipsis) {
		return truncateRuneBytes(s, maxBytes)
	}
	prefix := truncateRuneBytes(s, maxBytes-len(ellipsis))
	prefix = strings.TrimRight(prefix, " \t\n")
	if i := strings.LastIndexByte(prefix, ' '); i > len(prefix)/2 {
		prefix = prefix[:i]
	}
	prefix = strings.TrimRight(prefix, ".,;:!?。，；：！？")
	return prefix + ellipsis
}

func isSpaceByte(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}

// FormatSkillsIndex advertises model-invocable skills using the configured
// index mode. Empty or disabled skill sets return "".
func FormatSkillsIndex(skills []*Skill, opts SkillIndexOptions) string {
	mode := opts.Mode
	if mode == "" {
		mode = SkillIndexCompact
	}
	if mode == SkillIndexFull {
		return FormatSkillsForPrompt(skills)
	}
	visible := visibleSkills(skills)
	if len(visible) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\n<available_skills>\n")
	b.WriteString("Skills provide specialized instructions for specific tasks. When a skill matches the task, read its file with the read tool before acting; resolve relative paths in a skill against the skill directory (parent of SKILL.md).\n")
	for _, s := range visible {
		b.WriteString("- ")
		b.WriteString(escapeXML(s.Frontmatter.Name))
		if mode != SkillIndexNames {
			if summary := SummarizeSkillDescription(s.Frontmatter.Description, DefaultSkillSummaryBytes); summary != "" {
				b.WriteString(": ")
				b.WriteString(escapeXML(summary))
			}
		}
		b.WriteString(" (")
		b.WriteString(escapeXML(skillLocation(s.Path)))
		b.WriteString(")\n")
	}
	b.WriteString("</available_skills>")
	return b.String()
}

// escapeXML escapes the five XML special characters so a skill's name or
// description cannot break the surrounding markup.
func escapeXML(s string) string {
	r := strings.NewReplacer(
		"&", "&amp;",
		"<", "&lt;",
		">", "&gt;",
		`"`, "&quot;",
		"'", "&apos;",
	)
	return r.Replace(s)
}

// filterToolsByName keeps only tools whose Name is in allow. An empty allow
// list means "no restriction" and returns the input unchanged.
func filterToolsByName(tools []agentcore.AgentTool, allow []string) []agentcore.AgentTool {
	if len(allow) == 0 {
		return tools
	}
	set := make(map[string]bool, len(allow))
	for _, n := range allow {
		set[n] = true
	}
	out := make([]agentcore.AgentTool, 0, len(tools))
	for _, t := range tools {
		if set[t.Name()] {
			out = append(out, t)
		}
	}
	return out
}
