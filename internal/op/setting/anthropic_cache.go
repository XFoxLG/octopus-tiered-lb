package setting

import "github.com/lingyuins/octopus/internal/model"

func init() {
	model.AnthropicAutoCachingEnabledFunc = func() bool {
		enabled, err := GetBool(model.SettingKeyAnthropicAutoCachingEnabled)
		return err != nil || enabled
	}
}
