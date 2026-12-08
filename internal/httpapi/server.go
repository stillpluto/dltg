package httpapi

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/pluto/dltg/internal/service"
	"github.com/pluto/dltg/internal/tgclient"
)

const (
	maxJSONBodyBytes = 64 * 1024        // 64 KiB
	maxPhotoBytes    = 10 * 1024 * 1024 // Telegram photo 压缩图单张建议上限 10 MiB
	maxFormOverhead  = 1 * 1024 * 1024  // 1 MiB multipart 表单字段余量
)

// Server 提供本机 HTTP / Unix Domain Socket JSON API。
type Server struct {
	listen        string
	authToken     string
	maxMediaBytes int64
	dispatcher    *service.Dispatcher
	logger        *log.Logger

	httpSrv  *http.Server
	listener net.Listener
	unixSock string
}

// NewServer 构造 Local API Server。
func NewServer(listen, authToken string, maxMediaBytes int64, dispatcher *service.Dispatcher, logger *log.Logger) *Server {
	if logger == nil {
		logger = log.Default()
	}
	if maxMediaBytes <= 0 {
		maxMediaBytes = 50 * 1024 * 1024
	}
	s := &Server{
		listen:        listen,
		authToken:     authToken,
		maxMediaBytes: maxMediaBytes,
		dispatcher:    dispatcher,
		logger:        logger,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.handleHealthz)
	mux.HandleFunc("GET /v1/status", s.requireAuth(s.handleStatus))
	mux.HandleFunc("POST /v1/messages", s.requireAuth(s.handleSendMessage))
	mux.HandleFunc("POST /v1/media", s.requireAuth(s.handleSendMedia))

	s.httpSrv = &http.Server{
		Handler:           s.accessLog(mux),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	return s
}

// Start 绑定监听并异步启动 HTTP 服务。
func (s *Server) Start() error {
	var (
		ln  net.Listener
		err error
	)
	if strings.HasPrefix(s.listen, "unix://") {
		sockPath := strings.TrimPrefix(s.listen, "unix://")
		if err := os.MkdirAll(filepath.Dir(sockPath), 0o700); err != nil {
			return fmt.Errorf("create socket directory: %w", err)
		}
		_ = os.Remove(sockPath)
		ln, err = net.Listen("unix", sockPath)
		if err != nil {
			return fmt.Errorf("listen unix %q: %w", sockPath, err)
		}
		if err := os.Chmod(sockPath, 0o600); err != nil {
			_ = ln.Close()
			_ = os.Remove(sockPath)
			return fmt.Errorf("chmod socket %q: %w", sockPath, err)
		}
		s.unixSock = sockPath
	} else {
		ln, err = net.Listen("tcp", s.listen)
		if err != nil {
			return fmt.Errorf("listen tcp %q: %w", s.listen, err)
		}
	}
	s.listener = ln

	go func() {
		if err := s.httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.logger.Printf("[httpapi] serve error: %v", err)
		}
	}()
	return nil
}

// Addr 返回实际监听地址（用于测试获取随机端口）。
func (s *Server) Addr() string {
	if s.unixSock != "" {
		return "unix://" + s.unixSock
	}
	if s.listener != nil {
		return s.listener.Addr().String()
	}
	return s.listen
}

// Shutdown 优雅停止 HTTP 服务并清理 Unix Socket 文件。
func (s *Server) Shutdown(ctx context.Context) error {
	err := s.httpSrv.Shutdown(ctx)
	if s.unixSock != "" {
		_ = os.Remove(s.unixSock)
	}
	return err
}

func (s *Server) accessLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(sw, r)
		// 仅记录路由、状态码与耗时，绝不记录 Authorization 或请求体明文
		s.logger.Printf("[httpapi] %s %s -> %d (%s)", r.Method, r.URL.Path, sw.status, time.Since(start).Round(time.Millisecond))
	})
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (s *Server) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		hdr := r.Header.Get("Authorization")
		const prefix = "Bearer "
		if !strings.HasPrefix(hdr, prefix) {
			writeError(w, &service.DomainError{
				Code:       service.ErrUnauthorized,
				HTTPStatus: http.StatusUnauthorized,
				Message:    "missing or invalid bearer token",
			})
			return
		}
		got := hdr[len(prefix):]
		if subtle.ConstantTimeCompare([]byte(got), []byte(s.authToken)) != 1 {
			writeError(w, &service.DomainError{
				Code:       service.ErrUnauthorized,
				HTTPStatus: http.StatusUnauthorized,
				Message:    "missing or invalid bearer token",
			})
			return
		}
		next(w, r)
	}
}

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleStatus(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.dispatcher.Status())
}

// SendMessagePayload 定义 POST /v1/messages 请求 JSON。
type SendMessagePayload struct {
	Text           string `json:"text"`
	ParseMode      string `json:"parse_mode,omitempty"`
	Silent         bool   `json:"silent,omitempty"`
	DisablePreview *bool  `json:"disable_preview,omitempty"`
	IdempotencyKey string `json:"idempotency_key,omitempty"`
}

func (s *Server) handleSendMessage(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxJSONBodyBytes)
	var payload SendMessagePayload
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&payload); err != nil {
		writeError(w, service.NewInvalidRequestError(fmt.Sprintf("invalid json body: %v", err)))
		return
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		writeError(w, service.NewInvalidRequestError("request body must contain a single JSON object"))
		return
	}

	if err := tgclient.ValidateText(payload.Text, tgclient.MaxTextUTF16, true); err != nil {
		writeDomainOrInternal(w, err)
		return
	}
	mode, err := tgclient.ValidateParseMode(payload.ParseMode)
	if err != nil {
		writeDomainOrInternal(w, err)
		return
	}
	if len(payload.IdempotencyKey) > 128 {
		writeError(w, service.NewInvalidRequestError("idempotency_key must not exceed 128 characters"))
		return
	}

	disablePreview := true
	if payload.DisablePreview != nil {
		disablePreview = *payload.DisablePreview
	}

	res, err := s.dispatcher.SendText(r.Context(), service.SendTextRequest{
		Text:           payload.Text,
		ParseMode:      mode,
		Silent:         payload.Silent,
		DisablePreview: disablePreview,
		IdempotencyKey: payload.IdempotencyKey,
	})
	if err != nil {
		writeDomainOrInternal(w, err)
		return
	}
	writeSendSuccess(w, res)
}

func (s *Server) handleSendMedia(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, s.maxMediaBytes+maxFormOverhead)
	mr, err := r.MultipartReader()
	if err != nil {
		writeError(w, service.NewInvalidRequestError(fmt.Sprintf("expected multipart/form-data: %v", err)))
		return
	}

	var (
		tempPath       string
		filename       string
		detectedMIME   string
		fileSize       int64
		hasFile        bool
		kindStr        string
		caption        string
		parseMode      string
		silentStr      string
		idempotencyKey string
	)
	cleanupTemp := func() {
		if tempPath != "" {
			_ = os.Remove(tempPath)
			tempPath = ""
		}
	}
	handedOff := false
	defer func() {
		if !handedOff {
			cleanupTemp()
		}
	}()

	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				writeError(w, &service.DomainError{
					Code:       service.ErrInvalidRequest,
					HTTPStatus: http.StatusRequestEntityTooLarge,
					Message:    fmt.Sprintf("media exceeds max size limit (%d bytes)", s.maxMediaBytes),
				})
				return
			}
			writeError(w, service.NewInvalidRequestError(fmt.Sprintf("read multipart part: %v", err)))
			return
		}

		name := part.FormName()
		if name == "file" {
			if hasFile {
				_ = part.Close()
				writeError(w, service.NewInvalidRequestError("only a single file part is supported"))
				return
			}
			hasFile = true
			filename = filepath.Base(strings.TrimSpace(part.FileName()))
			if filename == "" || filename == "." {
				filename = "file"
			}
			tmpPath, sz, sniffed, status, ferr := s.saveUploadedPart(part)
			_ = part.Close()
			if ferr != nil {
				writeError(w, &service.DomainError{
					Code:       service.ErrInvalidRequest,
					HTTPStatus: status,
					Message:    ferr.Error(),
				})
				return
			}
			tempPath = tmpPath
			fileSize = sz
			detectedMIME = resolveMIME(sniffed, part.Header.Get("Content-Type"), filename)
			continue
		}

		valBytes, rerr := io.ReadAll(io.LimitReader(part, 16*1024+1))
		_ = part.Close()
		if rerr != nil {
			var maxErr *http.MaxBytesError
			if errors.As(rerr, &maxErr) {
				writeError(w, &service.DomainError{
					Code:       service.ErrInvalidRequest,
					HTTPStatus: http.StatusRequestEntityTooLarge,
					Message:    fmt.Sprintf("request exceeds max size limit (%d bytes)", s.maxMediaBytes),
				})
				return
			}
			writeError(w, service.NewInvalidRequestError(fmt.Sprintf("read form field %q: %v", name, rerr)))
			return
		}
		if len(valBytes) > 16*1024 {
			writeError(w, service.NewInvalidRequestError(fmt.Sprintf("form field %q too large", name)))
			return
		}
		val := string(valBytes)
		switch name {
		case "kind":
			kindStr = val
		case "caption":
			caption = val
		case "parse_mode":
			parseMode = val
		case "silent":
			silentStr = val
		case "idempotency_key":
			idempotencyKey = val
		default:
			writeError(w, service.NewInvalidRequestError(fmt.Sprintf("unknown form field %q", name)))
			return
		}
	}

	if !hasFile || fileSize == 0 {
		writeError(w, service.NewInvalidRequestError("non-empty 'file' part is required"))
		return
	}
	if err := tgclient.ValidateText(caption, tgclient.MaxCaptionUTF16, false); err != nil {
		writeDomainOrInternal(w, err)
		return
	}
	mode, err := tgclient.ValidateParseMode(parseMode)
	if err != nil {
		writeDomainOrInternal(w, err)
		return
	}
	if len(idempotencyKey) > 128 {
		writeError(w, service.NewInvalidRequestError("idempotency_key must not exceed 128 characters"))
		return
	}

	silent := false
	if strings.TrimSpace(silentStr) != "" {
		b, err := strconv.ParseBool(strings.TrimSpace(silentStr))
		if err != nil {
			writeError(w, service.NewInvalidRequestError("silent must be true or false"))
			return
		}
		silent = b
	}

	kind, err := resolveMediaKind(kindStr, detectedMIME, fileSize)
	if err != nil {
		writeDomainOrInternal(w, err)
		return
	}

	handedOff = true
	res, err := s.dispatcher.SendMedia(r.Context(), service.SendMediaRequest{
		TempPath:       tempPath,
		Filename:       filename,
		MIMEType:       detectedMIME,
		SizeBytes:      fileSize,
		Kind:           kind,
		Caption:        caption,
		ParseMode:      mode,
		Silent:         silent,
		IdempotencyKey: idempotencyKey,
	})
	if err != nil {
		writeDomainOrInternal(w, err)
		return
	}
	writeSendSuccess(w, res)
}

func (s *Server) saveUploadedPart(part *multipart.Part) (string, int64, string, int, error) {
	tmp, err := os.CreateTemp("", "dltg-upload-*")
	if err != nil {
		return "", 0, "", http.StatusInternalServerError, fmt.Errorf("create staging file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return "", 0, "", http.StatusInternalServerError, err
	}

	var head bytes.Buffer
	mw := io.MultiWriter(tmp, &headWriter{buf: &head, max: 512})
	n, err := io.Copy(mw, io.LimitReader(part, s.maxMediaBytes+1))
	if err != nil {
		_ = tmp.Close()
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return "", 0, "", http.StatusRequestEntityTooLarge, fmt.Errorf("media exceeds max size limit (%d bytes)", s.maxMediaBytes)
		}
		return "", 0, "", http.StatusBadRequest, fmt.Errorf("read uploaded file: %w", err)
	}
	if n > s.maxMediaBytes {
		_ = tmp.Close()
		return "", 0, "", http.StatusRequestEntityTooLarge, fmt.Errorf("media exceeds max size limit (%d bytes)", s.maxMediaBytes)
	}
	if err := tmp.Close(); err != nil {
		return "", 0, "", http.StatusInternalServerError, err
	}

	sniffed := http.DetectContentType(head.Bytes())
	cleanup = false
	return tmpName, n, sniffed, http.StatusOK, nil
}

type headWriter struct {
	buf *bytes.Buffer
	max int
}

func (h *headWriter) Write(p []byte) (int, error) {
	rem := h.max - h.buf.Len()
	if rem > 0 {
		take := p
		if len(take) > rem {
			take = take[:rem]
		}
		_, _ = h.buf.Write(take)
	}
	return len(p), nil
}

func resolveMIME(sniffed, partHeader, filename string) string {
	// 优先采用字节嗅探结果；若嗅探仅识别出通用二进制/文本，则回退参考扩展名或表单头
	if sniffed != "" && sniffed != "application/octet-stream" && !strings.HasPrefix(sniffed, "text/plain") {
		return sniffed
	}
	if ext := filepath.Ext(filename); ext != "" {
		if byExt := mime.TypeByExtension(ext); byExt != "" {
			if mediaType, _, err := mime.ParseMediaType(byExt); err == nil {
				return mediaType
			}
			return byExt
		}
	}
	if partHeader != "" {
		if mediaType, _, err := mime.ParseMediaType(partHeader); err == nil && mediaType != "application/octet-stream" {
			return mediaType
		}
	}
	if sniffed != "" {
		return sniffed
	}
	return "application/octet-stream"
}

func isTelegramPhotoMIME(m string) bool {
	switch strings.ToLower(m) {
	case "image/jpeg", "image/png", "image/webp":
		return true
	default:
		return false
	}
}

func resolveMediaKind(rawKind, mimeType string, size int64) (service.MediaKind, error) {
	k := strings.ToLower(strings.TrimSpace(rawKind))
	if k == "" || k == string(service.MediaKindAuto) {
		if isTelegramPhotoMIME(mimeType) && size <= maxPhotoBytes {
			return service.MediaKindPhoto, nil
		}
		return service.MediaKindDocument, nil
	}
	switch service.MediaKind(k) {
	case service.MediaKindPhoto:
		if !isTelegramPhotoMIME(mimeType) {
			return "", service.NewInvalidRequestError(fmt.Sprintf("kind=photo requires jpeg/png/webp image, detected %q", mimeType))
		}
		if size > maxPhotoBytes {
			return "", service.NewInvalidRequestError(fmt.Sprintf("kind=photo exceeds 10 MiB limit (got %d bytes); use kind=document instead", size))
		}
		return service.MediaKindPhoto, nil
	case service.MediaKindDocument:
		return service.MediaKindDocument, nil
	default:
		return "", service.NewInvalidRequestError(fmt.Sprintf("unsupported kind %q: must be auto, photo, or document", rawKind))
	}
}

func writeSendSuccess(w http.ResponseWriter, res service.SendResult) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"message_id":   res.MessageID,
		"date":         res.Date,
		"deduplicated": res.Deduplicated,
	})
}

func writeDomainOrInternal(w http.ResponseWriter, err error) {
	var de *service.DomainError
	if errors.As(err, &de) {
		writeError(w, de)
		return
	}
	writeError(w, &service.DomainError{
		Code:       service.ErrInternal,
		HTTPStatus: http.StatusInternalServerError,
		Message:    err.Error(),
	})
}

func writeError(w http.ResponseWriter, de *service.DomainError) {
	if de.HTTPStatus == http.StatusTooManyRequests && de.RetryAfterSeconds > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(de.RetryAfterSeconds))
	}
	errObj := map[string]any{
		"code":    de.Code,
		"message": de.Message,
	}
	if de.RetryAfterSeconds > 0 {
		errObj["retry_after_seconds"] = de.RetryAfterSeconds
	}
	writeJSON(w, de.HTTPStatus, map[string]any{
		"ok":    false,
		"error": errObj,
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
