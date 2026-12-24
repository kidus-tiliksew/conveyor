// Package inprocess executes the small always-on pipeline stages directly in
// conveyord. Operator-owned coding agents remain outside this package.
package inprocess

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image/gif"
	"io"
	"math/rand/v2"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/lineagecontext"
	"github.com/kidus-tiliksew/conveyor/internal/redact"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

type Result struct {
	Output            string
	Model             string
	TokensIn          int64
	TokensOut         int64
	Transcript        []byte
	Redactions        core.RedactionStats
	Diagnostic        *Diagnostic
	FunctionCalls     []FunctionCall
	ResponseItems     []json.RawMessage
	ToolCallsExecuted int
	// DocumentReads names each confirmed document whose whole text a corpus
	// read put before the model in this run, once each (component-triage rule 10).
	DocumentReads []DocumentRead
	// NeutralVerdict marks an Output that the triage loop wrote in place of a
	// model verdict (component-triage rule 6). It never comes from model text.
	NeutralVerdict bool
}

// DocumentRead identifies one document that a corpus read returned. Kind is a
// task context kind, because a requirement and a design can share an ID.
type DocumentRead struct {
	Kind string
	ID   string
}

type Diagnostic struct {
	Phase           string   `json:"phase"`
	Provider        string   `json:"provider"`
	Endpoint        string   `json:"endpoint"`
	Model           string   `json:"model"`
	AttachmentCount int      `json:"attachment_count"`
	AttachmentTypes []string `json:"attachment_types,omitempty"`
	Attempts        int      `json:"attempts,omitempty"`
	HTTPStatus      int      `json:"http_status,omitempty"`
	ProviderCode    string   `json:"provider_code,omitempty"`
	UpstreamRequest string   `json:"upstream_request_id,omitempty"`
	Retryable       bool     `json:"retryable"`
}

type AttachmentKind string

const (
	AttachmentImage    AttachmentKind = "image"
	AttachmentDocument AttachmentKind = "document"
	AttachmentAudio    AttachmentKind = "audio"
)

type Attachment struct {
	ID          string
	Name        string
	ContentType string
	Kind        AttachmentKind
	Content     []byte
}

type Input struct {
	ContextFreshness core.ContextFreshness
	// CheckPreparedText charges generated attachment text before any Responses call.
	// The caller owns the byte allowance; nil preserves non-triage behavior.
	CheckPreparedText         func(Attachment, int) error
	Prompt                    string
	Effort                    string
	Attachments               []Attachment
	OutputSchema              *OutputSchema
	Tools                     []FunctionTool
	Continuation              *Continuation
	ServedRequirementSnapshot []core.ServedRequirementContext
	GovernanceSnapshot        *core.GovernanceSnapshot
	// PromptRequirementIDs names the served requirements whose text the triage
	// prompt carries. Only triage sets it (component-triage rule 10).
	PromptRequirementIDs []string
}

// FunctionTool is one strict native Responses API function declaration.
type FunctionTool struct {
	Type        string         `json:"type"`
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
	Strict      bool           `json:"strict"`
}

// FunctionCall is an executable function_call output item.
type FunctionCall struct {
	CallID        string
	Name          string
	ArgumentsJSON string
}

// FunctionCallOutput is appended after the response item that requested it.
type FunctionCallOutput struct {
	CallID string
	Output string
}

// Continuation carries the complete prior provider item history and the
// outputs produced for the latest function calls. The client prepends the
// original user input and never relies on previous_response_id.
type Continuation struct {
	ResponseItems       []json.RawMessage
	FunctionCallOutputs []FunctionCallOutput
}

// OutputSchema requests a strict Responses-compatible JSON-schema result.
// Role-specific packages own the schema and interpretation of output_text.
type OutputSchema struct {
	Name   string
	Schema map[string]any
}

type Agent interface {
	Run(context.Context, string, Input) (Result, error)
}

type OpenAI struct {
	APIKey           string
	BaseURL          string
	Client           *http.Client
	RedactionSecrets redact.SecretSource
	// RetryDelay overrides the transient-failure backoff base; zero uses the
	// default. Tests set it to keep retries fast.
	RetryDelay time.Duration
}

const (
	responsesMaxAttempts = 6
	responsesRetryDelay  = 2 * time.Second
)

// Run calls the provider and sanitises what the caller will store: every
// return path passes through one sanitiser, so the stage error and Diagnostic
// hold only redacted provider text and the endpoint's host
// (req-security-boundaries REQ-2, REQ-3; component-triage).
func (client *OpenAI) Run(ctx context.Context, model string, input Input) (Result, error) {
	result, err := client.run(ctx, model, input)
	return client.sanitiseResult(ctx, model, result, err)
}

func (client *OpenAI) endpoint() string {
	endpoint := strings.TrimRight(client.BaseURL, "/")
	if endpoint == "" {
		return "https://api.openai.com/v1"
	}
	return endpoint
}

func (client *OpenAI) run(ctx context.Context, model string, input Input) (Result, error) {
	endpoint := client.endpoint()
	endpointHost := responseEndpointHost(endpoint)
	diagnostic := requestDiagnostic(model, endpointHost, input.Attachments)
	if strings.TrimSpace(client.APIKey) == "" {
		diagnostic.Phase = "client_validation"
		return Result{Diagnostic: &diagnostic}, fmt.Errorf("Responses API (%s) client validation failed for model %q: CONVEYOR_LLM_API_KEY is required for in-process stages (CONVEYOR_API_KEY is a deprecated fallback)", endpointHost, model)
	}
	if input.OutputSchema != nil && (strings.TrimSpace(input.OutputSchema.Name) == "" || input.OutputSchema.Schema == nil) {
		diagnostic.Phase = "client_validation"
		return Result{Diagnostic: &diagnostic}, fmt.Errorf("Responses API (%s) client validation failed for model %q: structured output requires a schema name and JSON schema", endpointHost, model)
	}
	for _, tool := range input.Tools {
		if tool.Type != "function" || strings.TrimSpace(tool.Name) == "" || tool.Parameters == nil {
			diagnostic.Phase = "client_validation"
			return Result{Diagnostic: &diagnostic}, fmt.Errorf("Responses API (%s) client validation failed for model %q: native function tools require type, name, and parameters", endpointHost, model)
		}
	}
	input.Attachments = append([]Attachment(nil), input.Attachments...)
	if phase, err := validateImageInputs(model, endpointHost, input.Attachments); err != nil {
		diagnostic.Phase = phase
		requestValue := map[string]any{"model": model, "attachment_summary": diagnostic, "store": false}
		transcript, stats, redactErr := client.auditEnvelope(ctx, requestValue, map[string]any{"diagnostic": diagnostic})
		if redactErr != nil {
			return Result{Diagnostic: &diagnostic}, redactErr
		}
		return Result{Transcript: transcript, Redactions: stats, Diagnostic: &diagnostic}, err
	}
	content := []map[string]any{{"type": "input_text", "text": input.Prompt}}
	auditContent := []map[string]any{{"type": "input_text", "text": input.Prompt}}
	for _, attachment := range input.Attachments {
		dataURL := "data:" + attachment.ContentType + ";base64," + base64.StdEncoding.EncodeToString(attachment.Content)
		metadata := fmt.Sprintf("[binary omitted: artifact %s, %s, %d bytes]", attachment.ID, attachment.ContentType, len(attachment.Content))
		switch attachment.Kind {
		case AttachmentImage:
			content = append(content, map[string]any{"type": "input_image", "image_url": dataURL, "detail": "auto"})
			auditContent = append(auditContent, map[string]any{"type": "input_image", "image_url": metadata})
		case AttachmentDocument:
			mediaType := documentWireMediaType(attachment.ContentType)
			dataURL = "data:" + mediaType + ";base64," + base64.StdEncoding.EncodeToString(attachment.Content)
			metadata = fmt.Sprintf("[binary omitted: artifact %s, %s, %d bytes]", attachment.ID, mediaType, len(attachment.Content))
			content = append(content, map[string]any{"type": "input_file", "filename": attachment.Name, "file_data": dataURL})
			auditContent = append(auditContent, map[string]any{"type": "input_file", "filename": attachment.Name, "file_data": metadata})
		case AttachmentAudio:
			transcript, err := client.transcribe(ctx, endpoint, attachment)
			if err != nil {
				diagnostic.Phase = "attachment_preparation"
				failure := fmt.Errorf("transcribe artifact %s (%s): %w", attachment.ID, attachment.Name, withoutEndpointURL(err, endpointHost))
				audit, stats, redactErr := client.auditEnvelope(ctx, map[string]any{"model": model, "input": auditContent, "store": false}, map[string]any{"diagnostic": diagnostic, "error": failure.Error()})
				if redactErr != nil {
					return Result{Diagnostic: &diagnostic}, redactErr
				}
				return Result{Transcript: audit, Redactions: stats, Diagnostic: &diagnostic}, failure
			}
			heading := fmt.Sprintf("# Audio attachment: %s (artifact %s)", strconv.Quote(attachment.Name), attachment.ID)
			text := heading + "\n\n" + lineagecontext.RenderUntrustedBlock("Audio transcript", "audio artifact "+attachment.ID, transcript)
			if input.CheckPreparedText != nil {
				if err := input.CheckPreparedText(attachment, len(text)); err != nil {
					diagnostic.Phase = "attachment_text_budget"
					audit, stats, redactErr := client.auditEnvelope(ctx, map[string]any{"model": model, "attachment_summary": diagnostic, "store": false}, map[string]any{"diagnostic": diagnostic, "error": err.Error(), "provider_call_skipped": true})
					if redactErr != nil {
						return Result{Diagnostic: &diagnostic}, redactErr
					}
					return Result{Transcript: audit, Redactions: stats, Diagnostic: &diagnostic}, err
				}
			}
			content = append(content, map[string]any{"type": "input_text", "text": text})
			auditContent = append(auditContent, map[string]any{"type": "input_text", "text": fmt.Sprintf("%s\n\n[transcript supplied to model; %d characters]", heading, len(transcript))})
		default:
			diagnostic.Phase = "attachment_preparation"
			failure := fmt.Errorf("unsupported attachment kind %q for artifact %s", attachment.Kind, attachment.ID)
			audit, stats, redactErr := client.auditEnvelope(ctx, map[string]any{"model": model, "input": auditContent, "store": false}, map[string]any{"diagnostic": diagnostic, "error": failure.Error()})
			if redactErr != nil {
				return Result{Diagnostic: &diagnostic}, redactErr
			}
			return Result{Transcript: audit, Redactions: stats, Diagnostic: &diagnostic}, failure
		}
	}
	requestInput := []any{map[string]any{"role": "user", "content": content}}
	auditInput := []any{map[string]any{"role": "user", "content": auditContent}}
	if input.Continuation != nil {
		for _, item := range input.Continuation.ResponseItems {
			requestInput = append(requestInput, item)
			auditInput = append(auditInput, item)
		}
		for _, output := range input.Continuation.FunctionCallOutputs {
			item := map[string]any{"type": "function_call_output", "call_id": output.CallID, "output": output.Output}
			requestInput = append(requestInput, item)
			auditInput = append(auditInput, item)
		}
	}
	requestValue := responsesRequestEnvelope(model, requestInput, input.Effort, input.OutputSchema, input.Tools)
	auditRequestValue := responsesRequestEnvelope(model, auditInput, input.Effort, input.OutputSchema, input.Tools)
	body, _ := json.Marshal(requestValue)
	httpClient := client.Client
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 2 * time.Hour}
	}
	attempt := func() ([]byte, int, string, string, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+"/responses", bytes.NewReader(body))
		if err != nil {
			return nil, 0, "", "", err
		}
		req.Header.Set("Authorization", "Bearer "+client.APIKey)
		req.Header.Set("Content-Type", "application/json")
		if err := store.CheckWorkspaceRun(ctx); err != nil {
			return nil, 0, "", "", err
		}
		response, err := github.GatedClient(ctx, httpClient).Do(req)
		if err != nil {
			return nil, 0, "", "", err
		}
		defer response.Body.Close()
		raw, err := io.ReadAll(io.LimitReader(response.Body, 32<<20))
		if err != nil {
			return nil, 0, "", response.Header.Get("x-request-id"), err
		}
		requestID := response.Header.Get("x-request-id")
		if requestID == "" {
			requestID = response.Header.Get("request-id")
		}
		return raw, response.StatusCode, response.Status, requestID, nil
	}
	// A transient upstream failure (network error, 429, 5xx) would otherwise
	// halt the pipeline at the human gate with zero tokens generated, so it
	// retries a bounded number of times before the job fails. The schedule is
	// exponential with jitter (base 2s: ~2s, 4s, 8s, 16s, 32s) so the window
	// spans over a minute and rides out upstream 500 bursts; stage routes
	// carry far longer timeouts and bound total time through ctx. Providers
	// also deliver failures inside HTTP 200 envelopes (body status "failed"
	// with an error object) or as "completed" responses that carry only
	// reasoning items and no final message, so retry classification must read
	// the body, not just the status code.
	var raw []byte
	var statusCode int
	var status string
	var requestID string
	var err error
	attempts := 0
	for try := 1; ; try++ {
		attempts = try
		raw, statusCode, status, requestID, err = attempt()
		if refused := github.RequestRefused(err); refused != nil {
			// Background work of a workspace that stopped. The refusal alone
			// is returned, because a redirect's error names the endpoint.
			return Result{}, refused
		}
		// The audit transcript records this error too, and a credential in the
		// endpoint's path is not a known value the redactor could find.
		err = withoutEndpointURL(err, endpointHost)
		transient := err != nil || statusCode == http.StatusTooManyRequests || statusCode >= 500
		contextExceeded := responseContextExceeded(raw)
		if contextExceeded {
			transient = false
		}
		if !contextExceeded && !transient && statusCode >= 200 && statusCode < 300 {
			if failure, failed := embeddedResponseFailure(raw); failed {
				if failure.retryable() {
					transient = true
				}
			} else if missingUsableOutput(raw) {
				transient = true
			}
		}
		if !transient || try >= responsesMaxAttempts {
			break
		}
		base := client.RetryDelay
		if base <= 0 {
			base = responsesRetryDelay
		}
		delay := base << (try - 1)
		delay += rand.N(delay/2 + 1)
		select {
		case <-ctx.Done():
			return Result{}, ctx.Err()
		case <-time.After(delay):
		}
	}
	diagnostic.Attempts = attempts
	diagnostic.HTTPStatus = statusCode
	diagnostic.UpstreamRequest = requestID
	diagnostic.ProviderCode = providerErrorCode(raw)
	if err != nil {
		diagnostic.Phase = "retry_exhausted"
		diagnostic.Retryable = true
		transcript, stats, redactErr := client.auditEnvelope(ctx, auditRequestValue, map[string]any{"diagnostic": diagnostic, "transport_error": err.Error()})
		if redactErr != nil {
			return Result{Diagnostic: &diagnostic}, redactErr
		}
		return Result{Transcript: transcript, Redactions: stats, Diagnostic: &diagnostic}, fmt.Errorf("Responses API (%s) request for model %q exhausted %d attempts after a transport failure: %w", endpointHost, model, attempts, err)
	}
	var responseValue any
	if json.Unmarshal(raw, &responseValue) != nil {
		responseValue = string(raw)
	}
	var embedded *responseFailure
	var decoded responsesBody
	var decodeErr error
	outputText := ""
	if responseContextExceeded(raw) {
		diagnostic.Phase = "context_window_exceeded"
	} else if statusCode < 200 || statusCode >= 300 {
		diagnostic.Retryable = statusCode == http.StatusTooManyRequests || statusCode >= 500
		if input.OutputSchema != nil && structuredOutputRejected(raw) {
			diagnostic.Phase = "structured_output_unsupported"
		} else if diagnostic.Retryable && attempts >= responsesMaxAttempts {
			diagnostic.Phase = "retry_exhausted"
		} else {
			diagnostic.Phase = "provider_response"
		}
	} else if failure, failed := embeddedResponseFailure(raw); failed {
		embedded = &failure
		diagnostic.Retryable = failure.retryable()
		if input.OutputSchema != nil && !diagnostic.Retryable && structuredOutputRejected(raw) {
			diagnostic.Phase = "structured_output_unsupported"
		} else if diagnostic.Retryable && attempts >= responsesMaxAttempts {
			diagnostic.Phase = "retry_exhausted"
		} else {
			diagnostic.Phase = "provider_response"
		}
	} else if decodeErr = json.Unmarshal(raw, &decoded); decodeErr != nil {
		diagnostic.Phase = "response_validation"
	} else if outputText = decoded.outputText(); outputText == "" && len(decoded.functionCalls()) == 0 {
		diagnostic.Retryable = true
		if attempts >= responsesMaxAttempts {
			diagnostic.Phase = "retry_exhausted"
		} else {
			diagnostic.Phase = "response_validation"
		}
	} else {
		diagnostic.Phase = "completed"
	}
	transcript, stats, redactErr := client.auditEnvelope(ctx, auditRequestValue, map[string]any{"response": responseValue, "diagnostic": diagnostic})
	if redactErr != nil {
		return Result{Diagnostic: &diagnostic}, redactErr
	}
	if diagnostic.Phase == "context_window_exceeded" {
		return Result{Transcript: transcript, Redactions: stats, Diagnostic: &diagnostic}, fmt.Errorf("Responses API (%s) context_window_exceeded for model %q after %d attempt(s): provider rejected input that exceeds its context window; inspect assembled context size and model limits before retrying; preserve governing authority when reducing context", endpointHost, model, attempts)
	}
	if statusCode < 200 || statusCode >= 300 {
		details := ""
		if diagnostic.UpstreamRequest != "" {
			details += " request_id=" + diagnostic.UpstreamRequest
		}
		if diagnostic.ProviderCode != "" {
			details += " provider_code=" + diagnostic.ProviderCode
		}
		message, messageStats, messageErr := client.providerMessage(ctx, raw)
		if messageErr != nil {
			return Result{Transcript: transcript, Redactions: stats, Diagnostic: &diagnostic}, messageErr
		}
		// The error text is a second stored copy of the provider's message, so
		// its removals join the counts this call's transcript record carries
		// (req-security-boundaries AC-3.1; component-triage).
		stats.Add(messageStats)
		if message != "" {
			details += " provider_message=" + message
		}
		if diagnostic.Phase == "structured_output_unsupported" {
			return Result{Transcript: transcript, Redactions: stats, Diagnostic: &diagnostic}, fmt.Errorf("Responses API (%s) provider rejected the required structured output schema for model %q: %s%s", endpointHost, model, status, details)
		}
		return Result{Transcript: transcript, Redactions: stats, Diagnostic: &diagnostic}, fmt.Errorf("Responses API (%s) %s for model %q after %d attempt(s): %s%s", endpointHost, diagnostic.Phase, model, attempts, status, details)
	}
	if embedded != nil {
		details := ""
		if diagnostic.UpstreamRequest != "" {
			details += " request_id=" + diagnostic.UpstreamRequest
		}
		if diagnostic.Phase == "structured_output_unsupported" {
			return Result{Transcript: transcript, Redactions: stats, Diagnostic: &diagnostic}, fmt.Errorf("Responses API (%s) provider could not honor the required structured output schema for model %q: %s%s", endpointHost, model, embedded.describe(), details)
		}
		return Result{Transcript: transcript, Redactions: stats, Diagnostic: &diagnostic}, fmt.Errorf("Responses API (%s) %s for model %q after %d attempt(s): %s%s", endpointHost, diagnostic.Phase, model, attempts, embedded.describe(), details)
	}
	if decodeErr != nil {
		return Result{Transcript: transcript, Redactions: stats, Diagnostic: &diagnostic}, fmt.Errorf("decode Responses API result for model %q: %w", model, decodeErr)
	}
	if outputText == "" && len(decoded.functionCalls()) == 0 {
		return Result{Transcript: transcript, Redactions: stats, Diagnostic: &diagnostic}, fmt.Errorf("Responses API (%s) returned no output_text for model %q after %d attempt(s): provider completed with reasoning-only or empty output", endpointHost, model, attempts)
	}
	return Result{Output: outputText, Model: decoded.Model, TokensIn: decoded.Usage.InputTokens, TokensOut: decoded.Usage.OutputTokens, Transcript: transcript, Redactions: stats, Diagnostic: &diagnostic, FunctionCalls: decoded.functionCalls(), ResponseItems: decoded.responseItems()}, nil
}

// responsesBody is the successful Responses API shape the pipeline consumes:
// the concatenated output_text parts of the final message item.
type responsesBody struct {
	Model  string            `json:"model"`
	Output []json.RawMessage `json:"output"`
	Usage  struct {
		InputTokens  int64 `json:"input_tokens"`
		OutputTokens int64 `json:"output_tokens"`
	} `json:"usage"`
}

func (body responsesBody) outputText() string {
	for index := len(body.Output) - 1; index >= 0; index-- {
		var item struct {
			Type    string `json:"type"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		}
		if json.Unmarshal(body.Output[index], &item) != nil || item.Type != "message" {
			continue
		}
		var output strings.Builder
		for _, part := range item.Content {
			if part.Type == "output_text" {
				output.WriteString(part.Text)
			}
		}
		return output.String()
	}
	return ""
}

func (body responsesBody) functionCalls() []FunctionCall {
	calls := make([]FunctionCall, 0)
	for _, raw := range body.Output {
		var item struct {
			Type      string `json:"type"`
			CallID    string `json:"call_id"`
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		}
		if json.Unmarshal(raw, &item) == nil && item.Type == "function_call" {
			calls = append(calls, FunctionCall{CallID: item.CallID, Name: item.Name, ArgumentsJSON: item.Arguments})
		}
	}
	return calls
}

func (body responsesBody) responseItems() []json.RawMessage {
	items := make([]json.RawMessage, len(body.Output))
	for i := range body.Output {
		items[i] = append(json.RawMessage(nil), body.Output[i]...)
	}
	return items
}

// missingUsableOutput reports a well-formed 2xx body that carries neither final
// message text nor a function call. Observed reasoning-only results from
// x-ai/grok models are retried, while native tool turns proceed immediately.
func missingUsableOutput(raw []byte) bool {
	var decoded responsesBody
	if json.Unmarshal(raw, &decoded) != nil {
		return false
	}
	return decoded.outputText() == "" && len(decoded.functionCalls()) == 0
}

func responsesRequestEnvelope(model string, input any, effort string, outputSchema *OutputSchema, tools []FunctionTool) map[string]any {
	request := map[string]any{"model": model, "input": input, "store": false}
	if effort != "" {
		request["reasoning"] = map[string]any{"effort": effort}
	}
	if outputSchema != nil {
		request["text"] = map[string]any{"format": map[string]any{
			"type": "json_schema", "name": outputSchema.Name, "strict": true, "schema": outputSchema.Schema,
		}}
	}
	if len(tools) > 0 {
		request["tools"] = tools
	}
	return request
}

func structuredOutputRejected(raw []byte) bool {
	detail := strings.ToLower(string(raw))
	for _, marker := range []string{"structured output", "json_schema", "json schema", "response_format", "text.format", "unsupported_parameter", "schema is not supported"} {
		if strings.Contains(detail, marker) {
			return true
		}
	}
	return false
}

func requestDiagnostic(model, endpoint string, attachments []Attachment) Diagnostic {
	types := make([]string, 0, len(attachments))
	for _, attachment := range attachments {
		types = append(types, string(attachment.Kind)+":"+strings.ToLower(strings.TrimSpace(attachment.ContentType)))
	}
	sort.Strings(types)
	return Diagnostic{Phase: "request_preparation", Provider: "openai_responses", Endpoint: endpoint, Model: model, AttachmentCount: len(attachments), AttachmentTypes: types}
}

func responseEndpointHost(endpoint string) string {
	parsed, err := url.Parse(endpoint)
	if err != nil {
		return ""
	}
	return parsed.Hostname()
}

func validateImageInputs(model, endpoint string, attachments []Attachment) (string, error) {
	for i, attachment := range attachments {
		if attachment.Kind != AttachmentImage {
			continue
		}
		normalized, err := validateImageContent(attachment.ContentType, attachment.Content)
		if err != nil {
			return "attachment_validation", fmt.Errorf("Responses API (%s) image preparation failed for model %q: artifact %s (%s): %w", endpoint, model, attachment.ID, attachment.ContentType, err)
		}
		attachments[i].ContentType = normalized
	}
	return "", nil
}

func validateImageContent(contentType string, content []byte) (string, error) {
	normalized, err := core.ValidateArtifactMedia(contentType, content)
	if err != nil {
		return "", err
	}
	if !core.SupportedArtifactImage(normalized) {
		return "", fmt.Errorf("unsupported image media type")
	}
	if normalized == "image/gif" {
		decoded, err := gif.DecodeAll(bytes.NewReader(content))
		if err != nil {
			return "", err
		}
		if len(decoded.Image) != 1 {
			return "", fmt.Errorf("animated GIF images are not supported by the OpenAI Responses image-input contract")
		}
	}

	return normalized, nil
}

// responseFailure is a failure the provider delivered inside a 2xx transport
// envelope: the Responses API (and OpenRouter passing through upstream faults)
// returns HTTP 200 with body status "failed" plus an error object, or status
// "incomplete" when generation stopped early. Without body inspection these
// surface as misleading "no output_text" extraction errors and are never
// retried.
type responseFailure struct {
	status  string
	code    string
	message string
	reason  string
}

// retryable reports whether the same request may succeed on resubmission.
// Incomplete responses are deterministic (the same request hits the same
// output cap); a failed status without a contradicting code is treated as a
// server-side fault, matching the provider's own "you can retry" guidance.
func (f responseFailure) retryable() bool {
	if f.contextExceeded() || f.status == "incomplete" {
		return false
	}
	if f.code == "" {
		return true
	}
	return strings.Contains(f.code, "server_error") || strings.Contains(f.code, "rate_limit")
}

// Context-limit failures are deterministic even when a proxy labels them as
// server_error or rate_limit. Inspect error fields only: successful model output
// may legitimately discuss context limits and must not be classified as failure.
func (f responseFailure) contextExceeded() bool {
	code := strings.ToLower(f.code)
	for _, marker := range []string{"context_length_exceeded", "context_window_exceeded", "max_context_length_exceeded", "input_too_long", "prompt_too_long"} {
		if code == marker {
			return true
		}
	}
	message := strings.ToLower(f.message)
	for _, marker := range []string{
		"input exceeds the context window",
		"exceeds the model's context window",
		"maximum context length",
		"context length exceeded",
		"context window exceeded",
		"prompt is too long",
		"input is too long",
	} {
		if strings.Contains(message, marker) {
			return true
		}
	}
	return false
}

func responseContextExceeded(raw []byte) bool {
	failure, failed := embeddedResponseFailure(raw)
	return failed && failure.contextExceeded()
}

func (f responseFailure) describe() string {
	switch {
	case f.status == "incomplete" && f.reason != "":
		return fmt.Sprintf("response incomplete (%s)", f.reason)
	case f.status == "incomplete":
		return "response incomplete"
	}
	description := "response status \"failed\""
	if f.code != "" {
		description += " provider_code=" + f.code
	}
	if f.message != "" {
		description += ": " + f.message
	}
	return description
}

func embeddedResponseFailure(raw []byte) (responseFailure, bool) {
	var envelope struct {
		Status string `json:"status"`
		Error  *struct {
			Code    any    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
		IncompleteDetails *struct {
			Reason string `json:"reason"`
		} `json:"incomplete_details"`
	}
	if json.Unmarshal(raw, &envelope) != nil {
		return responseFailure{}, false
	}
	failed := envelope.Error != nil || envelope.Status == "failed" || envelope.Status == "incomplete"
	if !failed {
		return responseFailure{}, false
	}
	failure := responseFailure{status: envelope.Status}
	if envelope.Error != nil {
		if envelope.Error.Code != nil {
			failure.code = fmt.Sprint(envelope.Error.Code)
		}
		failure.message = envelope.Error.Message
	}
	if envelope.IncompleteDetails != nil {
		failure.reason = envelope.IncompleteDetails.Reason
	}
	return failure, true
}

func providerErrorCode(raw []byte) string {
	var envelope struct {
		Error struct {
			Code any `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &envelope) != nil || envelope.Error.Code == nil {
		return ""
	}
	return fmt.Sprint(envelope.Error.Code)
}

// providerErrorMessage reads error.message from the same top-level error
// object as providerErrorCode. A missing or non-string message is empty.
func providerErrorMessage(raw []byte) string {
	var envelope struct {
		Error struct {
			Message any `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &envelope) != nil {
		return ""
	}
	message, _ := envelope.Error.Message.(string)
	return message
}

// providerMessage returns the provider's error message for a stage error:
// redacted in full first, then collapsed to one line, then bounded to
// providerMessageLimit characters including the "..." marker
// (component-triage). It returns what redaction removed, by class.
func (client *OpenAI) providerMessage(ctx context.Context, raw []byte) (string, core.RedactionStats, error) {
	message := providerErrorMessage(raw)
	if strings.TrimSpace(message) == "" {
		return "", core.RedactionStats{}, nil
	}
	redactor, err := client.redactor(ctx)
	if err != nil {
		return "", core.RedactionStats{}, err
	}
	clean, stats := redactor.Redact(message)
	clean = strings.Join(strings.Fields(clean), " ")
	if runes := []rune(clean); len(runes) > providerMessageLimit {
		clean = string(runes[:providerMessageLimit-len("...")]) + "..."
	}
	return clean, stats, nil
}

const providerMessageLimit = 300

// documentWireMediaType returns the media type a document's data URL carries.
// A text/* type goes out as its trimmed, lowercase base type without
// parameters, because a provider refuses a data URL that carries a parameter
// such as charset. JSON, XML, RTF, and +json or +xml types go out as
// text/plain because some providers accept only PDF and text/* documents.
// Every other type keeps its recorded value, parameters included. The result
// sets only the request's data URL and its audit metadata (component-triage
// invariant 5).
func documentWireMediaType(contentType string) string {
	base := strings.ToLower(strings.TrimSpace(strings.Split(contentType, ";")[0]))
	if strings.HasPrefix(base, "text/") {
		return base
	}
	switch {
	case base == "application/json", base == "application/xml", base == "application/rtf",
		strings.HasSuffix(base, "+json"), strings.HasSuffix(base, "+xml"):
		return "text/plain"
	}
	return contentType
}

// sanitisedError carries redacted text while keeping its cause reachable, so
// errors.As and errors.Is still classify a budget overage or a cancellation.
type sanitisedError struct {
	text  string
	cause error
}

func (e *sanitisedError) Error() string { return e.text }
func (e *sanitisedError) Unwrap() error { return e.cause }

// withoutEndpointURL names the endpoint's host in place of the full URL a
// *url.Error prints. When err is the *url.Error itself, its cause skips that
// value, so the URL stays unreachable through Unwrap as well.
func withoutEndpointURL(err error, host string) error {
	var urlErr *url.Error
	if !errors.As(err, &urlErr) {
		return err
	}
	inner := withoutEndpointURL(urlErr.Err, host)
	text := strings.ReplaceAll(err.Error(), urlErr.Error(), urlErr.Op+" "+host+": "+inner.Error())
	cause := err
	if err == error(urlErr) {
		cause = inner
	}
	return &sanitisedError{text: text, cause: cause}
}

// sanitiseReadTimeout bounds the secret read that sanitising performs after a
// stage's own context has ended.
const sanitiseReadTimeout = 5 * time.Second

// sanitiseResult redacts the stage error and the Diagnostic, adding what it
// removed to the result's counts. The secret read ignores the stage's
// cancellation, so a cancelled or timed-out stage keeps its detail. When the
// read fails, the error becomes fixed text and the Diagnostic loses the fields
// that hold provider or caller text, so unredacted text never leaves Run.
func (client *OpenAI) sanitiseResult(ctx context.Context, model string, result Result, runErr error) (Result, error) {
	if runErr == nil && result.Diagnostic == nil {
		return result, nil
	}
	endpoint := client.endpoint()
	host := responseEndpointHost(endpoint)
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sanitiseReadTimeout)
	defer cancel()
	redactor, redactErr := client.redactor(readCtx)
	if redactErr != nil {
		if result.Diagnostic != nil {
			withheld := *result.Diagnostic
			withheld.ProviderCode, withheld.UpstreamRequest, withheld.AttachmentTypes = "", "", nil
			result.Diagnostic = &withheld
		}
		if runErr != nil {
			runErr = &sanitisedError{text: fmt.Sprintf("Responses API (%s) request for model %q failed; detail withheld because redaction is unavailable", host, model), cause: runErr}
		}
		return result, runErr
	}
	clean := func(value string) string {
		text, stats := redactor.Redact(value)
		result.Redactions.Add(stats)
		return text
	}
	if result.Diagnostic != nil {
		sanitised := *result.Diagnostic
		sanitised.Endpoint = clean(sanitised.Endpoint)
		sanitised.Model = clean(sanitised.Model)
		sanitised.ProviderCode = clean(sanitised.ProviderCode)
		sanitised.UpstreamRequest = clean(sanitised.UpstreamRequest)
		sanitised.AttachmentTypes = append([]string(nil), sanitised.AttachmentTypes...)
		for index, value := range sanitised.AttachmentTypes {
			sanitised.AttachmentTypes[index] = clean(value)
		}
		result.Diagnostic = &sanitised
	}
	if runErr == nil {
		return result, nil
	}
	original := runErr.Error()
	if text := clean(strings.ReplaceAll(original, endpoint, host)); text != original {
		runErr = &sanitisedError{text: text, cause: runErr}
	}
	return result, runErr
}

func (client *OpenAI) redactor(ctx context.Context) (*redact.Redactor, error) {
	return redact.WithSecrets(ctx, client.RedactionSecrets, []string{client.APIKey})
}

func (client *OpenAI) auditEnvelope(ctx context.Context, request, response any) ([]byte, core.RedactionStats, error) {
	envelope, _ := json.Marshal(map[string]any{"request": request, "result": response})
	redactor, err := client.redactor(ctx)
	if err != nil {
		return nil, core.RedactionStats{}, err
	}
	transcript, stats, err := redactor.RedactJSON(envelope)
	if err != nil {
		return nil, core.RedactionStats{}, err
	}
	return transcript, stats, nil
}

func (client *OpenAI) transcribe(ctx context.Context, endpoint string, attachment Attachment) (string, error) {
	endpointHost := responseEndpointHost(endpoint)
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	header := make(textproto.MIMEHeader)
	header.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename=%q`, attachment.Name))
	header.Set("Content-Type", attachment.ContentType)
	part, err := writer.CreatePart(header)
	if err != nil {
		return "", err
	}
	if _, err = part.Write(attachment.Content); err != nil {
		return "", err
	}
	if err = writer.WriteField("model", "gpt-4o-mini-transcribe"); err != nil {
		return "", err
	}
	if err = writer.Close(); err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+"/audio/transcriptions", &body)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+client.APIKey)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	if err := store.CheckWorkspaceRun(ctx); err != nil {
		return "", err
	}
	httpClient := client.Client
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 2 * time.Hour}
	}
	response, err := github.GatedClient(ctx, httpClient).Do(req)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, 8<<20))
	if err != nil {
		return "", err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return "", fmt.Errorf("Transcription API (%s) returned %s", endpointHost, response.Status)
	}
	var decoded struct {
		Text string `json:"text"`
	}
	if err = json.Unmarshal(raw, &decoded); err != nil {
		return "", fmt.Errorf("decode transcription result: %w", err)
	}
	if strings.TrimSpace(decoded.Text) == "" {
		return "", fmt.Errorf("transcription returned no text")
	}
	return decoded.Text, nil
}
