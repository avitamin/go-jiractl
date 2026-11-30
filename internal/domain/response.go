// Package domain defines the shared wire vocabulary. It has no transport or storage dependencies.
package domain

import (
	"context"
	"encoding/json"
	"errors"
)

const SchemaVersion = "jiractl.v1"

// Issue preserves selected fields, including explicit null and arbitrary custom JSON.
// A missing map key means absent; json.RawMessage("null") means an observed null.
type Issue map[string]json.RawMessage

type Error struct {
	Code      string         `json:"code"`
	Message   string         `json:"message"`
	Retryable bool           `json:"retryable"`
	Details   map[string]any `json:"details,omitempty"`
	Recovery  map[string]any `json:"recovery,omitempty"`
	Exit      int            `json:"-"`
}

func (e *Error) Error() string { return e.Message }

func Failure(code, message string, exit int) *Error {
	return &Error{Code: code, Message: message, Exit: exit}
}

// ContextError preserves the CLI distinction between an interrupt and a timeout.
func ContextError(err error) *Error {
	switch {
	case errors.Is(err, context.Canceled):
		return Failure("INTERRUPTED", "operation interrupted", 130)
	case errors.Is(err, context.DeadlineExceeded):
		f := Failure("DEADLINE_EXCEEDED", "operation deadline exceeded", 8)
		f.Retryable = true
		return f
	default:
		return nil
	}
}

// AsError never exposes arbitrary wrapped diagnostics, which may contain secrets.
func AsError(err error) *Error {
	var typed *Error
	if errors.As(err, &typed) {
		return typed
	}
	if f := ContextError(err); f != nil {
		return f
	}
	return Failure("INTERNAL_ERROR", "internal operation failed", 70)
}

type Namespace struct {
	Kind          string `json:"kind"`
	BaseURL       string `json:"base_url,omitempty"`
	Profile       string `json:"profile"`
	Principal     string `json:"principal,omitempty"`
	SchemaVersion string `json:"schema_version"`
}

type Artifact struct {
	Ref    string `json:"ref"`
	Kind   string `json:"kind"`
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256,omitempty"`
}

type Pagination struct {
	Returned   int     `json:"returned"`
	Total      *int    `json:"total"`
	NextCursor *string `json:"next_cursor"`
}

type Warning struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type Meta struct {
	Source           string            `json:"source"`
	Profile          string            `json:"profile"`
	Complete         bool              `json:"complete"`
	Delivery         string            `json:"delivery"`
	ObservedAt       string            `json:"observed_at,omitempty"`
	ItemCount        *int              `json:"item_count,omitempty"`
	Pagination       *Pagination       `json:"pagination,omitempty"`
	SourcePagination *Pagination       `json:"source_pagination,omitempty"`
	Hint             string            `json:"hint,omitempty"`
	Warnings         []Warning         `json:"warnings,omitempty"`
	FieldStates      map[string]string `json:"field_states,omitempty"`
	Continuation     map[string]any    `json:"continuation,omitempty"`
}

type Response struct {
	SchemaVersion string    `json:"schema_version"`
	Command       string    `json:"command"`
	Status        string    `json:"status"`
	Data          any       `json:"data"`
	Meta          Meta      `json:"meta"`
	Artifact      *Artifact `json:"artifact,omitempty"`
	Error         *Error    `json:"error,omitempty"`
}

func Success(command, profile, source string, data any) Response {
	return Response{SchemaVersion: SchemaVersion, Command: command, Status: "ok", Data: data,
		Meta: Meta{Source: source, Profile: profile, Complete: true, Delivery: "inline"}}
}

func ErrorResponse(command, profile string, err error) Response {
	r := Success(command, profile, "local", nil)
	r.Status, r.Meta.Complete, r.Error = "error", false, AsError(err)
	return r
}
