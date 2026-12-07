package mt4

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"syscall"

	"portexa/mt4/internal/protocol"
)

// ErrorCode is stable across operating systems and does not contain credentials.
type ErrorCode string

const (
	InvalidConfig       ErrorCode = "invalid_config"
	ReadOnlyRequired    ErrorCode = "read_only_required"
	UnsupportedBuild    ErrorCode = "unsupported_build"
	UnsupportedProtocol ErrorCode = "unsupported_protocol"
	Timeout             ErrorCode = "timeout"
	Canceled            ErrorCode = "canceled"
	ConnectionFailed    ErrorCode = "connection"
	ServerRejected      ErrorCode = "server_rejected"
	InvalidResponse     ErrorCode = "invalid_response"
	ResourceLimit       ErrorCode = "resource_limit"
)

// Error is a redacted failure. Unwrap preserves context and network error checks;
// applications should log Code/Operation rather than the underlying net.OpError.
// Status is the raw server code, not an inferred authentication/permission reason.
type Error struct {
	Code        ErrorCode
	Operation   string
	ServerBuild uint16
	Status      byte
	NetClass    NetErrClass
	cause       error
}

func (e *Error) Error() string { return "mt4 " + e.Operation + ": " + string(e.Code) }
func (e *Error) Unwrap() error { return e.cause }

// NetErrorClass returns a redacted classification of the underlying transport
// or protocol error. It returns NetErrNone ("") for nil errors.
func NetErrorClass(err error) NetErrClass {
	if err == nil {
		return NetErrNone
	}
	var failure *Error
	if errors.As(err, &failure) {
		if failure.NetClass != NetErrNone {
			return failure.NetClass
		}
		switch failure.Code {
		case ServerRejected:
			return NetErrStatusRejected
		case InvalidResponse, UnsupportedBuild, UnsupportedProtocol, ResourceLimit:
			return NetErrProtocolParse
		}
		if failure.cause != nil {
			return classifyNetError(failure.Operation, failure.cause, nil)
		}
		return NetErrOther
	}
	return classifyNetError("", err, nil)
}

func classifyError(operation string, build uint16, err error) error {
	return classifyErrorWithRaw(operation, build, err, err, nil)
}

func classifyErrorWithRaw(operation string, build uint16, err error, rawErr error, ctxErr error) error {
	if err == nil {
		return nil
	}
	var phase *protocol.OperationError
	if errors.As(rawErr, &phase) {
		operation = phase.Operation
	} else if errors.As(err, &phase) {
		operation = phase.Operation
	}
	failure := &Error{Code: InvalidResponse, Operation: operation, ServerBuild: build, cause: err}
	var status *protocol.StatusError
	var network net.Error
	var socket *net.OpError
	switch {
	case errors.Is(err, context.Canceled):
		failure.Code = Canceled
	case errors.Is(err, context.DeadlineExceeded):
		failure.Code = Timeout
	case errors.As(err, &network) && network.Timeout():
		failure.Code = Timeout
	case errors.Is(err, protocol.ErrUnsupportedBuild):
		failure.Code = UnsupportedBuild
	case errors.Is(err, protocol.ErrUnsupportedProtocol):
		failure.Code = UnsupportedProtocol
	case errors.Is(err, protocol.ErrReadOnlyCommand):
		failure.Code = ReadOnlyRequired
	case errors.Is(err, protocol.ErrResourceLimit):
		failure.Code = ResourceLimit
	case errors.As(err, &status):
		failure.Code, failure.Status = ServerRejected, status.Status
	case errors.As(err, &socket), errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, net.ErrClosed):
		failure.Code = ConnectionFailed
	}
	failure.NetClass = classifyNetError(operation, rawErr, ctxErr)
	if failure.NetClass == NetErrOther && (failure.Code == InvalidResponse || failure.Code == UnsupportedBuild || failure.Code == UnsupportedProtocol || failure.Code == ResourceLimit) {
		failure.NetClass = NetErrProtocolParse
	}
	return failure
}

func classifyNetError(operation string, err error, ctxErr error) NetErrClass {
	if err == nil {
		return NetErrNone
	}
	var status *protocol.StatusError
	if errors.As(err, &status) {
		return NetErrStatusRejected
	}
	var opErr *net.OpError
	hasOp := errors.As(err, &opErr)
	var netErr net.Error
	isTimeout := errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, os.ErrDeadlineExceeded) ||
		(errors.As(err, &netErr) && netErr.Timeout()) ||
		errors.Is(ctxErr, context.DeadlineExceeded)
	if isTimeout {
		if (hasOp && opErr.Op == "dial") || operation == string(PhaseConnect) {
			return NetErrDialTimeout
		}
		if (hasOp && opErr.Op == "write") || operation == string(PhaseAuthentication) {
			return NetErrWriteTimeout
		}
		return NetErrReadTimeout
	}
	if errors.Is(err, context.Canceled) || errors.Is(ctxErr, context.Canceled) {
		return NetErrOther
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
	if errors.Is(err, io.EOF) {
		return NetErrEOF
	}
	if errors.Is(err, net.ErrClosed) {
		return NetErrConnReset
	}
	if errors.Is(err, protocol.ErrUnsupportedBuild) ||
		errors.Is(err, protocol.ErrUnsupportedProtocol) ||
		errors.Is(err, protocol.ErrResourceLimit) ||
		errors.Is(err, protocol.ErrReadOnlyCommand) {
		return NetErrProtocolParse
	}
	if hasOp {
		return NetErrOther
	}
	return NetErrOther
}
