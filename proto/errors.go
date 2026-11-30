package proto

import "errors"

const (
	GATEWAY_PIN_INVALID        = "GATEWAY_PIN_INVALID"        // pin 格式不是 sha256:<64 位小写十六进制>
	GATEWAY_PIN_MISMATCH       = "GATEWAY_PIN_MISMATCH"       // 网关叶子证书 SPKI 与 pin 不等
	GATEWAY_PIN_REQUIRES_HTTPS = "GATEWAY_PIN_REQUIRES_HTTPS" // 设了 pin 但网关 URL 不是 https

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
	STALE              = "STALE"
	UNAUTHORIZED       = "UNAUTHORIZED"
	VERSION_MISMATCH   = "VERSION_MISMATCH"
	CONFLICT           = "CONFLICT"
	FS_ROOT_ESCAPE     = "FS_ROOT_ESCAPE" // 打开时路径越出已钉住的允许根

	PAIRING_REJECTED        = "PAIRING_REJECTED"
	PAIRING_RATE_LIMITED    = "PAIRING_RATE_LIMITED"
	INVITE_INVALID          = "INVITE_INVALID"
	INVITE_VERSION_MISMATCH = "INVITE_VERSION_MISMATCH"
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
