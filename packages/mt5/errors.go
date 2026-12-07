package mt5

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"syscall"
	"time"

	"portexa/mt5/internal/protocol"
)

// NetErrClass is a redacted classification of the underlying transport or
// protocol failure cause. It never contains IP addresses, credentials, or raw payloads.
type NetErrClass string

const (
	NetErrNone                NetErrClass = ""
	NetErrDialTimeout         NetErrClass = "dial_timeout"
	NetErrReadTimeout         NetErrClass = "read_timeout"
	NetErrWriteTimeout        NetErrClass = "write_timeout"
	NetErrConnRefused         NetErrClass = "conn_refused"
	NetErrConnReset           NetErrClass = "conn_reset"
	NetErrEOF                 NetErrClass = "eof"
	NetErrUnexpectedEOF       NetErrClass = "unexpected_eof"
	NetErrFrameLimit          NetErrClass = "frame_limit"
	NetErrProtocolMismatch    NetErrClass = "protocol_mismatch"
	NetErrTruncatedFrame      NetErrClass = "truncated_frame"
	NetErrDecompressionFailed NetErrClass = "decompression_failed"
	NetErrAuthRejected        NetErrClass = "auth_rejected"
	NetErrOther               NetErrClass = "other"
)

type classifiedError struct {
	sentinel error
	netClass NetErrClass
	detail   string
}

func (e *classifiedError) Error() string {
	base := e.sentinel.Error()
	if e.detail != "" {
		return base + " [" + e.detail + "]"
	}
	if e.netClass != NetErrNone {
		return base + " [" + string(e.netClass) + "]"
	}
	return base
}

func (e *classifiedError) Unwrap() error { return e.sentinel }

type timeoutError struct {
	class NetErrClass
	cause error
}

func (e *timeoutError) Error() string {
	if e.class != NetErrNone {
		return "mt5 " + string(e.class)
	}
	return "mt5 timeout"
}

func (e *timeoutError) Timeout() bool   { return true }
func (e *timeoutError) Temporary() bool { return true }
func (e *timeoutError) Unwrap() error   { return e.cause }

// NetErrorClass returns a redacted transport or protocol error class.
// It returns NetErrNone ("") for nil errors.
func NetErrorClass(err error) NetErrClass {
	if err == nil {
		return NetErrNone
	}
	var histErr *HistoryError
	if errors.As(err, &histErr) && histErr.NetErrClass != NetErrNone {
		return histErr.NetErrClass
	}
	var classified *classifiedError
	if errors.As(err, &classified) && classified.netClass != NetErrNone {
		return classified.netClass
	}
	return classifyMT5NetError("", err, nil)
}

// ErrorDetail returns a redacted diagnostic reason code when a protocol or deals
// parse error occurred (e.g. "deals_cache_only_mode", "deals_trailing_bytes").
// It returns "" when no sub-reason is attached and never exposes business data.
func ErrorDetail(err error) string {
	if err == nil {
		return ""
	}
	var histErr *HistoryError
	if errors.As(err, &histErr) && histErr.Detail != "" {
		return histErr.Detail
	}
	var classified *classifiedError
	if errors.As(err, &classified) && classified.detail != "" {
		return classified.detail
	}
	var parseDetail *protocol.ParseDetailError
	if errors.As(err, &parseDetail) {
		return parseDetail.Reason
	}
	return ""
}

func classifyDialError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	ctxErr := ctx.Err()
	netClass := classifyMT5NetError("connect", err, ctxErr)
	if errors.Is(ctxErr, context.Canceled) || errors.Is(err, context.Canceled) {
		return &classifiedError{sentinel: context.Canceled, netClass: NetErrOther}
	}
	var netErr net.Error
	if errors.Is(ctxErr, context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return &classifiedError{
			sentinel: &timeoutError{class: NetErrDialTimeout, cause: context.DeadlineExceeded},
			netClass: NetErrDialTimeout,
		}
	}
	if errors.As(err, &netErr) && netErr.Timeout() {
		cause := os.ErrDeadlineExceeded
		if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
			cause = context.DeadlineExceeded
		}
		return &classifiedError{
			sentinel: &timeoutError{class: NetErrDialTimeout, cause: cause},
			netClass: NetErrDialTimeout,
		}
	}
	return &classifiedError{sentinel: ErrConnection, netClass: netClass}
}

func sessionProtocolErrorForPhase(ctx context.Context, phase string, err error) error {
	if err == nil {
		return nil
	}
	ctxErr := ctx.Err()
	netClass := classifyMT5NetError(phase, err, ctxErr)
	detail := extractParseDetail(err)
	if errors.Is(ctxErr, context.Canceled) {
		return &classifiedError{sentinel: context.Canceled, netClass: NetErrOther}
	}
	if errors.Is(ctxErr, context.DeadlineExceeded) {
		return &classifiedError{
			sentinel: &timeoutError{class: netClass, cause: context.DeadlineExceeded},
			netClass: netClass,
		}
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		cause := os.ErrDeadlineExceeded
		if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
			cause = context.DeadlineExceeded
		}
		return &classifiedError{
			sentinel: &timeoutError{class: netClass, cause: cause},
			netClass: netClass,
		}
	}
	return &classifiedError{
		sentinel: mapProtocolError(err),
		netClass: netClass,
		detail:   detail,
	}
}

func extractParseDetail(err error) string {
	var parseDetail *protocol.ParseDetailError
	if errors.As(err, &parseDetail) {
		return parseDetail.Reason
	}
	return ""
}

func classifyMT5NetError(phase string, err error, ctxErr error) NetErrClass {
	if err == nil {
		return NetErrNone
	}
	var opErr *net.OpError
	hasOp := errors.As(err, &opErr)
	var netErr net.Error
	isTimeout := errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, os.ErrDeadlineExceeded) ||
		(errors.As(err, &netErr) && netErr.Timeout()) ||
		errors.Is(ctxErr, context.DeadlineExceeded)
	if isTimeout {
		if (hasOp && opErr.Op == "dial") || phase == "connect" {
			return NetErrDialTimeout
		}
		if hasOp && opErr.Op == "write" {
			return NetErrWriteTimeout
		}
		return NetErrReadTimeout
	}
	if errors.Is(err, context.Canceled) || errors.Is(ctxErr, context.Canceled) {
		return NetErrOther
	}
	if errors.Is(err, protocol.ErrAuthFailed) || errors.Is(err, ErrRejected) {
		return NetErrAuthRejected
	}
	if errors.Is(err, protocol.ErrFrameTooLarge) || errors.Is(err, ErrResourceLimit) {
		return NetErrFrameLimit
	}
	if errors.Is(err, protocol.ErrDecompressionFailed) {
		return NetErrDecompressionFailed
	}
	if errors.Is(err, protocol.ErrTruncatedFrame) {
		return NetErrTruncatedFrame
	}
	if errors.Is(err, protocol.ErrProtocolMismatch) || errors.Is(err, protocol.ErrReadOnlyViolation) {
		return NetErrProtocolMismatch
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		return NetErrConnRefused
	}
	if errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNABORTED) {
		return NetErrConnReset
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return NetErrUnexpectedEOF
	}
	if errors.Is(err, io.EOF) || errors.Is(err, protocol.ErrPeerClosed) {
		return NetErrEOF
	}
	if errors.Is(err, net.ErrClosed) {
		return NetErrConnReset
	}
	return NetErrOther
}
