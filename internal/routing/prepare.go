package routing

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	switchyard "github.com/NVIDIA-NeMo/Switchyard/bindings/go"
)

func decodeObject(raw []byte) (map[string]any, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var body map[string]any
	if err := decoder.Decode(&body); err != nil {
		return nil, err
	}
	if body == nil {
		return nil, errors.New("request is not an object")
	}
	return body, nil
}

// prepareRequest adapts the normalized candidate, including preserved same-format input.
func prepareRequest(raw json.RawMessage, target, prompt string) (json.RawMessage, error) {
	request, err := decodeObject(raw)
	if err != nil {
		return nil, err
	}
	request["model"] = target
	if prompt != "" {
		instructions, _ := request["instructions"].([]any)
		request["instructions"] = append([]any{map[string]any{
			"role": "system", "content": []any{map[string]any{"type": "text", "text": prompt}},
		}}, instructions...)
	}
	preservation, _ := request["preservation"].(map[string]any)
	bodies, _ := preservation["requests"].(map[string]any)
	for format, raw := range bodies {
		body, ok := raw.(map[string]any)
		if !ok || !slices.Contains([]string{
			switchyard.FormatOpenAIChat, switchyard.FormatOpenAIResponses, switchyard.FormatAnthropicMessages,
		}, format) {
			delete(bodies, format)
			continue
		}
		body["model"] = target
		if prompt != "" && !prependPreservedPrompt(body, format, prompt) {
			delete(bodies, format)
		}
	}
	return json.Marshal(request)
}

func prependPreservedPrompt(body map[string]any, format, prompt string) bool {
	switch format {
	case switchyard.FormatOpenAIChat:
		messages, ok := body["messages"].([]any)
		if !ok && body["messages"] != nil {
			return false
		}
		body["messages"] = append([]any{map[string]any{"role": "system", "content": prompt}}, messages...)
	case switchyard.FormatOpenAIResponses:
		return prependText(body, "instructions", prompt)
	case switchyard.FormatAnthropicMessages:
		delete(body, "switchyard_anthropic_request")
		if system, ok := body["system"].([]any); ok {
			body["system"] = append([]any{map[string]any{"type": "text", "text": prompt}}, system...)
		} else {
			return prependText(body, "system", prompt)
		}
	}
	return true
}

func prependText(body map[string]any, field, prompt string) bool {
	switch value := body[field].(type) {
	case nil:
		body[field] = prompt
	case string:
		if value != "" {
			prompt += "\n\n" + value
		}
		body[field] = prompt
	default:
		return false
	}
	return true
}

func cleanAnthropicBody(body map[string]any) {
	delete(body, "reasoning_effort")
	delete(body, "context_management")
	tools, _ := body["tools"].([]any)
	for _, item := range tools {
		tool, _ := item.(map[string]any)
		if strict, ok := tool["strict"].(bool); ok && !strict {
			delete(tool, "strict")
		}
	}
	messages, _ := body["messages"].([]any)
	for _, item := range messages {
		message, _ := item.(map[string]any)
		if blocks, ok := message["content"].([]any); ok {
			filtered := slices.DeleteFunc(blocks, func(value any) bool {
				block, _ := value.(map[string]any)
				signature, _ := block["signature"].(string)
				return block["type"] == "thinking" && signature == ""
			})
			if len(filtered) == 0 && len(blocks) > 0 {
				message["content"] = ""
			} else {
				message["content"] = filtered
			}
		}
	}
}

func flattenNamespaces(body map[string]any) {
	qualify := func(item map[string]any, namespace string) {
		if name, ok := item["name"].(string); ok && namespace != "" && !strings.HasPrefix(name, namespace+"__") {
			item["name"] = namespace + "__" + name
		}
	}
	flattenCall := func(item map[string]any) {
		if namespace, ok := item["namespace"].(string); ok {
			delete(item, "namespace")
			qualify(item, namespace)
		}
	}
	items, _ := body["input"].([]any)
	for _, value := range items {
		item, _ := value.(map[string]any)
		if item["type"] == "function_call" {
			flattenCall(item)
		}
	}
	if choice, _ := body["tool_choice"].(map[string]any); choice["type"] == "function" {
		flattenCall(choice)
	}
	if tools, ok := body["tools"].([]any); ok {
		out := make([]any, 0, len(tools))
		push := func(value any, namespace string) {
			item, _ := value.(map[string]any)
			if item["type"] == "function" {
				qualify(item, namespace)
				if _, ok := item["description"].(string); !ok {
					item["description"] = ""
				}
			}
			out = append(out, value)
		}
		for _, value := range tools {
			item, _ := value.(map[string]any)
			if children, ok := item["tools"].([]any); ok && item["type"] == "namespace" {
				namespace, _ := item["name"].(string)
				for _, child := range children {
					push(child, namespace)
				}
			} else {
				push(value, "")
			}
		}
		body["tools"] = out
	}
}
