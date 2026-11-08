package proto

import "errors"

const (
	BAD_REQUEST        = "BAD_REQUEST"
	BUSY               = "BUSY"
	CALL_ID_CONFLICT   = "CALL_ID_CONFLICT"
	DEVICE_UNAVAILABLE = "DEVICE_UNAVAILABLE"
	INTERNAL           = "INTERNAL"
	INVALID_FILE_NAME  = "INVALID_FILE_NAME"
	INVALID_FILE_REF   = "INVALID_FILE_REF"
	INVALID_URL        = "INVALID_URL"
	LEASE_EXPIRED      = "LEASE_EXPIRED"
	NO_MATCH           = "NO_MATCH"
	NOT_FOUND          = "NOT_FOUND"
	UNAUTHORIZED       = "UNAUTHORIZED"
	VERSION_MISMATCH   = "VERSION_MISMATCH"
)

const EVIDENCE_INCOMPLETE = "EVIDENCE_INCOMPLETE"

const (
	PARTIAL            = "PARTIAL"
	PERMISSION_MISSING = "PERMISSION_MISSING"
	CAPABILITY_DENIED  = "CAPABILITY_DENIED"
	RESULT_UNKNOWN     = "RESULT_UNKNOWN"
	LOST               = "LOST"
	TOOL_UNAVAILABLE   = "TOOL_UNAVAILABLE"
	MCP_INVALID_PARAMS = "MCP_INVALID_PARAMS"
)

type Error struct {
	Code    string `json:"error"`
	Message string `json:"message,omitempty"`
}

func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	if e.Message == "" {
		return e.Code
	}
	return e.Code + ": " + e.Message
}

func NewError(code, message string) *Error {
	return &Error{Code: code, Message: message}
}

func Is(err error, code string) bool {
	var pe *Error
	return errors.As(err, &pe) && pe.Code == code
}
