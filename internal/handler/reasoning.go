package handler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	copilot "github.com/github/copilot-sdk/go"

	wrapper "github.com/olohmann/ghcp-sdk-oai-wrapper/internal/copilot"
	"github.com/olohmann/ghcp-sdk-oai-wrapper/internal/oai"
)

var errInvalidReasoningEffort = errors.New("invalid reasoning_effort")

var errInvalidContextTier = errors.New("invalid context_tier")

// dropAutoModelKnobs clears reasoning_effort and context_tier for Copilot's
// "auto" model router, which rejects both at session creation. Clients such as
// Open WebUI may send a globally configured effort with every model, so the
// values are ignored rather than rejected.
func dropAutoModelKnobs(req *oai.ChatCompletionRequest, logger *slog.Logger) {
	if !wrapper.IsAutoModel(req.Model) {
		return
	}
	if (req.ReasoningEffort != nil || req.ContextTier != "") && logger != nil {
		logger.Info("ignoring reasoning_effort/context_tier for the auto model",
			"reasoning_effort", requestedReasoningEffort(req), "context_tier", req.ContextTier)
	}
	req.ReasoningEffort = nil
	req.ContextTier = ""
}

func validateContextTier(req *oai.ChatCompletionRequest) error {
	switch copilot.ContextTier(req.ContextTier) {
	case "", copilot.ContextTierDefault, copilot.ContextTierLongContext:
		return nil
	}
	return fmt.Errorf("%w: %q (supported: %q, %q)", errInvalidContextTier, req.ContextTier,
		copilot.ContextTierDefault, copilot.ContextTierLongContext)
}

func requestedReasoningEffort(req *oai.ChatCompletionRequest) string {
	if req.ReasoningEffort == nil {
		return ""
	}
	return *req.ReasoningEffort
}

func validateReasoningEffort(ctx context.Context, client modelLister, req *oai.ChatCompletionRequest) error {
	if req.ReasoningEffort == nil {
		return nil
	}
	effort := *req.ReasoningEffort
	if effort == "" {
		return fmt.Errorf("%w: must not be empty", errInvalidReasoningEffort)
	}
	models, err := client.ListModels(ctx)
	if err != nil {
		return fmt.Errorf("list models for reasoning effort: %w", err)
	}
	for _, model := range models {
		if model.ID != req.Model {
			continue
		}
		if !model.Capabilities.Supports.ReasoningEffort {
			return fmt.Errorf("%w: model %q does not support reasoning effort", errInvalidReasoningEffort, req.Model)
		}
		if len(model.SupportedReasoningEfforts) == 0 {
			return fmt.Errorf("%w: model %q does not report supported reasoning levels", errInvalidReasoningEffort, req.Model)
		}
		if !slices.Contains(model.SupportedReasoningEfforts, effort) {
			return fmt.Errorf("%w: model %q supports %v", errInvalidReasoningEffort, req.Model, model.SupportedReasoningEfforts)
		}
		return nil
	}
	return fmt.Errorf("%w: model %q is not available", errInvalidReasoningEffort, req.Model)
}
