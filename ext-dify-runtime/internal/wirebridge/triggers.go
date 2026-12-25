// Copyright 2026 Ningbo Xinghe Chuangzhi Technology Co., Ltd.
// Licensed under the Apache License, Version 2.0.

package wirebridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fdbase/plugins/ext-dify-runtime/internal/backcall"
	"github.com/fdbase/plugins/ext-dify-runtime/internal/runner"
)

func (b *Bridge) handleTriggerEnable(ctx context.Context, raw json.RawMessage) (json.RawMessage, *RPCError) {
	var in TriggerLifecycleParams
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, &RPCError{Code: CodeInvalidParams, Message: fmt.Sprintf("invalid trigger.enable params: %v", err)}
	}
	if strings.TrimSpace(in.TriggerID) == "" {
		return nil, &RPCError{Code: CodeInvalidParams, Message: "trigger_id is required"}
	}

	b.mu.RLock()
	spec, hasSpec := b.triggers[in.TriggerName]
	b.mu.RUnlock()

	eventType := fmt.Sprintf("ext.%s.trigger.fired", b.cfg.Slug)
	if hasSpec && spec.EventType != "" {
		eventType = spec.EventType
	}

	subscriptionID := ""
	if hasSpec && b.cfg.Pool != nil {
		res, err := b.cfg.Pool.Invoke(ctx, spec.DifyPluginID, runner.InvocationRequest{
			RunToken:    in.RunToken,
			OrgID:       in.OrgID,
			SpaceID:     in.SpaceID,
			AccessType:  "trigger",
			Action:      "subscribe_trigger",
			Provider:    spec.DifyProvider,
			Tool:        spec.DifyEvent,
			Credentials: backcall.SanitizeCredentialsForSubprocess(in.Credentials),
			Parameters:  in.Config,
			ExtraData: map[string]any{
				"workflow_id": in.WorkflowID,
				"trigger_id":  in.TriggerID,
				"webhook_url": in.WebhookURL,
			},
		})
		if err != nil && !errors.Is(err, runner.ErrPluginNotRegistered) {
			return nil, &RPCError{Code: CodeInternalError, Message: fmt.Sprintf("subscribe_trigger failed: %v", err)}
		}
		if res != nil {
			for _, chunk := range res.Chunks {
				var sub struct {
					SubscriptionID string `json:"subscription_id"`
				}
				if json.Unmarshal(chunk, &sub) == nil && strings.TrimSpace(sub.SubscriptionID) != "" {
					subscriptionID = strings.TrimSpace(sub.SubscriptionID)
				}
			}
		}
	}

	b.mu.Lock()
	b.activeTr[in.TriggerID] = triggerRecord{
		WorkflowID:  in.WorkflowID,
		TriggerID:   in.TriggerID,
		TriggerName: in.TriggerName,
		Spec:        spec,
		Config:      in.Config,
		WebhookURL:  in.WebhookURL,
		EnabledAt:   time.Now().UTC(),
	}
	b.mu.Unlock()

	return marshalResult(TriggerLifecycleResult{
		OK:             true,
		TriggerID:      in.TriggerID,
		SubscriptionID: subscriptionID,
		State: map[string]any{
			"status":     "enabled",
			"event_type": eventType,
		},
		Message: "trigger enabled",
	})
}

func (b *Bridge) handleTriggerDisable(ctx context.Context, raw json.RawMessage) (json.RawMessage, *RPCError) {
	var in TriggerLifecycleParams
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, &RPCError{Code: CodeInvalidParams, Message: fmt.Sprintf("invalid trigger.disable params: %v", err)}
	}
	if strings.TrimSpace(in.TriggerID) == "" {
		return nil, &RPCError{Code: CodeInvalidParams, Message: "trigger_id is required"}
	}

	b.mu.Lock()
	rec, existed := b.activeTr[in.TriggerID]
	delete(b.activeTr, in.TriggerID)
	b.mu.Unlock()

	if existed && rec.Spec.DifyPluginID != "" && b.cfg.Pool != nil {
		_, _ = b.cfg.Pool.Invoke(ctx, rec.Spec.DifyPluginID, runner.InvocationRequest{
			RunToken:    in.RunToken,
			OrgID:       in.OrgID,
			SpaceID:     in.SpaceID,
			AccessType:  "trigger",
			Action:      "unsubscribe_trigger",
			Provider:    rec.Spec.DifyProvider,
			Tool:        rec.Spec.DifyEvent,
			Credentials: backcall.SanitizeCredentialsForSubprocess(in.Credentials),
			ExtraData: map[string]any{
				"workflow_id": in.WorkflowID,
				"trigger_id":  in.TriggerID,
			},
		})
	}

	state := map[string]any{"status": "disabled"}
	if rec.Spec.EventType != "" {
		state["event_type"] = rec.Spec.EventType
	}
	return marshalResult(TriggerLifecycleResult{
		OK:        true,
		TriggerID: in.TriggerID,
		State:     state,
		Message:   "trigger disabled",
	})
}

func (b *Bridge) handleTriggerPoll(ctx context.Context, raw json.RawMessage) (json.RawMessage, *RPCError) {
	var in TriggerPollParams
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, &RPCError{Code: CodeInvalidParams, Message: fmt.Sprintf("invalid trigger.poll params: %v", err)}
	}

	b.mu.RLock()
	rec, hasRec := b.activeTr[in.TriggerID]
	spec, hasSpec := b.triggers[in.TriggerName]
	b.mu.RUnlock()
	if !hasSpec && hasRec {
		spec = rec.Spec
		hasSpec = spec.DifyPluginID != ""
	}
	if !hasSpec {
		return nil, &RPCError{Code: CodeMethodNotFound, Message: fmt.Sprintf("unknown trigger %q", firstNonEmpty(in.TriggerName, in.TriggerID))}
	}
	if b.cfg.Pool == nil {
		return nil, &RPCError{Code: CodeInternalError, Message: "runner pool is not initialized"}
	}

	extra := map[string]any{
		"workflow_id":  in.WorkflowID,
		"trigger_id":   in.TriggerID,
		"cursor_state": in.CursorState,
	}
	if in.MaxEvents > 0 {
		extra["max_events"] = in.MaxEvents
	}
	params := in.Config
	if params == nil && hasRec {
		params = rec.Config
	}

	res, err := b.cfg.Pool.Invoke(ctx, spec.DifyPluginID, runner.InvocationRequest{
		RunToken:    in.RunToken,
		OrgID:       in.OrgID,
		SpaceID:     in.SpaceID,
		AccessType:  "trigger",
		Action:      "dispatch_trigger_event",
		Provider:    spec.DifyProvider,
		Tool:        spec.DifyEvent,
		Credentials: backcall.SanitizeCredentialsForSubprocess(in.Credentials),
		Parameters:  params,
		ExtraData:   extra,
	})
	if err != nil {
		return nil, &RPCError{Code: CodeInternalError, Message: fmt.Sprintf("trigger.poll failed: %v", err)}
	}

	out := TriggerPollResult{
		Events:     []TriggerPollEvent{},
		NextCursor: in.CursorState,
	}
	for _, chunk := range res.Chunks {
		var parsed struct {
			Events     []TriggerPollEvent `json:"events"`
			NextCursor map[string]any     `json:"next_cursor"`
			HasMore    bool               `json:"has_more"`
			Event      *TriggerPollEvent  `json:"event"`
		}
		if json.Unmarshal(chunk, &parsed) == nil {
			if len(parsed.Events) > 0 {
				out.Events = append(out.Events, parsed.Events...)
			}
			if parsed.Event != nil {
				out.Events = append(out.Events, *parsed.Event)
			}
			if parsed.NextCursor != nil {
				out.NextCursor = parsed.NextCursor
			}
			if parsed.HasMore {
				out.HasMore = true
			}
		}
	}
	if in.MaxEvents > 0 && len(out.Events) > in.MaxEvents {
		out.Events = out.Events[:in.MaxEvents]
		out.HasMore = true
	}

	// Normalize event types to ext.<slug>.* and emit upward if a host caller is attached.
	prefix := "ext." + b.cfg.Slug + "."
	for i := range out.Events {
		if !strings.HasPrefix(out.Events[i].EventType, prefix) {
			if spec.EventType != "" {
				out.Events[i].EventType = spec.EventType
			} else {
				out.Events[i].EventType = prefix + "trigger.fired"
			}
		}
		_ = b.EmitEvent(ctx, EventEmitParams{
			EventType:  out.Events[i].EventType,
			OrgID:      in.OrgID,
			SpaceID:    in.SpaceID,
			SubjectURI: out.Events[i].SubjectURI,
			DedupeKey:  out.Events[i].DedupeKey,
			Payload:    out.Events[i].Payload,
			RunToken:   in.RunToken,
		})
	}

	return marshalResult(out)
}
