package broker

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Sentinel errors, one per error code of spec §4.5. The broker and the
// stores wrap them with %w and context ("fetch: topic "x" not found");
// transports map them to wire and MCP codes with Code.
var (
	ErrNotFound         = errors.New("not found")
	ErrAlreadyExists    = errors.New("already exists")
	ErrInvalidName      = errors.New("invalid name")
	ErrInvalidArgument  = errors.New("invalid argument")
	ErrLimitExceeded    = errors.New("limit exceeded")
	ErrPermissionDenied = errors.New("permission denied")
	ErrUnavailable      = errors.New("unavailable")
	ErrInternal         = errors.New("internal error")
)

// Error codes of spec §4.5 that the broker can produce.
const (
	CodeNotFound         = "not_found"
	CodeAlreadyExists    = "already_exists"
	CodeInvalidName      = "invalid_name"
	CodeInvalidArgument  = "invalid_argument"
	CodeLimitExceeded    = "limit_exceeded"
	CodePermissionDenied = "permission_denied"
	CodeUnavailable      = "unavailable"
	CodeCancelled        = "cancelled"
	CodeInternal         = "internal"
)

// Code returns the spec §4.5 error code for err: the code of the first
// sentinel it wraps, cancelled for context errors, internal otherwise. A
// nil error has no code ("").
func Code(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, ErrNotFound):
		return CodeNotFound
	case errors.Is(err, ErrAlreadyExists):
		return CodeAlreadyExists
	case errors.Is(err, ErrInvalidName):
		return CodeInvalidName
	case errors.Is(err, ErrInvalidArgument):
		return CodeInvalidArgument
	case errors.Is(err, ErrLimitExceeded):
		return CodeLimitExceeded
	case errors.Is(err, ErrPermissionDenied):
		return CodePermissionDenied
	case errors.Is(err, ErrUnavailable):
		return CodeUnavailable
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return CodeCancelled
	default:
		return CodeInternal
	}
}

// DLQSuffix ends the name of every dead-letter topic (R-8, R-17).
const DLQSuffix = ".dlq"

// MaxNameLength is the longest topic or group name (R-17).
const MaxNameLength = 200

var nameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,199}$`)

// ValidateName checks a topic or group name against R-17. kind ("topic" or
// "group") names it in the error.
func ValidateName(kind, name string) error {
	if !nameRE.MatchString(name) {
		return fmt.Errorf("%s %q: %w: must match %s", kind, name, ErrInvalidName, nameRE)
	}
	return nil
}

// IsDLQ reports whether topic is a dead-letter topic.
func IsDLQ(topic string) bool { return strings.HasSuffix(topic, DLQSuffix) }

// DLQName returns the dead-letter topic of topic (R-8).
func DLQName(topic string) string { return topic + DLQSuffix }

// validateCreatable checks that name may be created directly as a topic:
// a valid name that is not a dead-letter topic (R-17).
func validateCreatable(name string) error {
	if err := ValidateName("topic", name); err != nil {
		return err
	}
	if IsDLQ(name) {
		return fmt.Errorf("topic %q: %w: names ending in %q are dead-letter topics and can't be created directly", name, ErrInvalidName, DLQSuffix)
	}
	return nil
}
