package routing

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"

	switchyard "github.com/NVIDIA-NeMo/Switchyard/bindings/go"

	"yardmaster/internal/usage"
)

const maxStreamEvent = 16 << 20

type eventStream struct {
	writer    http.ResponseWriter
	format    string
	committed bool
	terminal  bool
	broken    bool
	content   bool
}

func (s *eventStream) write(ctx context.Context, event json.RawMessage) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var fields struct {
		Type string `json:"type"`
	}
	_ = json.Unmarshal(event, &fields)
	if !s.committed {
		s.committed = true
		s.writer.Header().Set("Content-Type", "text/event-stream")
		s.writer.Header().Set("Cache-Control", "no-store")
	}
	var err error
	if fields.Type != "" && s.format != switchyard.FormatOpenAIChat {
		_, err = fmt.Fprintf(s.writer, "event: %s\n", fields.Type)
	}
	if err == nil {
		for _, line := range bytes.Split(event, []byte("\n")) {
			if _, err = fmt.Fprintf(s.writer, "data: %s\n", line); err != nil {
				break
			}
		}
	}
	if err == nil {
		_, err = io.WriteString(s.writer, "\n")
	}
	if err == nil {
		err = http.NewResponseController(s.writer).Flush()
	}
	if err != nil {
		s.broken = true
	}
	return err
}

func terminalEvent(event json.RawMessage) string {
	var fields struct {
		Type  string          `json:"type"`
		Error json.RawMessage `json:"error"`
	}
	_ = json.Unmarshal(event, &fields)
	switch fields.Type {
	case "response.completed", "response.incomplete", "message_stop":
		return "end"
	case "response.failed", "error":
		return "error"
	}
	if len(fields.Error) > 0 && string(fields.Error) != "null" {
		return "error"
	}
	return ""
}

func (s *eventStream) fail(ctx context.Context, rejected *Failure) {
	if !s.committed || s.broken || s.terminal || ctx.Err() != nil {
		return
	}
	event := map[string]any{"error": map[string]string{"type": rejected.Code, "message": rejected.Message}}
	switch s.format {
	case switchyard.FormatOpenAIResponses:
		event = map[string]any{"type": "error", "code": rejected.Code, "message": rejected.Message}
	case switchyard.FormatAnthropicMessages:
		event["type"] = "error"
	}
	data, _ := json.Marshal(event)
	s.terminal = s.write(ctx, data) == nil
}

func (s *routerSet) callStream(ctx context.Context, keys keySnapshot, name, tier string, batch *usage.Batch, request, extensions json.RawMessage, down *eventStream) *Failure {
	target, ok := s.targets[name]
	if !ok {
		return failure(http.StatusInternalServerError, "router_error", "The router selected an unknown target.")
	}
	client := s.clients[target.spec.Client]
	body, err := wireRequest(client, target, request, "answer", true, "completion")
	if err != nil {
		return failure(http.StatusInternalServerError, "router_error", "Could not prepare the streamed request.")
	}
	key := keys[client.spec.KeyEnv]
	rejected := executeCandidate(ctx, client, key, endpoint(client.spec.Format), body, func() *usage.Attempt {
		return batch.Dispatch(name, target.spec.ModelID, "answer", tier)
	}, func(resp *http.Response, attempt *usage.Attempt) *Failure {
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			data, _ := readProviderBody(resp)
			attempt.Observe(client.spec.Format, data, false)
			return redact(classify(client.spec.Format, resp.StatusCode, data, resp.Header.Get("Retry-After")), key)
		}
		defer resp.Body.Close()
		mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
		if err != nil || mediaType != "text/event-stream" {
			attempt.Outcome = "protocol_error"
			return streamFailure(down, false)
		}
		translator, err := switchyard.NewStreamTranslator(client.spec.Format, down.format, extensions)
		if err != nil {
			return failure(http.StatusInternalServerError, "router_error", "Could not open the stream translator.")
		}
		defer translator.Close()
		rejected := translateStream(ctx, resp.Body, translator, down, attempt, client.spec.Format)
		if rejected == nil || down.content {
			batch.Candidate(attempt)
		}
		if rejected != nil && attempt.Outcome == "unknown" {
			attempt.Outcome = "protocol_error"
			if ctx.Err() != nil {
				attempt.Outcome = "cancelled"
			}
		}
		return rejected
	})
	if rejected != nil && down.committed {
		down.fail(ctx, rejected)
		rejected.fallback, rejected.retry = false, false
	}
	return rejected
}

func translateStream(ctx context.Context, source io.Reader, translator *switchyard.StreamTranslator, down *eventStream, attempt *usage.Attempt, sourceFormat string) *Failure {
	reader := bufio.NewScanner(source)
	reader.Buffer(make([]byte, 4096), maxStreamEvent)
	var event bytes.Buffer
	var held []json.RawMessage
	emit := func(events []json.RawMessage) error {
		for _, data := range events {
			if terminalEvent(data) == "end" {
				held = append(held, data)
			} else if err := down.write(ctx, data); err != nil {
				return err
			} else if conveysAnswer(data) {
				down.content = true
			}
		}
		return nil
	}
	for reader.Scan() {
		line := reader.Bytes()
		if value, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			value = bytes.TrimPrefix(value, []byte(" "))
			if event.Len()+len(value)+1 > maxStreamEvent {
				return streamFailure(down, false)
			}
			if event.Len() != 0 {
				event.WriteByte('\n')
			}
			event.Write(value)
			continue
		}
		if len(line) != 0 || event.Len() == 0 {
			continue
		}
		data := event.Bytes()
		if bytes.Equal(data, []byte("[DONE]")) {
			translator.DoneMarker()
			event.Reset()
			break
		}
		attempt.Observe(sourceFormat, data, false)
		if !json.Valid(data) {
			return streamFailure(down, false)
		}
		if terminalEvent(data) == "error" {
			attempt.Outcome = "provider_error"
			if rejected := classify(sourceFormat, 200, data, ""); rejected != nil {
				rejected.fallback = rejected.fallback && !down.committed
				rejected.retry = rejected.retry && !down.committed
				return rejected
			}
			return streamFailure(down, false)
		}
		events, err := translator.Translate(data)
		if err != nil || emit(events) != nil {
			return streamFailure(down, false)
		}
		event.Reset()
	}
	if err := reader.Err(); err != nil {
		return streamFailure(down, !errors.Is(err, bufio.ErrTooLong))
	}
	if event.Len() != 0 {
		return streamFailure(down, true)
	}
	closing, err := translator.Finish()
	if err != nil {
		return streamFailure(down, true)
	}
	if emit(closing) != nil {
		return streamFailure(down, false)
	}
	if down.format == switchyard.FormatOpenAIChat {
		held = []json.RawMessage{json.RawMessage("[DONE]")}
	}
	if len(held) != 0 && down.write(ctx, held[0]) != nil {
		return streamFailure(down, false)
	}
	down.terminal = true
	if attempt.Tokens.Prompt != nil && attempt.Tokens.Completion != nil {
		attempt.Usage = "final"
	}
	return nil
}

func streamFailure(down *eventStream, retry bool) *Failure {
	result := upstreamFailure()
	result.fallback = !down.committed
	result.retry = retry && !down.committed
	return result
}

func conveysAnswer(event json.RawMessage) bool {
	var data struct {
		Type    string `json:"type"`
		Choices []struct {
			Delta struct {
				Content   string            `json:"content"`
				Reasoning string            `json:"reasoning_content"`
				ToolCalls []json.RawMessage `json:"tool_calls"`
			} `json:"delta"`
		} `json:"choices"`
	}
	if json.Unmarshal(event, &data) != nil {
		return false
	}
	switch data.Type {
	case "content_block_delta", "response.output_text.delta", "response.function_call_arguments.delta",
		"response.refusal.delta", "response.reasoning_summary_text.delta":
		return true
	}
	for _, choice := range data.Choices {
		if choice.Delta.Content != "" || choice.Delta.Reasoning != "" || len(choice.Delta.ToolCalls) > 0 {
			return true
		}
	}
	return false
}
