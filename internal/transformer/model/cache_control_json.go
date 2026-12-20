package model

import "github.com/lingyuins/octopus/internal/transformer"

// Provider cache markers remain internal help fields when serializing generic
// requests, while compatible clients can explicitly supply them on input.
func (control *CacheControl) UnmarshalJSON(data []byte) error {
	var value struct {
		Type string `json:"type"`
		TTL  string `json:"ttl"`
	}
	if err := transformer.Unmarshal(data, &value); err != nil {
		return err
	}
	control.Type, control.TTL = value.Type, value.TTL
	return nil
}

func (message *Message) UnmarshalJSON(data []byte) error {
	type plainMessage Message
	value := struct {
		*plainMessage
		CacheControl *CacheControl `json:"cache_control"`
	}{plainMessage: (*plainMessage)(message)}
	if err := transformer.Unmarshal(data, &value); err != nil {
		return err
	}
	message.CacheControl = value.CacheControl
	return nil
}

func (part *MessageContentPart) UnmarshalJSON(data []byte) error {
	type plainPart MessageContentPart
	value := struct {
		*plainPart
		CacheControl *CacheControl `json:"cache_control"`
	}{plainPart: (*plainPart)(part)}
	if err := transformer.Unmarshal(data, &value); err != nil {
		return err
	}
	part.CacheControl = value.CacheControl
	return nil
}

func (tool *Tool) UnmarshalJSON(data []byte) error {
	type plainTool Tool
	value := struct {
		*plainTool
		CacheControl *CacheControl `json:"cache_control"`
	}{plainTool: (*plainTool)(tool)}
	if err := transformer.Unmarshal(data, &value); err != nil {
		return err
	}
	tool.CacheControl = value.CacheControl
	return nil
}

func (call *ToolCall) UnmarshalJSON(data []byte) error {
	type plainCall ToolCall
	value := struct {
		*plainCall
		CacheControl *CacheControl `json:"cache_control"`
	}{plainCall: (*plainCall)(call)}
	if err := transformer.Unmarshal(data, &value); err != nil {
		return err
	}
	call.CacheControl = value.CacheControl
	return nil
}
