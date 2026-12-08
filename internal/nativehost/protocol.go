package nativehost

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/pluto/dltg/internal/httpapi"
	"github.com/pluto/dltg/internal/service"
)

const (
	// MaxMessageBytes 对齐 Chrome Native Messaging 单条消息 1 MiB 上限。
	MaxMessageBytes = 1024 * 1024

	// ErrDaemonUnreachable 表示无法连接到本地 dltg serve 守护进程。
	ErrDaemonUnreachable = "DAEMON_UNREACHABLE"
)

// Client 抽象 Native Messaging Host 依赖的 dltg HTTP 客户端能力。
type Client interface {
	Status(ctx context.Context) (*service.StatusResponse, error)
	SendText(ctx context.Context, payload httpapi.SendMessagePayload) (*service.SendResult, error)
}

// Request 表示 Chrome 扩展发送给 dltg native-host 的 JSON 指令。
type Request struct {
	Action         string `json:"action"`
	Text           string `json:"text,omitempty"`
	ParseMode      string `json:"parse_mode,omitempty"`
	Silent         bool   `json:"silent,omitempty"`
	DisablePreview *bool  `json:"disable_preview,omitempty"`
	IdempotencyKey string `json:"idempotency_key,omitempty"`
}

// Response 表示 dltg native-host 返回给 Chrome 扩展的 JSON 响应。
type Response struct {
	OK           bool                    `json:"ok"`
	Status       *service.StatusResponse `json:"status,omitempty"`
	MessageID    int                     `json:"message_id,omitempty"`
	Date         int64                   `json:"date,omitempty"`
	Deduplicated bool                    `json:"deduplicated,omitempty"`
	Error        *ErrorDetail            `json:"error,omitempty"`
}

// ErrorDetail 描述结构化错误响应。
type ErrorDetail struct {
	Code              string `json:"code"`
	Message           string `json:"message"`
	RetryAfterSeconds int    `json:"retry_after_seconds,omitempty"`
}

// ReadMessage 从 Native Messaging 输入流读取单条 4 字节小端长度前缀消息。
func ReadMessage(r io.Reader) ([]byte, error) {
	var lenBuf [4]byte
	if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, io.EOF
		}
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, fmt.Errorf("truncated native message length header: %w", err)
		}
		return nil, fmt.Errorf("read native message length: %w", err)
	}

	length := binary.LittleEndian.Uint32(lenBuf[:])
	if length == 0 {
		return nil, errors.New("native message length must be positive")
	}
	if length > MaxMessageBytes {
		return nil, fmt.Errorf("native message exceeds %d bytes limit (got %d)", MaxMessageBytes, length)
	}

	payload := make([]byte, length)
	if _, err := io.ReadFull(r, payload); err != nil {
		return nil, fmt.Errorf("read native message body: %w", err)
	}
	return payload, nil
}

// WriteMessage 将响应序列化并以 Chrome Native Messaging 4 字节小端长度前缀写入输出流。
func WriteMessage(w io.Writer, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("marshal native message: %w", err)
	}
	if len(data) > MaxMessageBytes {
		return fmt.Errorf("native response exceeds %d bytes limit (got %d)", MaxMessageBytes, len(data))
	}

	var frame bytes.Buffer
	frame.Grow(4 + len(data))
	var lenBuf [4]byte
	binary.LittleEndian.PutUint32(lenBuf[:], uint32(len(data)))
	frame.Write(lenBuf[:])
	frame.Write(data)

	if _, err := w.Write(frame.Bytes()); err != nil {
		return fmt.Errorf("write native message: %w", err)
	}
	return nil
}

// ServeStdio 运行 Native Messaging 请求响应循环，直到输入流关闭或上下文取消。
func ServeStdio(ctx context.Context, r io.Reader, w io.Writer, client Client) error {
	for {
		if err := ctx.Err(); err != nil {
			return nil
		}

		raw, err := ReadMessage(r)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}

		resp := handleRequest(ctx, raw, client)
		if err := WriteMessage(w, resp); err != nil {
			return err
		}
	}
}

func handleRequest(ctx context.Context, raw []byte, client Client) Response {
	var req Request
	if err := json.Unmarshal(raw, &req); err != nil {
		return errorResponseFromDetail(string(service.ErrInvalidRequest), fmt.Sprintf("invalid json request: %v", err), 0)
	}

	action := strings.TrimSpace(req.Action)
	switch action {
	case "status":
		callCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		st, err := client.Status(callCtx)
		if err != nil {
			return mapClientError(err)
		}
		return Response{OK: true, Status: st}

	case "send_text":
		if strings.TrimSpace(req.Text) == "" {
			return errorResponseFromDetail(string(service.ErrInvalidRequest), "text must not be empty", 0)
		}
		disablePreview := true
		if req.DisablePreview != nil {
			disablePreview = *req.DisablePreview
		}
		parseMode := strings.TrimSpace(req.ParseMode)
		if parseMode == "" {
			parseMode = "plain"
		}

		callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		res, err := client.SendText(callCtx, httpapi.SendMessagePayload{
			Text:           req.Text,
			ParseMode:      parseMode,
			Silent:         req.Silent,
			DisablePreview: &disablePreview,
			IdempotencyKey: req.IdempotencyKey,
		})
		if err != nil {
			return mapClientError(err)
		}
		return Response{
			OK:           true,
			MessageID:    res.MessageID,
			Date:         res.Date,
			Deduplicated: res.Deduplicated,
		}

	default:
		return errorResponseFromDetail(string(service.ErrInvalidRequest), fmt.Sprintf("unsupported action %q", req.Action), 0)
	}
}

func mapClientError(err error) Response {
	var de *service.DomainError
	if errors.As(err, &de) {
		return errorResponseFromDetail(string(de.Code), de.Error(), de.RetryAfterSeconds)
	}
	return errorResponseFromDetail(
		ErrDaemonUnreachable,
		fmt.Sprintf("无法连接到本地 dltg 服务，请确认 dltg serve 正在运行: %v", err),
		0,
	)
}

func errorResponseFromDetail(code, msg string, retryAfter int) Response {
	return Response{
		OK: false,
		Error: &ErrorDetail{
			Code:              code,
			Message:           msg,
			RetryAfterSeconds: retryAfter,
		},
	}
}
