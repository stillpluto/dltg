package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pluto/dltg/internal/service"
)

type stubSender struct {
	mu           sync.Mutex
	status       service.SenderStatusSnapshot
	textReqs     []service.SendTextRequest
	mediaReqs    []service.SendMediaRequest
	mediaBytes   [][]byte
	nextTextErr  error
	nextMediaErr error
	seq          atomic.Int32
}

func newReadyStubSender() *stubSender {
	return &stubSender{
		status: service.SenderStatusSnapshot{
			AuthStatus:       service.AuthStateAuthenticated,
			MTProtoConnected: true,
			Target: service.TargetSummary{
				UserID:      123456,
				Username:    "alice",
				DisplayName: "Alice",
			},
		},
	}
}

func (s *stubSender) Status() service.SenderStatusSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status
}

func (s *stubSender) SendText(_ context.Context, req service.SendTextRequest) (service.SendResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.nextTextErr != nil {
		err := s.nextTextErr
		s.nextTextErr = nil
		return service.SendResult{}, err
	}
	s.textReqs = append(s.textReqs, req)
	id := int(s.seq.Add(1))
	return service.SendResult{MessageID: id, Date: 1700000000 + int64(id)}, nil
}

func (s *stubSender) SendMedia(_ context.Context, req service.SendMediaRequest) (service.SendResult, error) {
	data, err := os.ReadFile(req.TempPath)
	if err != nil {
		return service.SendResult{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.nextMediaErr != nil {
		err := s.nextMediaErr
		s.nextMediaErr = nil
		return service.SendResult{}, err
	}
	s.mediaReqs = append(s.mediaReqs, req)
	s.mediaBytes = append(s.mediaBytes, data)
	id := int(s.seq.Add(1))
	return service.SendResult{MessageID: id, Date: 1700000000 + int64(id)}, nil
}

func startTestHTTPServer(t *testing.T, listen string, maxMedia int64, sender *stubSender) (*Server, *Client, func()) {
	t.Helper()
	disp := service.NewDispatcher(sender, service.DispatcherOptions{
		IntervalSeconds: 1,
		Burst:           20,
		QueueCapacity:   16,
	})
	dCtx, dCancel := context.WithCancel(context.Background())
	disp.Start(dCtx)

	srv := NewServer(listen, "super-secret-token-12345", maxMedia, disp, log.New(io.Discard, "", 0))
	if err := srv.Start(); err != nil {
		dCancel()
		t.Fatalf("srv.Start(%s): %v", listen, err)
	}
	client := NewClient(srv.Addr(), "super-secret-token-12345")
	cleanup := func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		_ = disp.Shutdown(shutCtx)
		dCancel()
	}
	return srv, client, cleanup
}

func TestHTTPAPIAuthValidationAndTextEndpoints(t *testing.T) {
	sender := newReadyStubSender()
	srv, client, cleanup := startTestHTTPServer(t, "127.0.0.1:0", 1024*1024, sender)
	defer cleanup()

	baseURL := "http://" + srv.Addr()
	rawHTTP := &http.Client{Timeout: 5 * time.Second}
	defer rawHTTP.CloseIdleConnections()

	// 1. /healthz 无需鉴权
	resp, err := rawHTTP.Get(baseURL + "/healthz")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /healthz failed: err=%v status=%v", err, resp)
	}
	_ = resp.Body.Close()

	// 2. /v1/status 无 Token 与错误 Token 必须返回 401
	req, _ := http.NewRequest(http.MethodGet, baseURL+"/v1/status", nil)
	resp, err = rawHTTP.Do(req)
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got err=%v resp=%v", err, resp)
	}
	_ = resp.Body.Close()

	badClient := NewClient(srv.Addr(), "wrong-token")
	if _, err := badClient.Status(context.Background()); err == nil {
		t.Fatal("expected error with wrong token")
	}

	// 3. 正常状态查询
	st, err := client.Status(context.Background())
	if err != nil || !st.OK || st.Target.UserID != 123456 {
		t.Fatalf("unexpected status: %+v err=%v", st, err)
	}

	// 4. 禁止传入未定义字段（如 "to"），防止误以为支持指定收件人
	rawReq, _ := http.NewRequest(http.MethodPost, baseURL+"/v1/messages", strings.NewReader(`{"text":"hi","to":"@bob"}`))
	rawReq.Header.Set("Authorization", "Bearer super-secret-token-12345")
	rawReq.Header.Set("Content-Type", "application/json")
	resp, err = rawHTTP.Do(rawReq)
	if err != nil || resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for unknown field 'to', got err=%v resp=%v", err, resp)
	}
	_ = resp.Body.Close()

	// 5. disable_preview 默认 true，显式 false 可覆盖
	if _, err := client.SendText(context.Background(), SendMessagePayload{Text: "first"}); err != nil {
		t.Fatalf("SendText first: %v", err)
	}
	f := false
	if _, err := client.SendText(context.Background(), SendMessagePayload{Text: "second", DisablePreview: &f, ParseMode: "markdown"}); err != nil {
		t.Fatalf("SendText second: %v", err)
	}
	sender.mu.Lock()
	if len(sender.textReqs) != 2 || !sender.textReqs[0].DisablePreview || sender.textReqs[1].DisablePreview {
		t.Fatalf("unexpected DisablePreview handling: %+v", sender.textReqs)
	}
	sender.mu.Unlock()

	// 6. FLOOD_WAIT 返回 429 与 Retry-After 头
	sender.mu.Lock()
	sender.nextTextErr = service.NewRateLimitedError("FLOOD_WAIT_12", 12)
	sender.mu.Unlock()

	rawReq2, _ := http.NewRequest(http.MethodPost, baseURL+"/v1/messages", strings.NewReader(`{"text":"flood"}`))
	rawReq2.Header.Set("Authorization", "Bearer super-secret-token-12345")
	rawReq2.Header.Set("Content-Type", "application/json")
	resp, err = rawHTTP.Do(rawReq2)
	if err != nil {
		t.Fatalf("flood request error: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") != "13" {
		t.Fatalf("expected 429 with Retry-After=13, got status=%d header=%q", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
}

func TestHTTPAPIMediaUploadAndUnixSocket(t *testing.T) {
	sender := newReadyStubSender()
	dir := t.TempDir()
	// macOS sockaddr_un.sun_path 上限为 104 字节，t.TempDir() 路径通常过长，故使用 /tmp 短路径
	sockDir, err := os.MkdirTemp("/tmp", "dltg-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "d.sock")
	_, client, cleanup := startTestHTTPServer(t, "unix://"+sockPath, 1024, sender)
	defer cleanup()

	// 检查 unix socket 权限为 0600
	info, err := os.Stat(sockPath)
	if err != nil {
		t.Fatalf("stat unix socket: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 unix socket, got %04o", info.Mode().Perm())
	}

	// 1. PNG 图片以 auto 模式自动识别为 photo
	pngHeader := append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, bytes.Repeat([]byte{0x01}, 32)...)
	pngFile := filepath.Join(dir, "shot.png")
	if err := os.WriteFile(pngFile, pngHeader, 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := client.SendMedia(context.Background(), pngFile, SendMediaOptions{
		Kind:           "auto",
		Caption:        "**截图**",
		ParseMode:      "markdown",
		IdempotencyKey: "img-1",
	})
	if err != nil || res.MessageID == 0 || res.Deduplicated {
		t.Fatalf("SendMedia png failed: res=%+v err=%v", res, err)
	}

	// 相同 idempotency_key 幂等命中
	resDup, err := client.SendMedia(context.Background(), pngFile, SendMediaOptions{
		Kind:           "auto",
		IdempotencyKey: "img-1",
	})
	if err != nil || !resDup.Deduplicated || resDup.MessageID != res.MessageID {
		t.Fatalf("expected deduplicated media response, got res=%+v err=%v", resDup, err)
	}

	// 2. PNG 显式 kind=document 按原文件发送
	if _, err := client.SendMedia(context.Background(), pngFile, SendMediaOptions{Kind: "document"}); err != nil {
		t.Fatalf("SendMedia png as document failed: %v", err)
	}

	// 3. 文本文件以 kind=photo 发送必须返回 400
	txtFile := filepath.Join(dir, "report.txt")
	if err := os.WriteFile(txtFile, []byte("hello report"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = client.SendMedia(context.Background(), txtFile, SendMediaOptions{Kind: "photo"})
	var de *service.DomainError
	if !errors.As(err, &de) || de.HTTPStatus != http.StatusBadRequest {
		t.Fatalf("expected 400 for non-image photo upload, got %v", err)
	}

	// 4. 超大文件（> maxMedia=1024）返回 413
	bigFile := filepath.Join(dir, "big.bin")
	if err := os.WriteFile(bigFile, bytes.Repeat([]byte{'A'}, 2048), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = client.SendMedia(context.Background(), bigFile, SendMediaOptions{Kind: "document"})
	if !errors.As(err, &de) || de.HTTPStatus != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for oversized upload, got %v", err)
	}

	sender.mu.Lock()
	if len(sender.mediaReqs) != 2 {
		t.Fatalf("expected 2 media sends, got %d", len(sender.mediaReqs))
	}
	if sender.mediaReqs[0].Kind != service.MediaKindPhoto || sender.mediaReqs[0].Filename != "shot.png" {
		t.Fatalf("unexpected first media req: %+v", sender.mediaReqs[0])
	}
	if sender.mediaReqs[1].Kind != service.MediaKindDocument || !bytes.Equal(sender.mediaBytes[1], pngHeader) {
		t.Fatalf("unexpected second media req: %+v", sender.mediaReqs[1])
	}
	sender.mu.Unlock()

	// 验证 Shutdown 删除 socket 文件
	cleanup()
	if _, err := os.Stat(sockPath); !os.IsNotExist(err) {
		t.Fatalf("expected unix socket %s removed on shutdown", sockPath)
	}

	// 占位使用 json 包以便后续扩展断言
	_ = json.Valid
}
