// This file defines the central provider registry (US-001): a single source of
// truth for every built-in provider's metadata — its name, the environment
// variables that carry its API key (in precedence order), its default base URL,
// wire protocol, auth scheme, any extra headers, and provider-specific base-URL
// override env vars.
//
// The registry is deliberately additive and self-contained: later nodes wire
// auth resolution (auth.go), the --provider flag (main.go), base_url overrides,
// and per-provider construction (providers.go) to READ from it. This node only
// introduces the data + a lookup, so it does not change existing behavior.
//
// Data source: the PRD "Technical Considerations" table
// (tasks/prd-provider-env-parity.md), derived from pi's env-api-keys.ts and the
// per-provider *.models.ts files.
//
// Security: the registry holds only env var NAMES, never secret values. Keys are
// resolved from the environment at request time (see auth.go) and never logged.
package provider

import (
	"errors"
	"fmt"
	"strings"
	"sync"
)

// ProviderSpec is the metadata describing one built-in provider. It is the
// single source of truth consumed by auth resolution, the --provider flag,
// base_url override handling, and per-provider wiring.
type ProviderSpec struct {
	// Name is the canonical provider name (e.g. "deepseek", "zai-coding-cn").
	Name string
	// EnvVars lists the environment variables checked (in precedence order) for
	// this provider's API key. The first non-empty value wins.
	EnvVars []string
	// DefaultBaseURL is the provider's default API endpoint. It may be a template
	// (containing placeholders like {region}) for providers whose endpoint is
	// composed from additional parameters (Bedrock, Vertex, Cloudflare, Azure).
	DefaultBaseURL string
	// Protocol is the wire protocol the provider speaks: "openai" (OpenAI Chat
	// Completions) or "anthropic" (Anthropic Messages).
	Protocol string
	// AuthScheme names how credentials are attached: "bearer", "x-api-key",
	// "aws", "azure", or "special".
	AuthScheme string
	// ExtraHeaders are provider-specific headers attached to every request (may
	// be nil).
	ExtraHeaders map[string]string
	// BaseURLEnvVars lists provider-specific base-URL override environment
	// variables (e.g. AZURE_OPENAI_BASE_URL), in precedence order. May be empty;
	// the generic <PROVIDER>_BASE_URL convention is handled by callers.
	BaseURLEnvVars []string
	// ThinkingDialect names how an anthropic-protocol provider takes the
	// reasoning switch. Empty means the Anthropic Messages shape
	// ({"type":"enabled","budget_tokens":N}); ThinkingDialectEffort means the
	// OpenAI-derived shape some Anthropic-compatible gateways copied
	// ({"type":"adaptive"} + output_config.effort). Sending the wrong one is a
	// hard 400 — MiniMax rejects budget_tokens outright.
	ThinkingDialect string
}

// Protocol values.
const (
	ProtocolOpenAI    = "openai"
	ProtocolAnthropic = "anthropic"
)

// ThinkingReasoningDialect values. The zero value is the Anthropic Messages
// shape, so specs that do not name a dialect need no change.
const (
	// ThinkingDialectBudget is the Anthropic Messages extended-thinking shape:
	// thinking.type="enabled" with a token budget. Zero value.
	ThinkingDialectBudget = ""
	// ThinkingDialectEffort is the shape Anthropic-compatible gateways derived
	// from OpenAI's reasoning_effort: thinking.type="adaptive" plus
	// output_config.effort. MiniMax is the one built-in using it.
	ThinkingDialectEffort = "effort"
)

// AuthScheme values.
const (
	AuthBearer  = "bearer"
	AuthXAPIKey = "x-api-key"
	AuthAWS     = "aws"
	AuthAzure   = "azure"
	AuthSpecial = "special"
)

// providerRegistry is the ordered list of all built-in provider specs. Order is
// stable so callers that enumerate providers (e.g. --help) get a deterministic
// list. LookupProviderSpec indexes it by name.
var providerRegistry = []ProviderSpec{
	{
		Name:           "anthropic",
		EnvVars:        []string{"ANTHROPIC_OAUTH_TOKEN", "ANTHROPIC_API_KEY", "CLAUDE_API_KEY"},
		DefaultBaseURL: anthropicBaseURL, // https://api.anthropic.com/v1
		Protocol:       ProtocolAnthropic,
		AuthScheme:     AuthXAPIKey,
	},
	{
		Name:           "openai",
		EnvVars:        []string{"OPENAI_API_KEY"},
		DefaultBaseURL: "https://api.openai.com/v1",
		Protocol:       ProtocolOpenAI,
		AuthScheme:     AuthBearer,
	},
	{
		Name:           "ant-ling",
		EnvVars:        []string{"ANT_LING_API_KEY"},
		DefaultBaseURL: "https://api.ant-ling.com/v1",
		Protocol:       ProtocolOpenAI,
		AuthScheme:     AuthBearer,
	},
	{
		Name:           "deepseek",
		EnvVars:        []string{"DEEPSEEK_API_KEY"},
		DefaultBaseURL: "https://api.deepseek.com",
		Protocol:       ProtocolOpenAIResponses,
		AuthScheme:     AuthBearer,
	},
	{
		Name:           "nvidia",
		EnvVars:        []string{"NVIDIA_API_KEY", "NVIDIA_NIM_API_KEY"},
		DefaultBaseURL: nvidiaBaseURL, // https://integrate.api.nvidia.com/v1
		Protocol:       ProtocolOpenAI,
		AuthScheme:     AuthBearer,
	},
	{
		Name:           "google",
		EnvVars:        []string{"GEMINI_API_KEY", "GOOGLE_API_KEY"},
		DefaultBaseURL: "https://generativelanguage.googleapis.com/v1beta",
		Protocol:       ProtocolOpenAI,
		AuthScheme:     AuthBearer,
	},
	{
		Name:           "groq",
		EnvVars:        []string{"GROQ_API_KEY"},
		DefaultBaseURL: "https://api.groq.com/openai/v1",
		Protocol:       ProtocolOpenAI,
		AuthScheme:     AuthBearer,
	},
	{
		Name:           "cerebras",
		EnvVars:        []string{"CEREBRAS_API_KEY"},
		DefaultBaseURL: "https://api.cerebras.ai/v1",
		Protocol:       ProtocolOpenAI,
		AuthScheme:     AuthBearer,
	},
	{
		Name:           "xai",
		EnvVars:        []string{"XAI_API_KEY"},
		DefaultBaseURL: "https://api.x.ai/v1",
		Protocol:       ProtocolOpenAI,
		AuthScheme:     AuthBearer,
	},
	{
		Name:           "openrouter",
		EnvVars:        []string{"OPENROUTER_API_KEY"},
		DefaultBaseURL: openRouterBaseURL, // https://openrouter.ai/api/v1
		Protocol:       ProtocolOpenAI,
		AuthScheme:     AuthBearer,
	},
	{
		Name:           "vercel-ai-gateway",
		EnvVars:        []string{"AI_GATEWAY_API_KEY"},
		DefaultBaseURL: "https://ai-gateway.vercel.sh",
		Protocol:       ProtocolOpenAI,
		AuthScheme:     AuthBearer,
	},
	{
		Name:           "zai",
		EnvVars:        []string{"ZAI_API_KEY"},
		DefaultBaseURL: "https://api.z.ai/api/coding/paas/v4",
		Protocol:       ProtocolOpenAI,
		AuthScheme:     AuthBearer,
	},
	{
		Name:           "zai-coding-cn",
		EnvVars:        []string{"ZAI_CODING_CN_API_KEY"},
		DefaultBaseURL: "https://open.bigmodel.cn/api/coding/paas/v4",
		Protocol:       ProtocolOpenAI,
		AuthScheme:     AuthBearer,
	},
	{
		Name:           "mistral",
		EnvVars:        []string{"MISTRAL_API_KEY"},
		DefaultBaseURL: "https://api.mistral.ai",
		Protocol:       ProtocolOpenAI,
		AuthScheme:     AuthBearer,
	},
	{
		// The Anthropic-compatible endpoint lives under /anthropic/v1 (the SDK's
		// ANTHROPIC_BASE_URL is https://api.minimax.io/anthropic and the SDK itself
		// appends /v1/messages). The driver posts {base}/messages, so the version
		// segment belongs in the base — without it requests land on
		// /anthropic/messages and the gateway answers 404.
		Name:           "minimax",
		EnvVars:        []string{"MINIMAX_API_KEY"},
		DefaultBaseURL: "https://api.minimax.io/anthropic/v1",
		Protocol:       ProtocolAnthropic,
		AuthScheme:     AuthXAPIKey,
		// MiniMax takes the reasoning channel as {"type":"adaptive"} plus
		// output_config.effort, not Anthropic's enabled/budget_tokens.
		ThinkingDialect: ThinkingDialectEffort,
	},
	{
		Name:            "minimax-cn",
		EnvVars:         []string{"MINIMAX_CN_API_KEY"},
		DefaultBaseURL:  "https://api.minimaxi.com/anthropic/v1",
		Protocol:        ProtocolAnthropic,
		AuthScheme:      AuthXAPIKey,
		ThinkingDialect: ThinkingDialectEffort,
	},
	{
		Name:           "moonshotai",
		EnvVars:        []string{"MOONSHOT_API_KEY"},
		DefaultBaseURL: "https://api.moonshot.ai/v1",
		Protocol:       ProtocolOpenAI,
		AuthScheme:     AuthBearer,
	},
	{
		Name:           "moonshotai-cn",
		EnvVars:        []string{"MOONSHOT_API_KEY"},
		DefaultBaseURL: "https://api.moonshot.cn/v1",
		Protocol:       ProtocolOpenAI,
		AuthScheme:     AuthBearer,
	},
	{
		Name:           "huggingface",
		EnvVars:        []string{"HF_TOKEN"},
		DefaultBaseURL: "https://router.huggingface.co/v1",
		Protocol:       ProtocolOpenAI,
		AuthScheme:     AuthBearer,
	},
	{
		Name:           "fireworks",
		EnvVars:        []string{"FIREWORKS_API_KEY"},
		DefaultBaseURL: "https://api.fireworks.ai/inference",
		Protocol:       ProtocolOpenAI,
		AuthScheme:     AuthBearer,
	},
	{
		Name:           "together",
		EnvVars:        []string{"TOGETHER_API_KEY"},
		DefaultBaseURL: "https://api.together.ai/v1",
		Protocol:       ProtocolOpenAI,
		AuthScheme:     AuthBearer,
	},
	{
		Name:           "novita",
		EnvVars:        []string{"NOVITA_API_KEY"},
		DefaultBaseURL: "https://api.novita.ai/openai/v1",
		Protocol:       ProtocolOpenAI,
		AuthScheme:     AuthBearer,
	},
	{
		// OpenCode Zen. The chat route is /zen/v1/chat/completions (the bare
		// /zen/chat/completions answers 405) and every request must carry the
		// x-opencode-session header; both are wire requirements, see opencode.go.
		Name:           "opencode",
		EnvVars:        []string{"OPENCODE_API_KEY"},
		DefaultBaseURL: "https://opencode.ai/zen/v1",
		Protocol:       ProtocolOpenAI,
		AuthScheme:     AuthBearer,
		ExtraHeaders:   openCodeExtraHeaders(),
	},
	{
		// OpenCode Go — the subscription plan. Same key as Zen, same wire shape,
		// but its own endpoint: the two are separate routes on the same host.
		Name:           "opencode-go",
		EnvVars:        []string{"OPENCODE_API_KEY"},
		DefaultBaseURL: "https://opencode.ai/zen/go/v1",
		Protocol:       ProtocolOpenAI,
		AuthScheme:     AuthBearer,
		ExtraHeaders:   openCodeExtraHeaders(),
	},
	{
		// Kimi's coding plan serves both wire formats under /v1: OpenAI-compatible
		// chat completions at /v1/chat/completions (and Anthropic Messages at
		// /v1/messages). Without the version segment a request lands on
		// /chat/completions, which the endpoint answers with a 404.
		Name:           "kimi-coding",
		EnvVars:        []string{"KIMI_API_KEY"},
		DefaultBaseURL: "https://api.kimi.com/coding/v1",
		Protocol:       ProtocolOpenAI,
		AuthScheme:     AuthBearer,
	},
	{
		Name:           "xiaomi",
		EnvVars:        []string{"XIAOMI_API_KEY"},
		DefaultBaseURL: "https://api.xiaomimimo.com/v1",
		Protocol:       ProtocolOpenAI,
		AuthScheme:     AuthBearer,
	},
	{
		Name:           "xiaomi-token-plan-cn",
		EnvVars:        []string{"XIAOMI_TOKEN_PLAN_CN_API_KEY"},
		DefaultBaseURL: "https://token-plan-cn.xiaomimimo.com/v1",
		Protocol:       ProtocolOpenAI,
		AuthScheme:     AuthBearer,
	},
	{
		Name:           "xiaomi-token-plan-ams",
		EnvVars:        []string{"XIAOMI_TOKEN_PLAN_AMS_API_KEY"},
		DefaultBaseURL: "https://token-plan-ams.xiaomimimo.com/v1",
		Protocol:       ProtocolOpenAI,
		AuthScheme:     AuthBearer,
	},
	{
		Name:           "xiaomi-token-plan-sgp",
		EnvVars:        []string{"XIAOMI_TOKEN_PLAN_SGP_API_KEY"},
		DefaultBaseURL: "https://token-plan-sgp.xiaomimimo.com/v1",
		Protocol:       ProtocolOpenAI,
		AuthScheme:     AuthBearer,
	},
	// Chinese cloud LLM platforms. All four expose OpenAI-compatible endpoints
	// authenticated with a plain Bearer API key, so they reuse the standard
	// OpenAI-compatible driver with no bespoke auth. Base URLs are the platforms'
	// OpenAI-compatible endpoints as documented at implementation time.
	{
		// Baidu AI Cloud Qianfan (Baidu Qianfan).
		Name:           "qianfan",
		EnvVars:        []string{"QIANFAN_API_KEY"},
		DefaultBaseURL: "https://qianfan.baidubce.com/v2",
		Protocol:       ProtocolOpenAI,
		AuthScheme:     AuthBearer,
	},
	{
		// ByteDance Volcengine Ark (Volcengine Ark). ARK_API_KEY is the platform's
		// conventional variable; VOLCENGINE_API_KEY is accepted as a fallback.
		Name:           "volcengine",
		EnvVars:        []string{"ARK_API_KEY", "VOLCENGINE_API_KEY"},
		DefaultBaseURL: "https://ark.cn-beijing.volces.com/api/v3",
		Protocol:       ProtocolOpenAI,
		AuthScheme:     AuthBearer,
	},
	{
		// Alibaba Cloud DashScope (DashScope), OpenAI-compatible mode.
		Name:           "dashscope",
		EnvVars:        []string{"DASHSCOPE_API_KEY"},
		DefaultBaseURL: "https://dashscope.aliyuncs.com/compatible-mode/v1",
		Protocol:       ProtocolOpenAI,
		AuthScheme:     AuthBearer,
	},
	{
		// Tencent Hunyuan (Hunyuan), OpenAI-compatible endpoint.
		Name:           "hunyuan",
		EnvVars:        []string{"HUNYUAN_API_KEY"},
		DefaultBaseURL: "https://api.hunyuan.cloud.tencent.com/v1",
		Protocol:       ProtocolOpenAI,
		AuthScheme:     AuthBearer,
	},
	{
		Name:    "azure-openai-responses",
		EnvVars: []string{"AZURE_OPENAI_API_KEY"},
		// Endpoint is composed from AZURE_OPENAI_BASE_URL / AZURE_OPENAI_RESOURCE_NAME
		// per the Azure OpenAI convention; there is no fixed public default.
		DefaultBaseURL: "",
		Protocol:       ProtocolOpenAI,
		AuthScheme:     AuthAzure,
		BaseURLEnvVars: []string{"AZURE_OPENAI_BASE_URL"},
	},
	{
		Name:    "amazon-bedrock",
		EnvVars: []string{"AWS_BEARER_TOKEN_BEDROCK"},
		// Region-specific runtime endpoint; {AWS_REGION} defaults to us-east-1.
		DefaultBaseURL: "https://bedrock-runtime.{AWS_REGION}.amazonaws.com",
		Protocol:       ProtocolAnthropic,
		AuthScheme:     AuthAWS,
	},
	{
		Name:    "google-vertex",
		EnvVars: []string{"GOOGLE_CLOUD_API_KEY"},
		// Location-specific endpoint; protocol varies by model (Gemini vs Claude).
		DefaultBaseURL: "https://{location}-aiplatform.googleapis.com",
		Protocol:       ProtocolOpenAI,
		AuthScheme:     AuthSpecial,
	},
	{
		Name:    "cloudflare-workers-ai",
		EnvVars: []string{"CLOUDFLARE_API_KEY"},
		// {id} is CLOUDFLARE_ACCOUNT_ID.
		DefaultBaseURL: "https://api.cloudflare.com/client/v4/accounts/{account_id}/ai/v1",
		Protocol:       ProtocolOpenAI,
		AuthScheme:     AuthBearer,
	},
	{
		Name:    "cloudflare-ai-gateway",
		EnvVars: []string{"CLOUDFLARE_API_KEY"},
		// {acct}/{gw} are CLOUDFLARE_ACCOUNT_ID / CLOUDFLARE_GATEWAY_ID.
		DefaultBaseURL: "https://gateway.ai.cloudflare.com/v1/{account_id}/{gateway_id}/anthropic",
		Protocol:       ProtocolAnthropic,
		AuthScheme:     AuthXAPIKey,
	},
}

// providerRegistryByName indexes providerRegistry by provider name for O(1)
// lookup. Built at package init and extended by RegisterCustomProvider.
var providerRegistryByName = func() map[string]ProviderSpec {
	m := make(map[string]ProviderSpec, len(providerRegistry))
	for _, spec := range providerRegistry {
		m[spec.Name] = spec
	}
	return m
}()

// registryMu guards the mutable registry state: the provider specs, the preset
// catalog/providers list (custom providers add models), and the literal keys a
// custom provider definition may carry. Registration happens at startup; the
// lock keeps it safe against concurrent resolution (and against parallel tests).
var registryMu sync.RWMutex

// customProviderKeys holds API keys supplied inline by a custom provider
// definition (config.toml or pigorc). The environment still wins over these, so
// a key can be rotated without editing config.
var customProviderKeys = map[string]string{}

// customProviders records which registered names came from a user definition
// rather than the built-in table. Only these may be replaced or unregistered: a
// config file must never be able to redefine a built-in provider's endpoint,
// which would silently redirect traffic meant for that service.
var customProviders = map[string]bool{}

// modelImageSupport records per-model image declarations made by a user. It is
// keyed by provider name and then model id. Image support is a *model* property
// only: an endpoint cannot be introspected, and a gateway routinely serves both
// vision and text-only ids, so a provider-level flag would be a guess about every
// model behind it. Absent entries take pigo's default for the provider kind (see
// ModelSupportsImages).
var modelImageSupport = map[string]map[string]bool{}

// LookupProviderSpec returns the ProviderSpec for a provider name and whether it
// is a known provider (built-in or registered custom). The returned spec is a
// copy; mutating its slice or map fields is discouraged as they are shared with
// the registry.
func LookupProviderSpec(name string) (ProviderSpec, bool) {
	registryMu.RLock()
	defer registryMu.RUnlock()
	spec, ok := providerRegistryByName[name]
	return spec, ok
}

// IsCustomProvider reports whether name was registered from a user definition
// (config.toml [[providers]] or a pigorc) rather than the built-in table. Only
// custom providers can be reconfigured, so only their capabilities are
// declarable.
func IsCustomProvider(name string) bool {
	name = strings.ToLower(strings.TrimSpace(name))
	registryMu.RLock()
	defer registryMu.RUnlock()
	return customProviders[name]
}

// ModelSupportsImages reports whether the selected model accepts image input.
//
// Image support is declared per model and nowhere else: one gateway routinely
// serves both a vision model and a text-only one, so a provider-wide flag would
// have to be wrong for half of its ids. A declaration is therefore the only
// statement that can be trusted, and it applies to built-in and custom providers
// alike (so a newly released vision model works without waiting for the preset
// table).
//
// Without a declaration the default follows the provider kind:
//
//   - a built-in provider is assumed vision-capable. Its curated models are
//     multimodal as a rule, and pigo's built-in presets have always said so;
//   - a user-defined endpoint is assumed text-only. Its capability cannot be
//     introspected, and a gateway is more likely to serve text-only ids; sending
//     an image block there fails the whole request, so the safe default is "no".
//     Declare the vision ids with [[models]] / `model add --supports-images`.
//
// An unresolvable provider name (e.g. a routed OpenRouter id) keeps the
// permissive default: unknown capability defers to the wire.
func ModelSupportsImages(providerName, model string) bool {
	spec, ok := LookupProviderSpec(providerName)
	if !ok {
		return true
	}
	if declared, ok := declaredModelImageSupport(spec.Name, model); ok {
		return declared
	}
	return !IsCustomProvider(spec.Name)
}

// ImageSupportSource names where a model's image capability comes from, so a UI
// can explain the answer instead of printing a bare yes/no.
type ImageSupportSource string

const (
	// ImageSupportDeclared means the user's [[models]] / `model add` statement
	// decided it (either way).
	ImageSupportDeclared ImageSupportSource = "declared"
	// ImageSupportBuiltinDefault means no declaration exists and the model is on a
	// built-in provider, which pigo assumes vision-capable.
	ImageSupportBuiltinDefault ImageSupportSource = "built-in default"
	// ImageSupportCustomDefault means no declaration exists and the provider is a
	// user-defined endpoint, which pigo assumes text-only.
	ImageSupportCustomDefault ImageSupportSource = "custom default"
	// ImageSupportUnknownProvider means the provider name could not be resolved
	// (e.g. a routed OpenRouter id), so the capability defers to the wire.
	ImageSupportUnknownProvider ImageSupportSource = "unknown provider"
)

// ImageSupport reports whether the model accepts image input and where that answer
// came from. It is the single place status-style UIs read, so /status, /model and
// the picker cannot disagree with the gate on view_image.
func ImageSupport(providerName, model string) (bool, ImageSupportSource) {
	spec, ok := LookupProviderSpec(providerName)
	if !ok {
		return true, ImageSupportUnknownProvider
	}
	if declared, ok := declaredModelImageSupport(spec.Name, model); ok {
		return declared, ImageSupportDeclared
	}
	if IsCustomProvider(spec.Name) {
		return false, ImageSupportCustomDefault
	}
	return true, ImageSupportBuiltinDefault
}

// ModelImageSupportDeclared reports whether the user's own configuration states
// this model's image capability, as opposed to pigo assuming a default. Only a
// model-level declaration counts ([[models]] `supports_images`, or `model add ...
// --supports-images`); pigo's built-in default is not the user's statement, and a
// provider no longer carries one.
//
// The runtime image fallback consults this: when the user explicitly declared a
// model vision-capable, a failing request is left to fail rather than having its
// images removed behind the user's back.
func ModelImageSupportDeclared(providerName, model string) bool {
	if _, declared := declaredModelImageSupport(providerName, model); declared {
		return true
	}
	return false
}

// declaredModelImageSupport returns the image capability a user declared for one
// model, and whether one was declared at all.
func declaredModelImageSupport(providerName, model string) (bool, bool) {
	providerName = strings.ToLower(strings.TrimSpace(providerName))
	model = strings.TrimSpace(model)
	if providerName == "" || model == "" {
		return false, false
	}
	registryMu.RLock()
	defer registryMu.RUnlock()
	decls := modelImageSupport[providerName]
	if len(decls) == 0 {
		return false, false
	}
	if v, ok := decls[model]; ok {
		return v, true
	}
	// A routed id ("mycorp/mycorp-vl") names the same model as its bare tail, so
	// accept either spelling. The bare id is what the picker and the wire use.
	if i := strings.LastIndexByte(model, '/'); i >= 0 {
		if v, ok := decls[model[i+1:]]; ok {
			return v, true
		}
	}
	return false, false
}

// DeclaredModel is one model the user declared: its id, display label, and the
// image capability it declared (nil when it only named the model).
type DeclaredModel struct {
	ID          string
	DisplayName string
	// SupportsImages is nil when the declaration only lists the model and leaves
	// the capability to the provider's default.
	SupportsImages *bool
	// Limits states the model's token budgets. A zero ContextWindow leaves the
	// window to pigo's built-in table (or the conservative fallback); a non-zero
	// MaxInputTokens overrides the input ceiling independently, which is what a
	// "max input + max output" model needs.
	Limits ModelLimits
	// Trigger states where auto-compaction fires for this model, overriding the
	// threshold ladder. A zero value leaves the ladder in force.
	Trigger ModelTrigger
}

// declaredPresetIDs records which preset catalog entries were added by a model
// declaration (rather than by a provider's `models` list), so a reload can drop
// the stale ones without disturbing entries the provider owns.
var declaredPresetIDs = map[string][]string{}

// RegisterDeclaredModels records the model declarations for one provider: the
// per-model image capabilities, and the models themselves so they are selectable
// even when the provider's `models` list does not name them. An empty slice
// clears the provider's declarations.
//
// It runs after RegisterCustomProvider, and a repeated call replaces the previous
// set for that provider, so a reloaded config takes effect without a restart.
func RegisterDeclaredModels(providerName string, models []DeclaredModel) {
	providerName = strings.ToLower(strings.TrimSpace(providerName))
	if providerName == "" {
		return
	}
	registryMu.Lock()
	defer registryMu.Unlock()

	// Drop the catalog entries the previous declaration added for this provider.
	if ids := declaredPresetIDs[providerName]; len(ids) > 0 {
		kept := PresetCatalog[:0]
		for _, m := range PresetCatalog {
			if m.Provider == providerName && containsModelID(ids, m.ID) {
				continue
			}
			kept = append(kept, m)
		}
		PresetCatalog = kept
		delete(declaredPresetIDs, providerName)
	}

	if len(models) == 0 {
		delete(modelImageSupport, providerName)
		delete(modelLimits, providerName)
		delete(modelTriggers, providerName)
		return
	}

	decls := make(map[string]bool, len(models))
	limits := make(map[string]ModelLimits, len(models))
	triggers := make(map[string]ModelTrigger, len(models))
	var added []string
	for _, m := range models {
		id := strings.TrimSpace(m.ID)
		if id == "" {
			continue
		}
		if m.SupportsImages != nil {
			decls[id] = *m.SupportsImages
		}
		if !m.Limits.IsZero() {
			limits[id] = m.Limits.Normalize()
		}
		if !m.Trigger.IsZero() {
			triggers[id] = m.Trigger
		}
		// Make the model selectable: update the label of an entry the provider's
		// own list already created, or add one.
		if i, ok := presetIndexLocked(providerName, id); ok {
			if m.DisplayName != "" {
				PresetCatalog[i].DisplayName = m.DisplayName
			}
			continue
		}
		label := m.DisplayName
		if label == "" {
			label = id
		}
		PresetCatalog = append(PresetCatalog, PresetModel{Provider: providerName, ID: id, DisplayName: label})
		added = append(added, id)
	}
	if len(added) > 0 {
		declaredPresetIDs[providerName] = added
	}
	if len(limits) > 0 {
		modelLimits[providerName] = limits
	} else {
		delete(modelLimits, providerName)
	}
	if len(triggers) > 0 {
		modelTriggers[providerName] = triggers
	} else {
		delete(modelTriggers, providerName)
	}
	if len(decls) == 0 {
		delete(modelImageSupport, providerName)
		return
	}
	modelImageSupport[providerName] = decls
}

// presetIndexLocked returns the catalog index of a (provider, id) pair. Callers
// hold registryMu.
func presetIndexLocked(providerName, id string) (int, bool) {
	for i, m := range PresetCatalog {
		if m.Provider == providerName && m.ID == id {
			return i, true
		}
	}
	return 0, false
}

// containsModelID reports whether ids holds id.
func containsModelID(ids []string, id string) bool {
	for _, v := range ids {
		if v == id {
			return true
		}
	}
	return false
}

// RegisterCustomProvider adds a user-defined provider to the registry so it
// resolves exactly like a built-in one: `--provider <name>` builds its driver
// from spec (protocol, base URL, auth scheme), `--model <id>` resolves to it when
// the model id is listed in models, and a bare `--model <name>` selects that
// provider's first model. models may be empty, in which case only the explicit
// --provider/--model pair reaches it.
//
// apiKey, when non-empty, is an inline key kept out of the environment (so it is
// never inherited by tools/hooks); the environment still wins, and a named
// credential reference is preferable.
func RegisterCustomProvider(spec ProviderSpec, models []PresetModel, apiKey string) error {
	name := strings.ToLower(strings.TrimSpace(spec.Name))
	if name == "" {
		return errors.New("name is required")
	}
	if !validProviderName(name) {
		return fmt.Errorf("invalid name %q (use lowercase letters, digits, '.', '_' or '-')", spec.Name)
	}
	spec.Name = name
	if spec.Protocol == "" {
		spec.Protocol = ProtocolOpenAI
	}
	switch spec.Protocol {
	case ProtocolOpenAI, ProtocolOpenAIResponses, ProtocolAnthropic:
	default:
		return fmt.Errorf("unsupported protocol %q (want openai, openai/resp_api or anthropic)", spec.Protocol)
	}
	spec.DefaultBaseURL = strings.TrimSpace(spec.DefaultBaseURL)
	if spec.DefaultBaseURL == "" && spec.Protocol != ProtocolAnthropic {
		return errors.New("base_url is required")
	}
	if len(spec.EnvVars) == 0 {
		spec.EnvVars = []string{strings.ToUpper(strings.ReplaceAll(name, "-", "_")) + "_API_KEY"}
	}
	if spec.AuthScheme == "" {
		if spec.Protocol == ProtocolAnthropic {
			spec.AuthScheme = AuthXAPIKey
		} else {
			spec.AuthScheme = AuthBearer
		}
	}

	registryMu.Lock()
	defer registryMu.Unlock()
	if customProviders[name] {
		// A reloaded definition replaces the previous one, so editing a provider in
		// the config and reloading takes effect without a restart.
		unregisterCustomProviderLocked(name)
	} else if _, exists := providerRegistryByName[name]; exists {
		return fmt.Errorf("provider %q is already defined (point a built-in at another endpoint with %s_BASE_URL instead)",
			name, strings.ToUpper(strings.ReplaceAll(name, "-", "_")))
	}
	customProviders[name] = true
	providerRegistry = append(providerRegistry, spec)
	providerRegistryByName[name] = spec
	PresetProviders = append(PresetProviders, PresetProvider{Name: name, EnvVar: spec.EnvVars[0]})
	for _, m := range models {
		id := strings.TrimSpace(m.ID)
		if id == "" {
			continue
		}
		if _, dup := lookupPresetLocked(id); dup {
			continue
		}
		m.Provider = name
		if m.DisplayName == "" {
			m.DisplayName = id
		}
		PresetCatalog = append(PresetCatalog, m)
	}
	if apiKey != "" {
		customProviderKeys[name] = apiKey
	}
	return nil
}

// UnregisterCustomProvider removes a provider that a config definition added,
// returning whether it was there. It exists for configuration reloads: a
// provider deleted from the config must stop resolving. A built-in name is never
// touched, and false is returned so the caller can report the ignored request.
func UnregisterCustomProvider(name string) bool {
	name = strings.ToLower(strings.TrimSpace(name))
	registryMu.Lock()
	defer registryMu.Unlock()
	if !customProviders[name] {
		return false
	}
	unregisterCustomProviderLocked(name)
	return true
}

// unregisterCustomProviderLocked drops a custom provider and everything derived
// from it: its spec, its preset entry, the models that resolved to it, and any
// inline key. Callers hold registryMu.
func unregisterCustomProviderLocked(name string) {
	delete(customProviders, name)
	delete(customProviderKeys, name)
	delete(modelImageSupport, name)
	delete(providerRegistryByName, name)
	kept := providerRegistry[:0]
	for _, spec := range providerRegistry {
		if spec.Name != name {
			kept = append(kept, spec)
		}
	}
	providerRegistry = kept

	keptProviders := PresetProviders[:0]
	for _, p := range PresetProviders {
		if p.Name != name {
			keptProviders = append(keptProviders, p)
		}
	}
	PresetProviders = keptProviders

	keptModels := PresetCatalog[:0]
	for _, m := range PresetCatalog {
		if m.Provider != name {
			keptModels = append(keptModels, m)
		}
	}
	PresetCatalog = keptModels
}

// validProviderName accepts the characters a provider name may use: a name ends
// up in flag values, env-var derivation and /model arguments.
func validProviderName(name string) bool {
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
		default:
			return false
		}
	}
	return true
}

// lookupPresetLocked is LookupPreset without the lock (callers hold registryMu).
func lookupPresetLocked(id string) (PresetModel, bool) {
	for _, p := range PresetCatalog {
		if p.ID == id {
			return p, true
		}
	}
	return PresetModel{}, false
}

// customProviderKey returns the inline key a custom provider definition carries,
// or "" when none was configured.
func customProviderKey(name string) string {
	registryMu.RLock()
	defer registryMu.RUnlock()
	return customProviderKeys[name]
}

// APIKeyEnvHint returns a human-readable hint naming the environment variable(s)
// that satisfy the provider's credential check, for embedding in missing-key
// errors (issue #564: "openrouter: missing API key" alone leaves the user
// guessing what to set). Unknown providers fall back to the generic
// <PROVIDER>_API_KEY convention.
func APIKeyEnvHint(name string) string {
	if spec, ok := LookupProviderSpec(name); ok && len(spec.EnvVars) > 0 {
		return strings.Join(spec.EnvVars, " or ")
	}
	return strings.ToUpper(name) + "_API_KEY"
}

// ProviderSpecs returns all built-in provider specs in registry (display) order.
// Callers must not mutate the returned specs' slice/map fields.
func ProviderSpecs() []ProviderSpec {
	registryMu.RLock()
	defer registryMu.RUnlock()
	out := make([]ProviderSpec, len(providerRegistry))
	copy(out, providerRegistry)
	return out
}

// ProviderNames returns all provider names (built-in and custom) in registry
// order.
func ProviderNames() []string {
	registryMu.RLock()
	defer registryMu.RUnlock()
	out := make([]string, len(providerRegistry))
	for i, spec := range providerRegistry {
		out[i] = spec.Name
	}
	return out
}
