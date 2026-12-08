package service

import (
	"context"
	"net/http"
	"time"
)

// ErrorCode 定义服务层对外统一的稳定错误码。
type ErrorCode string

const (
	ErrInvalidRequest ErrorCode = "INVALID_REQUEST"
	ErrUnauthorized   ErrorCode = "UNAUTHORIZED"
	ErrRateLimited    ErrorCode = "RATE_LIMITED"
	ErrTGUnavailable  ErrorCode = "TG_UNAVAILABLE"
	ErrAuthRequired   ErrorCode = "AUTH_REQUIRED"
	ErrInternal       ErrorCode = "INTERNAL_ERROR"
)

// DomainError 携带 HTTP 状态码、领域错误码与可选冷却秒数。
type DomainError struct {
	Code              ErrorCode
	HTTPStatus        int
	Message           string
	RetryAfterSeconds int
	Err               error
}

func (e *DomainError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return string(e.Code)
}

func (e *DomainError) Unwrap() error {
	return e.Err
}

// NewRateLimitedError 构造 429 限流错误，确保至少给出 1 秒重试提示。
func NewRateLimitedError(msg string, retryAfter int) *DomainError {
	if retryAfter < 1 {
		retryAfter = 1
	}
	return &DomainError{
		Code:              ErrRateLimited,
		HTTPStatus:        http.StatusTooManyRequests,
		Message:           msg,
		RetryAfterSeconds: retryAfter,
	}
}

// NewUnavailableError 构造 503 临时不可用错误。
func NewUnavailableError(msg string, err error) *DomainError {
	return &DomainError{
		Code:       ErrTGUnavailable,
		HTTPStatus: http.StatusServiceUnavailable,
		Message:    msg,
		Err:        err,
	}
}

// NewAuthRequiredError 构造 503 会话/目标锁定失效错误。
func NewAuthRequiredError(msg string, err error) *DomainError {
	return &DomainError{
		Code:       ErrAuthRequired,
		HTTPStatus: http.StatusServiceUnavailable,
		Message:    msg,
		Err:        err,
	}
}

// NewInvalidRequestError 构造 400 参数校验错误。
func NewInvalidRequestError(msg string) *DomainError {
	return &DomainError{
		Code:       ErrInvalidRequest,
		HTTPStatus: http.StatusBadRequest,
		Message:    msg,
	}
}

// AuthState 表示 Telegram 会话与锁定目标的健康状态。
type AuthState string

const (
	AuthStateStarting       AuthState = "starting"
	AuthStateAuthenticated  AuthState = "authenticated"
	AuthStateAuthRequired   AuthState = "auth_required"
	AuthStateTargetMismatch AuthState = "target_mismatch"
)

// TargetSummary 描述当前锁定目标账号摘要。
type TargetSummary struct {
	UserID      int64  `json:"user_id"`
	Username    string `json:"username,omitempty"`
	DisplayName string `json:"display_name,omitempty"`
}

// SenderStatusSnapshot 由底层 MTProto 客户端提供只读状态快照。
type SenderStatusSnapshot struct {
	AuthStatus       AuthState
	MTProtoConnected bool
	Target           TargetSummary
	LastError        string
}

// MediaKind 指定媒体发送方式。
type MediaKind string

const (
	MediaKindAuto     MediaKind = "auto"
	MediaKindPhoto    MediaKind = "photo"
	MediaKindDocument MediaKind = "document"
)

// SendTextRequest 表示待发送文本消息。
type SendTextRequest struct {
	Text           string
	ParseMode      string
	Silent         bool
	DisablePreview bool
	IdempotencyKey string
}

// SendMediaRequest 表示待发送媒体文件（由服务端临时文件承载）。
type SendMediaRequest struct {
	TempPath       string
	Filename       string
	MIMEType       string
	SizeBytes      int64
	Kind           MediaKind
	Caption        string
	ParseMode      string
	Silent         bool
	IdempotencyKey string
}

// SendResult 表示消息投递成功结果。
type SendResult struct {
	MessageID    int   `json:"message_id"`
	Date         int64 `json:"date"`
	Deduplicated bool  `json:"deduplicated"`
}

// QueueStatus 描述发送队列实时状态。
type QueueStatus struct {
	Pending  int `json:"pending"`
	Capacity int `json:"capacity"`
}

// RateLimitStatus 描述冷却与限流状态。
type RateLimitStatus struct {
	CoolingDown       bool `json:"cooling_down"`
	RetryAfterSeconds int  `json:"retry_after_seconds"`
}

// StatusResponse 对应 GET /v1/status 完整响应。
type StatusResponse struct {
	OK               bool            `json:"ok"`
	AuthStatus       AuthState       `json:"auth_status"`
	MTProtoConnected bool            `json:"mtproto_connected"`
	Target           TargetSummary   `json:"target"`
	Queue            QueueStatus     `json:"queue"`
	RateLimit        RateLimitStatus `json:"rate_limit"`
	LastError        string          `json:"last_error,omitempty"`
}

// Sender 抽象底层 Telegram 消息投递能力。
type Sender interface {
	SendText(ctx context.Context, req SendTextRequest) (SendResult, error)
	SendMedia(ctx context.Context, req SendMediaRequest) (SendResult, error)
	Status() SenderStatusSnapshot
}

// Clock 抽象时间与定时等待，便于单测确定性推进时间。
type Clock interface {
	Now() time.Time
	SleepContext(ctx context.Context, d time.Duration) error
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

func (realClock) SleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
