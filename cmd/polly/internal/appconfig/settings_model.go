package appconfig

import (
	"fmt"
	"strings"
	"unicode"

	"github.com/alexschlessinger/pollytool/llm"
)

// parseSpeed maps UI names and legacy Fast spellings to the provider tier.
func ParseSpeed(value string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "fast", "on", "true", "t", "yes", "1":
		return llm.ServiceTierPriority, nil
	case "default", "off", "false", "f", "no", "0":
		return "", nil
	case llm.ServiceTierUltrafast:
		return llm.ServiceTierUltrafast, nil
	}
	return "", fmt.Errorf("speed must be default, fast, or ultrafast, got %q", value)
}

func SpeedName(tier string) string {
	switch tier {
	case "":
		return "Default"
	case llm.ServiceTierPriority:
		return "Fast"
	case llm.ServiceTierUltrafast:
		return "Ultrafast"
	default:
		return fmt.Sprintf("Speed %q", tier)
	}
}

// paidSpeed reports the saved paid tier and whether Polly can send it for the
// current route. It only consults in-memory metadata.
func PaidSpeed(env SettingContext, s *Settings) (name string, usable, unconfirmed bool) {
	if s == nil || s.ServiceTier == "" {
		return "", false, false
	}
	caps := CachedCapabilities(env, s)
	err := llm.ServiceTierFor(s.Model, env.BaseURL(), caps, s.ServiceTier)
	return SpeedName(s.ServiceTier), err == nil, needsSpeedCatalog(s.Model, s.ServiceTier, caps)
}

func TurnModelSpeed(config *Config, session SettingSession, settings *Settings) string {
	name, usable, _ := PaidSpeed(SettingContext{Config: config, Session: session}, settings)
	if usable {
		return name
	}
	return ""
}

func needsSpeedCatalog(model, tier string, caps llm.ModelCapabilities) bool {
	return tier == llm.ServiceTierUltrafast && caps.ServiceTiers == nil && !caps.ServiceTierRuledOut() && llm.ProviderRequiresLogin(model)
}

func SpeedDisplay(env SettingContext, s *Settings) string {
	name, usable, unconfirmed := PaidSpeed(env, s)
	switch {
	case usable:
		return name
	case unconfirmed:
		return name + " saved · availability not yet confirmed for this account"
	case name != "":
		return "Default · " + name + " saved, unavailable for this model or endpoint"
	default:
		return "Default"
	}
}

func SpeedWordsFor(env SettingContext, s *Settings) []string {
	if s == nil {
		s = &Settings{}
	}
	caps := CachedCapabilities(env, s)
	BaseURL := env.BaseURL()
	words := []string{"default"}
	if llm.ServiceTierFor(s.Model, BaseURL, caps, llm.ServiceTierPriority) == nil {
		words = append(words, "fast")
	}
	if llm.ServiceTierFor(s.Model, BaseURL, caps, llm.ServiceTierUltrafast) == nil {
		words = append(words, "ultrafast")
	}
	return words
}

func ValidateSpeed(env SettingContext, s *Settings, value string) error {
	tier, err := ParseSpeed(value)
	if err != nil || tier == "" || s == nil {
		return err
	}
	caps := CachedCapabilities(env, s)
	// An explicit edit can be the first command after sign-in. Check the
	// account catalog then, without turning settings display into a fetch.
	if needsSpeedCatalog(s.Model, tier, caps) && env.Session != nil {
		if info, host, ok := env.Session.ModelInfoFor(env.OperationContext(), s.Model, s.ModelHost); ok {
			caps = info.EffectiveCapabilities(host)
		}
	}
	return llm.ServiceTierFor(s.Model, env.BaseURL(), caps, tier)
}

// cachedCapabilities returns what the session already knows about the
// settings' model and route, without network work: the zero value when
// nothing is cached, which every caller reads as "unknown".
func CachedCapabilities(env SettingContext, settings *Settings) llm.ModelCapabilities {
	if settings == nil || env.Session == nil {
		return llm.ModelCapabilities{}
	}
	provider, model, _ := strings.Cut(settings.Model, "/")
	target := llm.ModelTarget{Provider: provider, Model: model, Host: settings.ModelHost, BaseURL: env.BaseURL()}
	if info := env.Session.CachedModelInfo(target); info != nil {
		return info.EffectiveCapabilities(settings.ModelHost)
	}
	return llm.ModelCapabilities{}
}

// thinkingEffortDisplay renders the saved effort as the model's provider
// resolves it: an empty string when the provider has nothing to add, and the
// reason when it would reject the effort outright.
func ThinkingEffortDisplay(env SettingContext, settings *Settings) (string, error) {
	if settings == nil {
		return "", nil
	}
	effort, err := llm.ParseThinkingEffort(settings.ThinkingEffort)
	if err != nil {
		return "", err
	}
	return llm.ResolveThinkingFor(settings.Model, effort, CachedCapabilities(env, settings))
}

// validateThinkingEffort rejects an effort the session's model would refuse,
// the check /set runs before storing one and the setup form runs before
// saving one.
func ValidateThinkingEffort(env SettingContext, settings *Settings, value string) error {
	if settings == nil {
		return nil
	}
	effort, err := llm.ParseThinkingEffort(value)
	if err != nil {
		return err
	}
	_, err = llm.ResolveThinkingFor(settings.Model, effort, CachedCapabilities(env, settings))
	return err
}

func MetadataDisplayText(s string, multiline bool) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			if multiline {
				return r
			}
			return ' '
		}
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
}
