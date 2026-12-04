package wire

import (
	"context"
	"errors"
	"fmt"
	"strings"

	goiv1 "github.com/hop-/goi/api/goi/v1"
	"github.com/hop-/goi/internal/broker"
)

// ErrUnsupportedProtocol is the error of a handshake whose protocol
// version the server doesn't accept (R-28). It has no broker sentinel: it
// exists only on the wire.
var ErrUnsupportedProtocol = errors.New("unsupported protocol")

// CodeUnsupportedProtocol is the spec §4.5 code of ErrUnsupportedProtocol.
const CodeUnsupportedProtocol = "unsupported_protocol"

// codes pairs each wire error code with its spec §4.5 text and the
// sentinel errors.Is finds in a decoded Error.
var codes = []struct {
	code     goiv1.ErrorCode
	text     string
	sentinel error
}{
	{goiv1.ErrorCode_ERROR_CODE_NOT_FOUND, broker.CodeNotFound, broker.ErrNotFound},
	{goiv1.ErrorCode_ERROR_CODE_ALREADY_EXISTS, broker.CodeAlreadyExists, broker.ErrAlreadyExists},
	{goiv1.ErrorCode_ERROR_CODE_INVALID_NAME, broker.CodeInvalidName, broker.ErrInvalidName},
	{goiv1.ErrorCode_ERROR_CODE_INVALID_ARGUMENT, broker.CodeInvalidArgument, broker.ErrInvalidArgument},
	{goiv1.ErrorCode_ERROR_CODE_LIMIT_EXCEEDED, broker.CodeLimitExceeded, broker.ErrLimitExceeded},
	{goiv1.ErrorCode_ERROR_CODE_PERMISSION_DENIED, broker.CodePermissionDenied, broker.ErrPermissionDenied},
	{goiv1.ErrorCode_ERROR_CODE_UNSUPPORTED_PROTOCOL, CodeUnsupportedProtocol, ErrUnsupportedProtocol},
	{goiv1.ErrorCode_ERROR_CODE_UNAVAILABLE, broker.CodeUnavailable, broker.ErrUnavailable},
	{goiv1.ErrorCode_ERROR_CODE_CANCELLED, broker.CodeCancelled, context.Canceled},
	{goiv1.ErrorCode_ERROR_CODE_INTERNAL, broker.CodeInternal, broker.ErrInternal},
}

// CodeOf returns the wire error code of err: unsupported_protocol for
// ErrUnsupportedProtocol, the code of an *Error, otherwise the broker's
// mapping (broker.Code), so the two transports and MCP agree. A nil error
// has ERROR_CODE_UNSPECIFIED.
func CodeOf(err error) goiv1.ErrorCode {
	if err == nil {
		return goiv1.ErrorCode_ERROR_CODE_UNSPECIFIED
	}
	if errors.Is(err, ErrUnsupportedProtocol) {
		return goiv1.ErrorCode_ERROR_CODE_UNSUPPORTED_PROTOCOL
	}
	var we *Error
	if errors.As(err, &we) && we.Code != goiv1.ErrorCode_ERROR_CODE_UNSPECIFIED {
		return we.Code
	}
	return ParseCode(broker.Code(err))
}

// CodeText returns the spec §4.5 text of a code ("not_found"); unknown and
// unspecified codes are "internal".
func CodeText(c goiv1.ErrorCode) string {
	for _, e := range codes {
		if e.code == c {
			return e.text
		}
	}
	return broker.CodeInternal
}

// ParseCode returns the wire code of a spec §4.5 code text; unknown texts
// are ERROR_CODE_INTERNAL.
func ParseCode(text string) goiv1.ErrorCode {
	for _, e := range codes {
		if e.text == text {
			return e.code
		}
	}
	return goiv1.ErrorCode_ERROR_CODE_INTERNAL
}

// ToProto returns the wire Error for err. The message is err's text, which
// the broker writes in cachydb's "action: cause; hint" form; an *Error
// keeps its details and supported versions.
func ToProto(err error) *goiv1.Error {
	pe := &goiv1.Error{Code: CodeOf(err), Message: err.Error()}
	var we *Error
	if errors.As(err, &we) {
		pe.Message = we.Message
		pe.Details = we.Details
		pe.SupportedVersions = we.SupportedVersions
	}
	return pe
}

// ErrorFrame returns the frame answering request requestID with err.
func ErrorFrame(requestID uint64, err error) *goiv1.Frame {
	return &goiv1.Frame{RequestId: requestID, Body: &goiv1.Frame_Error{Error: ToProto(err)}}
}

// Error is a wire Error as a Go error. errors.Is matches the sentinel of
// its code (broker.ErrNotFound for not_found, ErrUnsupportedProtocol,
// context.Canceled for cancelled, …), so callers check wire errors the
// same way as broker errors.
type Error struct {
	Code              goiv1.ErrorCode
	Message           string
	Details           map[string]string
	SupportedVersions []uint32
}

// FromProto returns the Go error of a wire Error.
func FromProto(pe *goiv1.Error) *Error {
	return &Error{
		Code:              pe.GetCode(),
		Message:           pe.GetMessage(),
		Details:           pe.GetDetails(),
		SupportedVersions: pe.GetSupportedVersions(),
	}
}

// Error returns "[code] message", cachydb's error form.
func (e *Error) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "[%s] %s", CodeText(e.Code), e.Message)
	if len(e.SupportedVersions) > 0 {
		fmt.Fprintf(&b, " (supported versions: %v)", e.SupportedVersions)
	}
	return b.String()
}

// Unwrap returns the sentinel of the error's code, or nil for an unknown
// code.
func (e *Error) Unwrap() error {
	for _, c := range codes {
		if c.code == e.Code {
			return c.sentinel
		}
	}
	return nil
}
