package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/pluto/dltg/internal/service"
)

// Client 为本机 CLI 与 Go 调用方提供访问 dltg 服务的轻量客户端，同时支持 TCP 与 Unix Domain Socket。
type Client struct {
	baseURL    string
	authToken  string
	httpClient *http.Client
}

// NewClient 根据 listen/baseURL 构造客户端（支持 "127.0.0.1:18787"、"http://127.0.0.1:18787"、"unix:///..."）。
func NewClient(listenOrURL, authToken string) *Client {
	addr := strings.TrimSpace(listenOrURL)
	transport := &http.Transport{
		DialContext: (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
	}
	baseURL := addr
	if strings.HasPrefix(addr, "unix://") {
		sockPath := strings.TrimPrefix(addr, "unix://")
		transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "unix", sockPath)
		}
		baseURL = "http://dltg.local"
	} else if !strings.HasPrefix(addr, "http://") && !strings.HasPrefix(addr, "https://") {
		baseURL = "http://" + addr
	}
	baseURL = strings.TrimRight(baseURL, "/")

	return &Client{
		baseURL:   baseURL,
		authToken: authToken,
		httpClient: &http.Client{
			Transport: transport,
			Timeout:   120 * time.Second,
		},
	}
}

// Status 查询服务运行状态。
func (c *Client) Status(ctx context.Context) (*service.StatusResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/v1/status", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.authToken)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, parseAPIError(resp.StatusCode, body)
	}
	var st service.StatusResponse
	if err := json.Unmarshal(body, &st); err != nil {
		return nil, err
	}
	return &st, nil
}

// SendText 发送文本消息。
func (c *Client) SendText(ctx context.Context, payload SendMessagePayload) (*service.SendResult, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/messages", bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.authToken)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, parseAPIError(resp.StatusCode, body)
	}
	return parseSendResponse(body)
}

// SendMediaOptions 配置媒体上传参数。
type SendMediaOptions struct {
	Kind           string
	Caption        string
	ParseMode      string
	Silent         bool
	IdempotencyKey string
}

// SendMedia 在客户端侧读取 filePath 并通过 multipart/form-data 流式上传给服务端。
func (c *Client) SendMedia(ctx context.Context, filePath string, opts SendMediaOptions) (*service.SendResult, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	writeErrCh := make(chan error, 1)

	go func() {
		var werr error
		defer func() {
			_ = mw.Close()
			if werr != nil {
				_ = pw.CloseWithError(werr)
			} else {
				_ = pw.Close()
			}
			writeErrCh <- werr
		}()

		writeField := func(k, v string) bool {
			if v == "" {
				return true
			}
			if err := mw.WriteField(k, v); err != nil {
				werr = err
				return false
			}
			return true
		}

		if !writeField("kind", opts.Kind) ||
			!writeField("caption", opts.Caption) ||
			!writeField("parse_mode", opts.ParseMode) ||
			!writeField("idempotency_key", opts.IdempotencyKey) {
			return
		}
		if opts.Silent && !writeField("silent", strconv.FormatBool(true)) {
			return
		}

		fw, err := mw.CreateFormFile("file", filepath.Base(filePath))
		if err != nil {
			werr = err
			return
		}
		if _, err := io.Copy(fw, f); err != nil {
			werr = err
			return
		}
	}()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/media", pr)
	if err != nil {
		_ = pr.Close()
		<-writeErrCh
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.authToken)
	req.Header.Set("Content-Type", mw.FormDataContentType())

	resp, err := c.httpClient.Do(req)
	werr := <-writeErrCh
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if werr != nil {
		return nil, werr
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, parseAPIError(resp.StatusCode, body)
	}
	return parseSendResponse(body)
}

func parseSendResponse(body []byte) (*service.SendResult, error) {
	var out struct {
		OK           bool  `json:"ok"`
		MessageID    int   `json:"message_id"`
		Date         int64 `json:"date"`
		Deduplicated bool  `json:"deduplicated"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, err
	}
	return &service.SendResult{
		MessageID:    out.MessageID,
		Date:         out.Date,
		Deduplicated: out.Deduplicated,
	}, nil
}

func parseAPIError(status int, body []byte) error {
	var out struct {
		Error struct {
			Code              service.ErrorCode `json:"code"`
			Message           string            `json:"message"`
			RetryAfterSeconds int               `json:"retry_after_seconds"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &out); err == nil && out.Error.Code != "" {
		return &service.DomainError{
			Code:              out.Error.Code,
			HTTPStatus:        status,
			Message:           out.Error.Message,
			RetryAfterSeconds: out.Error.RetryAfterSeconds,
		}
	}
	return fmt.Errorf("http %d: %s", status, strings.TrimSpace(string(body)))
}
