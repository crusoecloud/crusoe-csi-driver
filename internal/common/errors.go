package common

import "errors"

var (
	ErrNotImplemented           = errors.New("not implemented")
	ErrUnableToGetOpRes         = errors.New("failed to get result of operation")
	ErrUnexpectedOperationState = errors.New("unexpected operation state")
	ErrNoSizeRequested          = errors.New("no disk size requested")
	ErrOperationInProgress      = errors.New("still in progress")
)

// RemoteError is an error message reported by the Crusoe API, returned verbatim.
type RemoteError string

func (e RemoteError) Error() string { return string(e) }
