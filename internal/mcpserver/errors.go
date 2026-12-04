package mcpserver

import (
	"errors"
	"fmt"
	"strings"

	"github.com/hop-/goi/client"
	"github.com/hop-/goi/internal/broker"
	"github.com/hop-/goi/internal/wire"
)

// ErrorCodes lists every code a tool error text can start with (R-34), in
// the order of spec §4.5 and of the generated errors docs topic. A tool
// error reads "[code] action: cause (hint: ...)". Argument errors the SDK
// raises before a handler runs (schema validation) keep the SDK's text and
// carry no code.
var ErrorCodes = []string{
	broker.CodeNotFound,
	broker.CodeAlreadyExists,
	broker.CodeInvalidName,
	broker.CodeInvalidArgument,
	broker.CodeLimitExceeded,
	broker.CodePermissionDenied,
	wire.CodeUnsupportedProtocol,
	broker.CodeUnavailable,
	broker.CodeCancelled,
	broker.CodeInternal,
}

// ErrorCodeDescriptions says what each code of ErrorCodes means and what
// an agent should do about it; the errors docs topic is generated from it.
var ErrorCodeDescriptions = map[string]string{
	broker.CodeNotFound:          "The topic, group or DLQ doesn't exist. list_topics and list_groups show what does; publishing creates a topic when auto-create is on, fetching never does.",
	broker.CodeAlreadyExists:     "create_topic named a topic that exists. Use update_topic to change its settings.",
	broker.CodeInvalidName:       "A topic or group name breaks the naming rule: 1-200 characters from letters, digits, '.', '_' and '-', starting with a letter or digit. Names ending in .dlq can't be created directly.",
	broker.CodeInvalidArgument:   "An argument is out of range or malformed (max, wait_seconds, a duration, an encoding, base64). Fix the argument; retrying the same call fails again.",
	broker.CodeLimitExceeded:     "A message or batch is too large (MAX_MESSAGE_BYTES per message, 1,000 messages and 4 x MAX_MESSAGE_BYTES per batch). Split or shrink it.",
	broker.CodePermissionDenied:  "The server refused the call. No server denies anything yet; reserved for tokens.",
	wire.CodeUnsupportedProtocol: "The goi mcp bridge and the server speak no common wire protocol version. Use matching goi versions.",
	broker.CodeUnavailable:       "The server is shutting down, or the goi mcp bridge lost its connection. Retry later; nothing was changed by a call that failed this way.",
	broker.CodeCancelled:         "The call was cancelled or timed out before it finished.",
	broker.CodeInternal:          "An unexpected server error. Report it; retrying may help.",
}

// ErrorCodeOf returns the code a tool error text starts with, and whether
// it is one of ErrorCodes.
func ErrorCodeOf(text string) (string, bool) {
	rest, ok := strings.CutPrefix(text, "[")
	if !ok {
		return "", false
	}
	code, _, ok := strings.Cut(rest, "] ")
	if !ok {
		return "", false
	}
	for _, c := range ErrorCodes {
		if c == code {
			return code, true
		}
	}
	return code, false
}

// errorCode maps a backend error to its code: unsupported_protocol for a
// wire version mismatch, unavailable for a closed bridge connection, else
// the broker's mapping (the client library's errors wrap the same
// sentinels).
func errorCode(err error) string {
	switch {
	case errors.Is(err, wire.ErrUnsupportedProtocol):
		return wire.CodeUnsupportedProtocol
	case errors.Is(err, client.ErrClosed):
		return broker.CodeUnavailable
	default:
		return broker.Code(err)
	}
}

// codedError is a tool error: "[code] " and the described error, which it
// wraps, so errors.Is still finds the sentinel.
type codedError struct {
	code string
	err  error
}

func (e *codedError) Error() string { return "[" + e.code + "] " + e.err.Error() }
func (e *codedError) Unwrap() error { return e.err }

// toolError turns a backend error into the error a tool returns; the SDK
// sends it as an isError result with this text. The text is the code, then
// the action and the cause (the broker's messages already name the action,
// "fetch: topic "x" not found"), then a hint for the codes an agent can act
// on.
func toolError(err error) error {
	code := errorCode(err)
	hint := ""
	switch code {
	case broker.CodeNotFound:
		hint = "list_topics and list_groups show what exists"
	case broker.CodeUnavailable:
		hint = "the server is stopping or unreachable; retry later"
	case wire.CodeUnsupportedProtocol:
		hint = "use goi versions that share a wire protocol (goi version --json)"
	}
	if hint != "" {
		err = fmt.Errorf("%w (hint: %s)", err, hint)
	}
	return &codedError{code: code, err: err}
}

// invalidArgf returns an invalid_argument tool error for an argument a
// handler checks itself; action names the tool's action, like the broker's
// messages do.
func invalidArgf(action, format string, args ...any) error {
	return &codedError{
		code: broker.CodeInvalidArgument,
		err:  fmt.Errorf("%s: %w: %s", action, broker.ErrInvalidArgument, fmt.Sprintf(format, args...)),
	}
}
