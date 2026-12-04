package client

import (
	"errors"
	"fmt"

	goiv1 "github.com/hop-/goi/api/goi/v1"
	"github.com/hop-/goi/internal/broker"
	"github.com/hop-/goi/internal/wire"
)

// Errors a server returns, one per error code of the wire protocol
// (spec §4.5). Check them with errors.Is: an *Error with code not_found
// matches ErrNotFound, and so on. A cancelled request matches
// context.Canceled.
var (
	ErrNotFound            = broker.ErrNotFound
	ErrAlreadyExists       = broker.ErrAlreadyExists
	ErrInvalidName         = broker.ErrInvalidName
	ErrInvalidArgument     = broker.ErrInvalidArgument
	ErrLimitExceeded       = broker.ErrLimitExceeded
	ErrPermissionDenied    = broker.ErrPermissionDenied
	ErrUnsupportedProtocol = wire.ErrUnsupportedProtocol
	ErrUnavailable         = broker.ErrUnavailable
	ErrInternal            = broker.ErrInternal
)

// Errors of the client itself.
var (
	// ErrClosed is returned by calls on a client that is closing or
	// closed.
	ErrClosed = errors.New("client closed")
	// ErrNotPending is returned by the Delivery methods when the server
	// reports the delivery not pending: it was already acked, its
	// attempt expired and was delivered again, or it was dead-lettered
	// (R-5–R-7).
	ErrNotPending = errors.New("not pending")
	// ErrProtocol is a server answer that breaks the wire protocol: a
	// response of the wrong type, say.
	ErrProtocol = errors.New("protocol error")
)

// Error is an error the server returned for a request (spec §4.5).
// errors.Is matches the sentinel of its code (ErrNotFound for not_found,
// ErrUnsupportedProtocol for unsupported_protocol, context.Canceled for
// cancelled).
type Error struct {
	// Code is the spec §4.5 code: "not_found", "invalid_argument", …
	Code string
	// Message is the server's text: action, cause and hint.
	Message string
	// Details holds optional key/value context.
	Details map[string]string
	// SupportedVersions lists the server's protocol versions on an
	// unsupported_protocol error.
	SupportedVersions []uint32

	sentinel error
}

// Error returns "[code] message", the form the CLI and MCP use too.
func (e *Error) Error() string {
	if len(e.SupportedVersions) > 0 {
		return fmt.Sprintf("[%s] %s (supported versions: %v)", e.Code, e.Message, e.SupportedVersions)
	}
	return fmt.Sprintf("[%s] %s", e.Code, e.Message)
}

// Unwrap returns the sentinel of the error's code, or nil for a code this
// client doesn't know.
func (e *Error) Unwrap() error { return e.sentinel }

// fromWire converts a wire error to an *Error.
func fromWire(we *wire.Error) *Error {
	return &Error{
		Code:              wire.CodeText(we.Code),
		Message:           we.Message,
		Details:           we.Details,
		SupportedVersions: we.SupportedVersions,
		sentinel:          we.Unwrap(),
	}
}

// fromProto converts a wire Error message to an *Error.
func fromProto(pe *goiv1.Error) *Error { return fromWire(wire.FromProto(pe)) }
