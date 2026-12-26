// Copyright 2026 Ningbo Xinghe Chuangzhi Technology Co., Ltd.
// Licensed under the Apache License, Version 2.0.

package runner

import (
	"encoding/json"
	"fmt"
)

// InStreamEvent identifies host-to-plugin NDJSON frames written to subprocess stdin.
type InStreamEvent string

const (
	InEventRequest           InStreamEvent = "request"
	InEventBackwardsResponse InStreamEvent = "backwards_response"
	InEventCancel            InStreamEvent = "cancel"
)

// OutEventType identifies plugin-to-host NDJSON frames read from subprocess stdout.
type OutEventType string

const (
	OutEventHeartbeat OutEventType = "heartbeat"
	OutEventLog       OutEventType = "log"
	OutEventError     OutEventType = "error"
	OutEventSession   OutEventType = "session"
)

// SessionMessageType identifies events multiplexed inside an OutEventSession frame.
type SessionMessageType string

const (
	SessionMsgStream SessionMessageType = "stream"
	SessionMsgEnd    SessionMessageType = "end"
	SessionMsgError  SessionMessageType = "error"
	SessionMsgInvoke SessionMessageType = "invoke"
)

// BackwardsResponseEventType identifies host replies to plugin backwards invocations.
type BackwardsResponseEventType string

const (
	BackwardsEventResponse BackwardsResponseEventType = "response"
	BackwardsEventError    BackwardsResponseEventType = "error"
	BackwardsEventEnd      BackwardsResponseEventType = "end"
)

// InStreamMessage is the NDJSON envelope written from host to plugin stdin.
type InStreamMessage struct {
	SessionID      string         `json:"session_id"`
	ConversationID *string        `json:"conversation_id"`
	MessageID      *string        `json:"message_id"`
	AppID          *string        `json:"app_id"`
	EndpointID     *string        `json:"endpoint_id"`
	Context        map[string]any `json:"context"`
	Event          InStreamEvent  `json:"event"`
	Data           any            `json:"data"`
}

// UniversalEvent is the NDJSON envelope read from plugin stdout.
type UniversalEvent struct {
	SessionID string          `json:"session_id"`
	Event     OutEventType    `json:"event"`
	Data      json.RawMessage `json:"data"`
}

// SessionMessage is nested inside UniversalEvent.Data when Event == OutEventSession.
type SessionMessage struct {
	Type SessionMessageType `json:"type"`
	Data json.RawMessage    `json:"data"`
}

// LogPayload is nested inside UniversalEvent.Data when Event == OutEventLog.
type LogPayload struct {
	Level     string  `json:"level"`
	Message   string  `json:"message"`
	Timestamp float64 `json:"timestamp"`
}

// ErrorPayload is nested inside SessionMessage.Data when Type == SessionMsgError.
type ErrorPayload struct {
	Message   string         `json:"message"`
	ErrorType string         `json:"error_type"`
	Args      map[string]any `json:"args,omitempty"`
}

func (e ErrorPayload) Error() string {
	if e.ErrorType != "" {
		return fmt.Sprintf("%s: %s", e.ErrorType, e.Message)
	}
	return e.Message
}

// BackwardsInvokePayload is nested inside SessionMessage.Data when Type == SessionMsgInvoke.
type BackwardsInvokePayload struct {
	Type               string                     `json:"type"`
	BackwardsRequestID string                     `json:"backwards_request_id"`
	Request            map[string]json.RawMessage `json:"request"`
}

// BackwardsResponseEvent is nested inside InStreamMessage.Data when Event == InEventBackwardsResponse.
type BackwardsResponseEvent struct {
	BackwardsRequestID string                     `json:"backwards_request_id"`
	Event              BackwardsResponseEventType `json:"event"`
	Message            string                     `json:"message"`
	Data               any                        `json:"data"`
}

// InvocationRequest describes a single session invocation sent to a Dify plugin subprocess.
type InvocationRequest struct {
	SessionID   string
	RunToken    string
	OrgID       string
	SpaceID     string
	UserID      string
	AccessType  string         // "tool" | "trigger" | "datasource" | "dynamic_parameter"
	Action      string         // e.g. "invoke_tool", "fetch_parameter_options", "subscribe_trigger"
	Provider    string         // Dify provider name
	Tool        string         // Dify tool/event/datasource name
	Credentials map[string]any // Short-lived decrypted credentials (never client_secret/refresh_token)
	Parameters  map[string]any // Tool or trigger parameters
	ExtraData   map[string]any // Additional Dify action fields (e.g. parameter, subscription, payload)
}

// InvocationResult collects all streamed NDJSON chunks from a completed plugin session.
type InvocationResult struct {
	SessionID string
	Chunks    []json.RawMessage
}

// BackwardsResponder writes full-duplex backwards_response NDJSON frames back to plugin stdin.
type BackwardsResponder interface {
	WriteResponse(message string, data any) error
	WriteError(err error) error
	End() error
}

// BackcallContext carries trusted invocation metadata when handling a plugin backwards call.
type BackcallContext struct {
	PluginID  string
	SessionID string
	RunToken  string
	OrgID     string
	SpaceID   string
	UserID    string
}

// BackcallHandler bridges Dify backwards invocations (storage, llm, upload_file) to FDBase Host-RPC.
type BackcallHandler interface {
	HandleBackcall(ctx BackcallContext, req BackwardsInvokePayload, resp BackwardsResponder)
}
