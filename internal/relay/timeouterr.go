package relay

import (
	"context"
	"errors"
	"strings"
	"time"
)

// EmptyUpstreamContentMessage is the caller-facing reason for a 2xx response
// that carried no usable body content. It is exported so the circuit probe
// reports the same wording instead of duplicating the string.
const EmptyUpstreamContentMessage = "上游返回 200 但内容为空"

// EmptyContentError marks an upstream 2xx that carried no usable body content.
// It is a candidate fault (so the circuit breaker is tripped), but explicitly
// not a timeout: the candidate must be tried once only, must not record a
// timeout sample, and the caller must receive a 503 with a dedicated message.
type EmptyContentError struct{}

func (e *EmptyContentError) Error() string { return EmptyUpstreamContentMessage }

func isEmptyContentError(err error) bool {
	if err == nil {
		return false
	}
	var e *EmptyContentError
	return errors.As(err, &e)
}

// TimeoutError is a structured wrapper for timeout-related errors that
// carry semantic metadata, avoiding fragile string-pattern matching.
// This mirrors the approach of new-api's NewAPIError errorCode/errorType
// but scoped solely to timeout detection — the only dimension the current
// routing loop needs to distinguish.
type TimeoutError struct {
	// Upstream indicates the timeout originates from the upstream provider
	// (first-byte timeout, stream idle timeout) rather than a gateway-level
	// deadline or client cancellation.
	Upstream bool
	// Stage identifies what phase timed out: "first_byte", "stream_idle",
	// "upstream" (e.g. context deadline triggered by non-stream attemptCtx),
	// or "deadline" (global 600s candidate-loop ceiling).
	Stage   string
	Wrapped error
}

func (e *TimeoutError) Error() string {
	if e.Wrapped != nil {
		return e.Wrapped.Error()
	}
	return "timeout"
}

func (e *TimeoutError) Unwrap() error { return e.Wrapped }

// isCanceledError reports whether err is a cancellation of the request's parent
// context: whoever carried the connection went away (the caller, or a proxy /
// tunnel in between), or the process is shutting down. It is not an upstream
// fault, so it must never be logged or counted as a candidate failure.
//
// Only context.Canceled qualifies. An attempt-scoped timeout surfaces as
// context.DeadlineExceeded and stays a real timeout, while a reset upstream
// connection surfaces as EOF — neither wraps context.Canceled.
func isCanceledError(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, context.Canceled)
}

// isParentBudgetError reports whether err is the expiry of the request's parent
// context budget — the global 600s candidate-loop ceiling (MaxTotalTimeoutMs) or
// a caller-supplied deadline — rather than a fault of the candidate being
// attempted. It is the DeadlineExceeded counterpart of isCanceledError: the
// candidate never got a fair chance to answer, so it must not be counted as a
// candidate failure nor trip the breaker.
//
// The discriminator is ctx.Err(): a per-attempt timeout fires attemptCtx while
// the parent stays live, so ctx.Err() is nil and the error still counts as a
// real candidate timeout. Only when the parent itself is done with
// DeadlineExceeded do we refuse to blame the candidate.
func isParentBudgetError(ctx context.Context, err error) bool {
	if ctx == nil || err == nil {
		return false
	}
	return errors.Is(ctx.Err(), context.DeadlineExceeded) &&
		errors.Is(err, context.DeadlineExceeded)
}

// isTimeoutError returns true when err is (or wraps) a TimeoutError, or is
// a context deadline exceeded / cancelled from a timeout-derived context.
// It is the single decision point so call sites never need strings.Contains.
func isTimeoutError(err error) bool {
	if err == nil {
		return false
	}
	var te *TimeoutError
	if errors.As(err, &te) {
		return true
	}
	// context.DeadlineExceeded — triggered by attemptCtx (NonStream),
	// the global 600s deadline, or the transport-layer ResponseHeaderTimeout.
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	// Go's http.Client / net/http may produce opaque timeout strings when
	// the underlying dial or TLS handshake times out.  We check the
	// standard net.Error timeout interface for good measure.
	var netErr interface{ Timeout() bool }
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}

	// Fallback for known timeout message patterns from wrap errors that
	// were created with errors.New(...) and lack structured wrapping.
	// "timed out" is Go's os.ErrDeadlineExceeded-style wording
	// (e.g. "read timed out"), which does not contain the substring
	// "timeout" and would otherwise fall through raw.
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "timeout") ||
		strings.Contains(msg, "timed out") ||
		strings.Contains(msg, "did not observe") ||
		strings.Contains(msg, "stream idle timeout")
}

// newFirstByteTimeout returns a TimeoutError for the "no event before timeout"
// scenario (Java's firstTimeout via Mono.delay).
func newFirstByteTimeout(timeoutMs int64) *TimeoutError {
	return &TimeoutError{
		Upstream: true,
		Stage:    "first_byte",
		Wrapped:  errors.New("did not observe any item within timeout"),
	}
}

// newStreamIdleTimeout returns a TimeoutError for the per-chunk idle timeout
// that fires after the first event when data stops arriving.
func newStreamIdleTimeout(d time.Duration) *TimeoutError {
	return &TimeoutError{
		Upstream: true,
		Stage:    "stream_idle",
		Wrapped:  errors.New("stream idle timeout (" + itoa(int(d/time.Millisecond)) + "ms)"),
	}
}

// newStreamNoProgressTimeout returns a TimeoutError for a stream that kept the
// connection alive (heartbeats resetting the idle timer) but produced nothing
// the caller can use within the whole window.
func newStreamNoProgressTimeout(d time.Duration) *TimeoutError {
	return &TimeoutError{
		Upstream: true,
		Stage:    "stream_no_progress",
		Wrapped:  errors.New("stream no progress timeout (" + itoa(int(d/time.Millisecond)) + "ms)"),
	}
}
