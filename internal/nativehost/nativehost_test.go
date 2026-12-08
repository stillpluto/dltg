package nativehost

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pluto/dltg/internal/httpapi"
	"github.com/pluto/dltg/internal/service"
)

type stubClient struct {
	statusResp *service.StatusResponse
	statusErr  error
	sendResp   *service.SendResult
	sendErr    error
	lastSend   *httpapi.SendMessagePayload
}

func (s *stubClient) Status(_ context.Context) (*service.StatusResponse, error) {
	if s.statusErr != nil {
		return nil, s.statusErr
	}
	return s.statusResp, nil
}

func (s *stubClient) SendText(_ context.Context, payload httpapi.SendMessagePayload) (*service.SendResult, error) {
	cp := payload
	s.lastSend = &cp
	if s.sendErr != nil {
		return nil, s.sendErr
	}
	return s.sendResp, nil
}

func encodeFrame(t *testing.T, v any) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := WriteMessage(&buf, v); err != nil {
		t.Fatalf("WriteMessage failed: %v", err)
	}
	return buf.Bytes()
}

func decodeAllResponses(t *testing.T, r io.Reader) []Response {
	t.Helper()
	var out []Response
	for {
		raw, err := ReadMessage(r)
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatalf("ReadMessage failed: %v", err)
		}
		var resp Response
		if err := json.Unmarshal(raw, &resp); err != nil {
			t.Fatalf("unmarshal response: %v", err)
		}
		out = append(out, resp)
	}
}

func TestReadWriteMessage(t *testing.T) {
	var buf bytes.Buffer
	input := map[string]any{"action": "status", "ok": true}
	if err := WriteMessage(&buf, input); err != nil {
		t.Fatalf("WriteMessage error: %v", err)
	}

	got, err := ReadMessage(&buf)
	if err != nil {
		t.Fatalf("ReadMessage error: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(got, &parsed); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if parsed["action"] != "status" || parsed["ok"] != true {
		t.Fatalf("unexpected payload: %#v", parsed)
	}

	if _, err := ReadMessage(&buf); !errors.Is(err, io.EOF) {
		t.Fatalf("expected EOF on empty reader, got %v", err)
	}
}

func TestReadMessageErrors(t *testing.T) {
	// 1. 截断长度头
	if _, err := ReadMessage(bytes.NewReader([]byte{0x01, 0x00})); err == nil || errors.Is(err, io.EOF) {
		t.Fatalf("expected truncated header error, got %v", err)
	}

	// 2. 0 长度
	var zeroHdr [4]byte
	if _, err := ReadMessage(bytes.NewReader(zeroHdr[:])); err == nil {
		t.Fatal("expected error for zero length frame")
	}

	// 3. 超过 MaxMessageBytes
	var bigHdr [4]byte
	binary.LittleEndian.PutUint32(bigHdr[:], MaxMessageBytes+1)
	if _, err := ReadMessage(bytes.NewReader(bigHdr[:])); err == nil {
		t.Fatal("expected error for oversized frame")
	}

	// 4. 长度与正文不匹配（正文截断）
	var bodyTrunc bytes.Buffer
	var hdr [4]byte
	binary.LittleEndian.PutUint32(hdr[:], 10)
	bodyTrunc.Write(hdr[:])
	bodyTrunc.WriteString("abc")
	if _, err := ReadMessage(&bodyTrunc); err == nil {
		t.Fatal("expected error for truncated body")
	}
}

func TestServeStdioSuccessAndErrors(t *testing.T) {
	client := &stubClient{
		statusResp: &service.StatusResponse{
			OK:               true,
			AuthStatus:       service.AuthStateAuthenticated,
			MTProtoConnected: true,
			Target: service.TargetSummary{
				UserID:      12345,
				Username:    "alice",
				DisplayName: "Alice",
			},
		},
		sendResp: &service.SendResult{
			MessageID:    777,
			Date:         1796731200,
			Deduplicated: true,
		},
	}

	var in bytes.Buffer
	in.Write(encodeFrame(t, Request{Action: "status"}))
	in.Write(encodeFrame(t, Request{
		Action:         "send_text",
		Text:           "我正在浏览 GitHub (github.com)",
		Silent:         true,
		IdempotencyKey: "chrome-auto-1",
	}))
	in.Write(encodeFrame(t, Request{Action: "unknown_op"}))

	// 非法 JSON 帧
	badJSON := []byte("{not-json")
	var badHdr [4]byte
	binary.LittleEndian.PutUint32(badHdr[:], uint32(len(badJSON)))
	in.Write(badHdr[:])
	in.Write(badJSON)

	var out bytes.Buffer
	if err := ServeStdio(context.Background(), &in, &out, client); err != nil {
		t.Fatalf("ServeStdio failed: %v", err)
	}

	resps := decodeAllResponses(t, &out)
	if len(resps) != 4 {
		t.Fatalf("expected 4 responses, got %d", len(resps))
	}

	if !resps[0].OK || resps[0].Status == nil || resps[0].Status.Target.Username != "alice" {
		t.Fatalf("unexpected status response: %+v", resps[0])
	}

	if !resps[1].OK || resps[1].MessageID != 777 || !resps[1].Deduplicated {
		t.Fatalf("unexpected send_text response: %+v", resps[1])
	}
	if client.lastSend == nil || !client.lastSend.Silent || client.lastSend.ParseMode != "plain" ||
		client.lastSend.DisablePreview == nil || !*client.lastSend.DisablePreview {
		t.Fatalf("unexpected forwarded payload: %+v", client.lastSend)
	}

	if resps[2].OK || resps[2].Error == nil || resps[2].Error.Code != string(service.ErrInvalidRequest) {
		t.Fatalf("expected INVALID_REQUEST for unknown action, got %+v", resps[2])
	}
	if resps[3].OK || resps[3].Error == nil || resps[3].Error.Code != string(service.ErrInvalidRequest) {
		t.Fatalf("expected INVALID_REQUEST for bad json, got %+v", resps[3])
	}
}

func TestServeStdioErrorMapping(t *testing.T) {
	// 1. DomainError 透传 RetryAfterSeconds
	rlClient := &stubClient{
		sendErr: service.NewRateLimitedError("telegram flood wait active", 12),
	}
	var in bytes.Buffer
	in.Write(encodeFrame(t, Request{Action: "send_text", Text: "我正在浏览 Test (example.com)"}))
	var out bytes.Buffer
	if err := ServeStdio(context.Background(), &in, &out, rlClient); err != nil {
		t.Fatalf("ServeStdio failed: %v", err)
	}
	resps := decodeAllResponses(t, &out)
	if len(resps) != 1 || resps[0].OK || resps[0].Error == nil {
		t.Fatalf("unexpected response: %+v", resps)
	}
	if resps[0].Error.Code != string(service.ErrRateLimited) || resps[0].Error.RetryAfterSeconds != 12 {
		t.Fatalf("expected RATE_LIMITED retry_after=12, got %+v", resps[0].Error)
	}

	// 2. 普通连接错误映射为 DAEMON_UNREACHABLE
	connClient := &stubClient{
		statusErr: errors.New("dial tcp 127.0.0.1:18787: connect: connection refused"),
	}
	in.Reset()
	out.Reset()
	in.Write(encodeFrame(t, Request{Action: "status"}))
	if err := ServeStdio(context.Background(), &in, &out, connClient); err != nil {
		t.Fatalf("ServeStdio failed: %v", err)
	}
	resps = decodeAllResponses(t, &out)
	if len(resps) != 1 || resps[0].OK || resps[0].Error == nil || resps[0].Error.Code != ErrDaemonUnreachable {
		t.Fatalf("expected DAEMON_UNREACHABLE, got %+v", resps)
	}
}

func TestDeriveExtensionIDAndManifestMatchesExtension(t *testing.T) {
	if err := ValidateExtensionID(DefaultExtensionID); err != nil {
		t.Fatalf("DefaultExtensionID invalid: %v", err)
	}
	if err := ValidateExtensionID("invalid"); err == nil {
		t.Fatal("expected error for short extension id")
	}
	if err := ValidateExtensionID(strings.Repeat("z", 32)); err == nil {
		t.Fatal("expected error for non a-p characters")
	}

	manifestFile := filepath.Join("..", "..", "extensions", "chrome", "manifest.json")
	raw, err := os.ReadFile(manifestFile)
	if err != nil {
		t.Fatalf("read extension manifest.json: %v", err)
	}
	var mf struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal(raw, &mf); err != nil {
		t.Fatalf("parse extension manifest.json: %v", err)
	}
	derived, err := DeriveExtensionID(mf.Key)
	if err != nil {
		t.Fatalf("DeriveExtensionID failed: %v", err)
	}
	if derived != DefaultExtensionID {
		t.Fatalf("manifest key derives %q, want DefaultExtensionID %q", derived, DefaultExtensionID)
	}
}

func TestBuildInstallUninstallManifest(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)

	if _, err := BuildManifest("relative/dltg", []string{DefaultExtensionID}); err == nil {
		t.Fatal("expected error for relative binary path")
	}
	if _, err := BuildManifest("/usr/local/bin/dltg", []string{"bad"}); err == nil {
		t.Fatal("expected error for bad extension id")
	}

	installedPath, err := InstallManifest("chrome", "/usr/local/bin/dltg", []string{DefaultExtensionID, DefaultExtensionID})
	if err != nil {
		t.Fatalf("InstallManifest failed: %v", err)
	}
	wantPath := filepath.Join(tmpHome, "Library", "Application Support", "Google", "Chrome", "NativeMessagingHosts", HostName+".json")
	if installedPath != wantPath {
		t.Fatalf("installed path = %q, want %q", installedPath, wantPath)
	}

	data, err := os.ReadFile(installedPath)
	if err != nil {
		t.Fatalf("read installed manifest: %v", err)
	}
	var parsed nativeManifest
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("unmarshal installed manifest: %v", err)
	}
	if parsed.Name != HostName || parsed.Type != "stdio" || parsed.Path != "/usr/local/bin/dltg" {
		t.Fatalf("unexpected manifest content: %+v", parsed)
	}
	if len(parsed.AllowedOrigins) != 1 || parsed.AllowedOrigins[0] != "chrome-extension://"+DefaultExtensionID+"/" {
		t.Fatalf("unexpected allowed_origins: %+v", parsed.AllowedOrigins)
	}

	removedPath, err := UninstallManifest("chrome")
	if err != nil {
		t.Fatalf("UninstallManifest failed: %v", err)
	}
	if removedPath != installedPath {
		t.Fatalf("removed path = %q, want %q", removedPath, installedPath)
	}
	if _, err := os.Stat(installedPath); !os.IsNotExist(err) {
		t.Fatalf("expected manifest to be removed, stat err=%v", err)
	}
	// 再次卸载应当幂等成功
	if _, err := UninstallManifest("chrome"); err != nil {
		t.Fatalf("idempotent UninstallManifest failed: %v", err)
	}
}
