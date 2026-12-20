package model

const SettingKeyAnthropicAutoCachingEnabled SettingKey = "anthropic_auto_caching_enabled"

// AnthropicAutoCachingEnabledFunc is supplied by op/setting to avoid a model
// dependency on the settings store. Channels still require explicit opt-in.
var AnthropicAutoCachingEnabledFunc func() bool

func anthropicAutoCachingEnabled() bool {
	return AnthropicAutoCachingEnabledFunc == nil || AnthropicAutoCachingEnabledFunc()
}
