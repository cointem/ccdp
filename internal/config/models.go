package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"

	"ccdp/internal/protocol"
)

const DefaultMaxOutputTokens = 32000

// DefaultReasoningEffort is the built-in reasoning depth applied when no
// global reasoning_effort override is configured. Providers that do not
// support a given level reject the request explicitly; silently running at an
// unknown depth is worse.
const DefaultReasoningEffort = "medium"

// ModelConfig is the single configuration record for one provider's API model.
type ModelConfig struct {
	ContextWindow   int `json:"context_window,omitempty"`
	MaxOutputTokens int `json:"max_output_tokens,omitempty"`
	// An explicitly empty list means that the model has no effort control.
	SupportedReasoningEfforts []string `json:"supported_reasoning_efforts,omitzero"`
	// Input lists supported input modalities (pi style: ["text"] or ["text", "image"]).
	// Omitted defaults to supporting images.
	Input []string `json:"input,omitzero"`
}

// SupportsImages reports whether this model accepts image inputs.
func (m ModelConfig) SupportsImages() bool {
	if len(m.Input) == 0 {
		return true
	}
	for _, modality := range m.Input {
		if strings.EqualFold(strings.TrimSpace(modality), "image") {
			return true
		}
	}
	return false
}

func (p *ProviderConfig) UnmarshalJSON(data []byte) error {
	type plain ProviderConfig
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	for _, key := range []string{"context_window", "context_windows"} {
		if _, ok := raw[key]; ok {
			return fmt.Errorf("provider.%s is obsolete; put context_window inside each models.<model> object", key)
		}
	}
	var value plain
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&value); err != nil {
		return fmt.Errorf("provider: models must be an object keyed by model name: %w", err)
	}
	if value.ModelConfigs == nil || len(value.ModelConfigs) == 0 {
		return fmt.Errorf("provider.models must contain at least one model object")
	}
	*p = ProviderConfig(value)
	for model := range p.ModelConfigs {
		p.Models = append(p.Models, model)
	}
	if models, ok := raw["models"]; ok {
		var perModel map[string]map[string]json.RawMessage
		if json.Unmarshal(models, &perModel) == nil {
			for model, fields := range perModel {
				if _, ok := fields["reasoning_effort"]; ok {
					return fmt.Errorf("provider.models.%s: per-model reasoning_effort is obsolete; reasoning depth is the single global reasoning_effort setting (default %q)", model, DefaultReasoningEffort)
				}
			}
		}
	}
	sort.Strings(p.Models)
	return nil
}

func rejectLegacyModelFields(raw map[string]json.RawMessage) error {
	for _, key := range []string{"api_key", "base_url", "wire_api", "context_window", "context_windows", "max_reply_tokens"} {
		if _, ok := raw[key]; ok {
			return fmt.Errorf("config: top-level %s is obsolete; configure providers.<id> and providers.<id>.models.<model>; select model as provider/model", key)
		}
	}
	return nil
}

// ResolvedModel is a transient input to provider construction. Never persist
// its connection credentials in a session or a model binding.
type ResolvedModel struct {
	ResolvedProvider `json:"-"`
	Model            string
	APIModel         string
	ContextWindow    int
	MaxOutputTokens  int
	Images           bool
}

// ResolveModel takes the connection and model limits from the same provider.
func (c *Config) ResolveModel(model string) (ResolvedModel, error) {
	model = strings.TrimSpace(model)
	if model == "" {
		return ResolvedModel{}, fmt.Errorf("model is required")
	}
	if err := c.ValidateModelSelection(model); err != nil {
		return ResolvedModel{}, err
	}
	id, p, served := c.servingProviderForModel(model)
	apiModel := model
	if served {
		apiModel = strings.TrimPrefix(model, id+"/")
	}
	m := p.ModelConfigs[apiModel]
	return ResolvedModel{
		ResolvedProvider: c.resolveProvider(id, p, served),
		Model:            model, APIModel: apiModel,
		ContextWindow:   p.contextWindowFor(model, apiModel, c.ContextWindow),
		MaxOutputTokens: m.outputLimit(),
		Images:          m.SupportsImages(),
	}, nil
}

// APIModelFor removes only a known provider prefix. API IDs may themselves
// contain slashes (for example organization/model).
func (c *Config) APIModelFor(model string) string {
	if id, _, ok := c.servingProviderForModel(model); ok {
		return strings.TrimPrefix(model, id+"/")
	}
	return model
}

func (c *Config) ModelConfigFor(model string) ModelConfig {
	if id, p, ok := c.servingProviderForModel(model); ok {
		return p.ModelConfigs[strings.TrimPrefix(model, id+"/")]
	}
	return ModelConfig{}
}

func (c *Config) MaxOutputTokensFor(model string) int {
	return c.ModelConfigFor(model).outputLimit()
}

func (m ModelConfig) outputLimit() int {
	if n := m.MaxOutputTokens; n > 0 {
		return n
	}
	return DefaultMaxOutputTokens
}

// SupportsImagesFor reports whether model accepts image inputs. Models without
// an explicit input modality list default to supporting images.
func (c *Config) SupportsImagesFor(model string) bool {
	return c.ModelConfigFor(model).SupportsImages()
}

func (c *Config) ReasoningEffortFor(model string) string {
	effort := c.ReasoningEffort
	if effort == "" {
		effort = DefaultReasoningEffort
	}
	if model != "" && model != c.Model && model == c.FallbackModel {
		return c.CompatibleReasoningEffort(model, effort)
	}
	return effort
}

// CompatibleReasoningEffort preserves the requested effort for unknown models.
// An explicitly empty profile disables the parameter.
func (c *Config) CompatibleReasoningEffort(model, effort string) string {
	levels := c.ReasoningEffortsFor(model)
	if levels == nil || slices.Contains(levels, effort) {
		return effort
	}
	if len(levels) == 0 {
		return ""
	}
	if slices.Contains(levels, DefaultReasoningEffort) {
		return DefaultReasoningEffort
	}
	return levels[0]
}

// ReasoningEffortsFor returns the model's selectable levels from least to most
// effort. An explicitly empty profile overrides the built-in model profile.
func (c *Config) ReasoningEffortsFor(model string) []string {
	if levels := c.ModelConfigFor(model).SupportedReasoningEfforts; levels != nil {
		sorted := make([]string, 0, len(levels))
		for _, effort := range []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"} {
			if slices.Contains(levels, effort) {
				sorted = append(sorted, effort)
			}
		}
		return sorted
	}
	switch strings.ToLower(c.APIModelFor(model)) {
	case "gpt-5.4", "gpt-5.4-mini", "gpt-5.4-nano":
		return []string{"none", "low", "medium", "high", "xhigh"}
	case "minimax-m3.1-flash", "gpt-6.2-astra", "gpt-6.2-sol",
		"claude-opus-5-5", "claude-sonnet-5-5", "claude-haiku-5-5", "claude-opus-5", "claude-sonnet-5", "claude-opus-4-8", "claude-opus-4-7":
		return []string{"low", "medium", "high", "xhigh", "max"}
	case "claude-opus-4-6", "claude-sonnet-4-6":
		return []string{"low", "medium", "high", "max"}
	}
	return nil
}

func (c *Config) SupportsReasoningEffort(model, effort string) bool {
	return slices.Contains(c.ReasoningEffortsFor(model), effort)
}

// ValidateModelSelection is also applied to interactive model switches, where
// a misspelled provider must never silently select the global endpoint.
func (c *Config) ValidateModelSelection(model string) error {
	newFormat := false
	for _, p := range c.Providers {
		if p.ModelConfigs != nil {
			newFormat = true
			break
		}
	}
	if !newFormat {
		return nil
	} // in-process/plugin configurations have their own routes
	id, name, ok := strings.Cut(model, "/")
	if !ok || id == "" || name == "" {
		return fmt.Errorf("model %q must use provider/model", model)
	}
	p, ok := c.Providers[id]
	if !ok {
		return fmt.Errorf("unknown model provider %q", id)
	}
	if _, ok := p.ModelConfigs[name]; !ok {
		return fmt.Errorf("unknown model %q in provider %q", name, id)
	}
	return nil
}

func (c *Config) validateModelConfigs() error {
	for id, p := range c.Providers {
		if p.ModelConfigs == nil {
			continue
		}
		if id == "" || strings.Contains(id, "/") {
			return fmt.Errorf("invalid provider id %q", id)
		}
		if strings.TrimSpace(p.BaseURL) == "" {
			return fmt.Errorf("providers.%s.base_url is required", id)
		}
		if !validWireAPI(p.WireAPI) {
			return fmt.Errorf("providers.%s.wire_api must be chat, responses, or anthropic", id)
		}
		if p.APIKey != "" && p.APIKeyEnv != "" {
			return fmt.Errorf("providers.%s: use api_key or api_key_env, not both", id)
		}
		for name, m := range p.ModelConfigs {
			if strings.TrimSpace(name) == "" {
				return fmt.Errorf("providers.%s: model name is empty", id)
			}
			for _, level := range m.SupportedReasoningEfforts {
				if level == "" || protocol.ValidateGeneration(level, "") != nil {
					return fmt.Errorf("providers.%s.models.%s: invalid supported reasoning effort %q", id, name, level)
				}
			}
			if m.Input != nil {
				if len(m.Input) == 0 {
					return fmt.Errorf("providers.%s.models.%s: input must include at least \"text\"", id, name)
				}
				hasText := false
				for _, modality := range m.Input {
					switch strings.ToLower(strings.TrimSpace(modality)) {
					case "text":
						hasText = true
					case "image":
					default:
						return fmt.Errorf("providers.%s.models.%s: unsupported input modality %q (supported: text, image)", id, name, modality)
					}
				}
				if !hasText {
					return fmt.Errorf("providers.%s.models.%s: input must include \"text\"", id, name)
				}
			}
			if m.ContextWindow != 0 && m.ContextWindow < 4000 {
				return fmt.Errorf("providers.%s.models.%s.context_window must be at least 4000", id, name)
			}
			effectiveOutput := m.outputLimit()
			if m.MaxOutputTokens < 0 || effectiveOutput >= c.ContextWindowFor(id+"/"+name) {
				return fmt.Errorf("providers.%s.models.%s: max_output_tokens must be below context_window (default is %d); set a smaller per-model limit", id, name, DefaultMaxOutputTokens)
			}
		}
	}
	if err := c.ValidateModelSelection(c.Model); err != nil {
		return err
	}
	if c.FallbackModel != "" {
		return c.ValidateModelSelection(c.FallbackModel)
	}
	return nil
}

func providerEnvKey(p ProviderConfig) string {
	if p.APIKeyEnv != "" {
		return os.Getenv(p.APIKeyEnv)
	}
	return p.APIKey
}
