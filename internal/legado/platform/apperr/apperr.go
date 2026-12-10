// Package apperr provides structured RFC 9457 Problem errors for services and HTTP handlers.
package apperr

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
)

// Code is the closed set of machine-readable error codes emitted in RFC 9457 Problem responses
// and NDJSON stream warning/error frames.
type Code string

const (
	CodeBadRequest                   Code = "bad_request"
	CodeValidationFailed             Code = "validation_failed"
	CodeUnauthorized                 Code = "unauthorized"
	CodeForbidden                    Code = "forbidden"
	CodeNotFound                     Code = "not_found"
	CodeConflict                     Code = "conflict"
	CodeIdempotencyConflict          Code = "idempotency_conflict"
	CodeTooLarge                     Code = "too_large"
	CodeUnsupportedMediaType         Code = "unsupported_media_type"
	CodeTimeout                      Code = "timeout"
	CodeCanceled                     Code = "canceled"
	CodeRateLimited                  Code = "rate_limited"
	CodeFloodWait                    Code = "flood_wait"
	CodeQuotaExhausted               Code = "quota_exhausted"
	CodeAuthRequired                 Code = "auth_required"
	CodeSessionExpired               Code = "session_expired"
	CodeChallengeRequired            Code = "challenge_required"
	CodeUnsupportedBrowserCapability Code = "unsupported_browser_capability"
	CodeUpstreamError                Code = "upstream_error"
	CodeSSRFBlocked                  Code = "ssrf_blocked"
	CodeArchiveEncrypted             Code = "archive_encrypted"
	CodeArchiveNoBook                Code = "archive_no_book"
	CodeArchiveBomb                  Code = "archive_bomb"
	CodeSourceDisabled               Code = "source_disabled"
	CodeSourceNotReady               Code = "source_not_ready"
	CodeNotScheduled                 Code = "not_scheduled"
	CodeCheckTaskRunning             Code = "check_task_running"
	CodeScriptFailed                 Code = "script_failed"
	CodePartialAborted               Code = "partial_aborted"
	CodeNotImplemented               Code = "not_implemented"
	CodeInternalError                Code = "internal_error"
)

// ChallengeKind classifies human-in-the-loop gates without automated bypasses.
type ChallengeKind string

const (
	ChallengeCloudflareTurnstile ChallengeKind = "cloudflare_turnstile"
	ChallengeCloudflareIUAM      ChallengeKind = "cloudflare_iuam"
	ChallengeCaptchaImage        ChallengeKind = "captcha_image"
	ChallengeSMSCode             ChallengeKind = "sms_code"
	ChallengeTwoFactorPassword   ChallengeKind = "two_factor_password"
	ChallengeLoginRequired       ChallengeKind = "login_required"
	ChallengeOther               ChallengeKind = "other"
)

// FieldError identifies a single invalid input field.
type FieldError struct {
	Field   string `json:"field"`
	Message string `json:"message"`
	Code    string `json:"code,omitempty"`
}

// Problem is the RFC 9457 wire representation written as application/problem+json.
type Problem struct {
	Type              string        `json:"type"`
	Title             string        `json:"title"`
	Status            int           `json:"status"`
	Code              Code          `json:"code"`
	Detail            string        `json:"detail,omitempty"`
	Instance          string        `json:"instance,omitempty"`
	Retryable         bool          `json:"retryable"`
	RetryAfterSeconds *int          `json:"retryAfterSeconds,omitempty"`
	ChallengeKind     ChallengeKind `json:"challengeKind,omitempty"`
	Remediation       string        `json:"remediation,omitempty"`
	TraceID           string        `json:"traceId,omitempty"`
	FieldErrors       []FieldError  `json:"fieldErrors,omitempty"`
}

// Error is an expected domain/service failure mapped deterministically to an RFC 9457 Problem.
type Error struct {
	Status        int
	Code          Code
	Title         string
	Detail        string
	Instance      string
	Retryable     bool
	RetryAfter    *int
	ChallengeKind ChallengeKind
	Remediation   string
	FieldErrors   []FieldError
	TraceID       string
	Header        http.Header
	Err           error
}

func (e *Error) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("%s: %s: %v", e.Code, e.Detail, e.Err)
	}
	if e.Detail != "" {
		return fmt.Sprintf("%s: %s", e.Code, e.Detail)
	}
	return string(e.Code)
}

func (e *Error) Unwrap() error { return e.Err }

// New creates a structured Error with default HTTP title from status.
func New(status int, code Code, detail string) *Error {
	title := http.StatusText(status)
	if title == "" {
		title = string(code)
	}
	return &Error{
		Status: status,
		Code:   code,
		Title:  title,
		Detail: detail,
	}
}

func (e *Error) WithTitle(title string) *Error {
	e.Title = title
	return e
}

func (e *Error) WithRemediation(hint string) *Error {
	e.Remediation = hint
	return e
}

func (e *Error) WithChallenge(kind ChallengeKind) *Error {
	e.ChallengeKind = kind
	return e
}

func (e *Error) WithRetryAfter(seconds int) *Error {
	if seconds > 0 {
		v := seconds
		e.RetryAfter = &v
		e.Retryable = true
	}
	return e
}

func (e *Error) WithRetryable(retryable bool) *Error {
	e.Retryable = retryable
	return e
}

func (e *Error) WithFieldErrors(errs ...FieldError) *Error {
	e.FieldErrors = append(e.FieldErrors, errs...)
	return e
}

func (e *Error) WithTraceID(traceID string) *Error {
	e.TraceID = traceID
	return e
}

func (e *Error) WithInstance(instance string) *Error {
	e.Instance = instance
	return e
}

func (e *Error) WithCause(err error) *Error {
	e.Err = err
	return e
}

func (e *Error) WithHeader(key, value string) *Error {
	if e.Header == nil {
		e.Header = http.Header{}
	}
	e.Header.Add(key, value)
	return e
}

// ToProblem converts Error into the RFC 9457 JSON payload without leaking wrapped internal causes.
func (e *Error) ToProblem(instance string) Problem {
	inst := e.Instance
	if inst == "" {
		inst = instance
	}
	title := e.Title
	if title == "" {
		title = http.StatusText(e.Status)
	}
	return Problem{
		Type:              "urn:bookroom:problem:" + string(e.Code),
		Title:             title,
		Status:            e.Status,
		Code:              e.Code,
		Detail:            e.Detail,
		Instance:          inst,
		Retryable:         e.Retryable,
		RetryAfterSeconds: e.RetryAfter,
		ChallengeKind:     e.ChallengeKind,
		Remediation:       e.Remediation,
		TraceID:           e.TraceID,
		FieldErrors:       e.FieldErrors,
	}
}

// WriteHTTP renders the error as application/problem+json.
func (e *Error) WriteHTTP(w http.ResponseWriter, r *http.Request) {
	for k, vs := range e.Header {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	if e.RetryAfter != nil && *e.RetryAfter > 0 && w.Header().Get("Retry-After") == "" {
		w.Header().Set("Retry-After", strconv.Itoa(*e.RetryAfter))
	}
	w.Header().Set("Content-Type", "application/problem+json; charset=utf-8")
	w.WriteHeader(e.Status)
	inst := ""
	if r != nil && r.URL != nil {
		inst = r.URL.Path
	}
	_ = json.NewEncoder(w).Encode(e.ToProblem(inst))
}

// As extracts *Error from err.
func As(err error) (*Error, bool) {
	var ae *Error
	if errors.As(err, &ae) {
		return ae, true
	}
	return nil, false
}

func BadRequest(detail string) *Error {
	return New(http.StatusBadRequest, CodeBadRequest, detail)
}

func ValidationFailed(detail string, fields ...FieldError) *Error {
	return New(http.StatusBadRequest, CodeValidationFailed, detail).WithFieldErrors(fields...)
}

func Unauthorized(detail string) *Error {
	return New(http.StatusUnauthorized, CodeUnauthorized, detail)
}

func Forbidden(detail string) *Error {
	return New(http.StatusForbidden, CodeForbidden, detail)
}

func NotFound(detail string) *Error {
	return New(http.StatusNotFound, CodeNotFound, detail)
}

func Conflict(detail string) *Error {
	return New(http.StatusConflict, CodeConflict, detail)
}

func IdempotencyConflict(detail string) *Error {
	return New(http.StatusConflict, CodeIdempotencyConflict, detail).
		WithRemediation("Use a new Idempotency-Key for a modified request payload.")
}

func TooLarge(detail string) *Error {
	return New(http.StatusRequestEntityTooLarge, CodeTooLarge, detail)
}

func Unsupported(detail string) *Error {
	return New(http.StatusUnsupportedMediaType, CodeUnsupportedMediaType, detail)
}

func SSRFBlocked(detail string) *Error {
	return New(http.StatusUnprocessableEntity, CodeSSRFBlocked, detail)
}

func ChallengeRequired(kind ChallengeKind, detail, remediation string) *Error {
	return New(http.StatusUnprocessableEntity, CodeChallengeRequired, detail).
		WithChallenge(kind).
		WithRemediation(remediation)
}

func SessionExpired(detail, remediation string) *Error {
	return New(http.StatusUnprocessableEntity, CodeSessionExpired, detail).
		WithChallenge(ChallengeLoginRequired).
		WithRemediation(remediation)
}

func QuotaExhausted(detail string, retryAfter int) *Error {
	return New(http.StatusTooManyRequests, CodeQuotaExhausted, detail).
		WithRetryAfter(retryAfter).
		WithRemediation("Add or reactivate credentials, or wait for daily quota reset.")
}

func RateLimited(detail string, retryAfter int) *Error {
	return New(http.StatusTooManyRequests, CodeRateLimited, detail).
		WithRetryAfter(retryAfter)
}

func FloodWait(detail string, retryAfter int) *Error {
	return New(http.StatusTooManyRequests, CodeFloodWait, detail).
		WithRetryAfter(retryAfter)
}

func Timeout(detail string, err error) *Error {
	return New(http.StatusGatewayTimeout, CodeTimeout, detail).
		WithRetryable(true).
		WithCause(err)
}

func Upstream(detail string, err error) *Error {
	return New(http.StatusBadGateway, CodeUpstreamError, detail).
		WithRetryable(true).
		WithCause(err)
}

func ArchiveEncrypted(detail string) *Error {
	return New(http.StatusUnprocessableEntity, CodeArchiveEncrypted, detail).
		WithRemediation("Password-protected archives cannot be unpacked automatically.")
}

func ArchiveNoBook(detail string) *Error {
	return New(http.StatusUnprocessableEntity, CodeArchiveNoBook, detail)
}

func ArchiveBomb(detail string) *Error {
	return New(http.StatusUnprocessableEntity, CodeArchiveBomb, detail)
}

func CheckTaskRunning(detail string) *Error {
	return New(http.StatusConflict, CodeCheckTaskRunning, detail).
		WithRemediation("Wait for or cancel the running check task before starting another.")
}

func Internal(detail string, err error) *Error {
	return New(http.StatusInternalServerError, CodeInternalError, detail).WithCause(err)
}
