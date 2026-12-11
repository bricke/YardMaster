package routing

import (
	"net/url"
	"slices"
	"strings"
)

func isOpenAITarget(base *url.URL, model string) bool {
	host := strings.ToLower(base.Hostname())
	if host == "api.openai.com" || strings.HasSuffix(host, ".openai.azure.com") {
		return true
	}
	name := strings.ToLower(model[strings.LastIndexByte(model, '/')+1:])
	return (strings.HasPrefix(name, "gpt-") && !strings.HasPrefix(name, "gpt-oss")) ||
		strings.HasPrefix(name, "codex-") ||
		(len(name) > 1 && name[0] == 'o' && name[1] >= '0' && name[1] <= '9')
}

// normalizeResponsesReasoning mirrors Switchyard's ResponsesReasoningPolicy::Auto.
func normalizeResponsesReasoning(body map[string]any, base *url.URL, model string) {
	input, ok := body["input"].([]any)
	if !ok {
		return
	}
	openAI := isOpenAITarget(base, model)
	store, configured := body["store"].(bool)
	body["input"] = slices.DeleteFunc(input, func(value any) bool {
		item, ok := value.(map[string]any)
		if !ok || item["type"] != "reasoning" {
			return false
		}
		id, _ := item["id"].(string)
		hasStoredID := (!configured || store) && id != ""
		encrypted, _ := item["encrypted_content"].(string)
		if openAI {
			if strings.HasPrefix(encrypted, "switchyard:anthropic-thinking:v1:") || (encrypted == "" && !hasStoredID) {
				return true
			}
			item["content"] = []any{}
			return false
		}
		content, _ := item["content"].([]any)
		summary, _ := item["summary"].([]any)
		hasPlaintext := len(content) > 0 || len(summary) > 0
		if encrypted == "" {
			return !hasPlaintext && !hasStoredID
		}
		delete(item, "encrypted_content")
		return !hasPlaintext
	})
}
