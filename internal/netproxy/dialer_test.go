package netproxy

import (
	"bufio"
	"context"
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

func startEchoServer(t *testing.T, greeting string) (string, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen echo: %v", err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				if greeting != "" {
					_, _ = io.WriteString(conn, greeting)
				}
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()
	return ln.Addr().String(), func() { _ = ln.Close() }
}

func TestDirectDialer(t *testing.T) {
	targetAddr, stop := startEchoServer(t, "")
	defer stop()

	dial, err := NewDialer("")
	if err != nil {
		t.Fatalf("NewDialer direct: %v", err)
	}
	conn, err := dial(context.Background(), "tcp", targetAddr)
	if err != nil {
		t.Fatalf("dial direct: %v", err)
	}
	defer conn.Close()

	_, _ = io.WriteString(conn, "ping")
	buf := make([]byte, 4)
	if _, err := io.ReadFull(conn, buf); err != nil {
		t.Fatalf("read echo: %v", err)
	}
	if string(buf) != "ping" {
		t.Fatalf("expected ping, got %q", string(buf))
	}
}

func TestHTTPConnectProxyWithAuthAndPipelinedPayload(t *testing.T) {
	targetAddr, stopTarget := startEchoServer(t, "")
	defer stopTarget()

	// 启动模拟 HTTP CONNECT 代理，支持 Basic Auth 并在 200 OK 后紧跟粘包数据
	proxyLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen http proxy: %v", err)
	}
	defer proxyLn.Close()

	expectedAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("alice:secret"))
	go func() {
		for {
			clientConn, err := proxyLn.Accept()
			if err != nil {
				return
			}
			go func(cc net.Conn) {
				defer cc.Close()
				br := bufio.NewReader(cc)
				req, err := http.ReadRequest(br)
				if err != nil {
					return
				}
				if req.Method != http.MethodConnect {
					_, _ = io.WriteString(cc, "HTTP/1.1 405 Method Not Allowed\r\n\r\n")
					return
				}
				if req.Header.Get("Proxy-Authorization") != expectedAuth {
					_, _ = io.WriteString(cc, "HTTP/1.1 407 Proxy Authentication Required\r\n\r\n")
					return
				}
				up, err := net.Dial("tcp", req.Host)
				if err != nil {
					_, _ = io.WriteString(cc, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
					return
				}
				defer up.Close()
				// 故意在同一写包中发送 200 OK 与额外载荷字节，验证 bufferedConn 不会丢字节
				_, _ = io.WriteString(cc, "HTTP/1.1 200 Connection Established\r\n\r\nHELLO-")
				go func() { _, _ = io.Copy(up, br) }()
				_, _ = io.Copy(cc, up)
			}(clientConn)
		}
	}()

	// 认证失败用例
	badDial, err := NewDialer("http://alice:wrong@" + proxyLn.Addr().String())
	if err != nil {
		t.Fatalf("NewDialer bad auth: %v", err)
	}
	if _, err := badDial(context.Background(), "tcp", targetAddr); err == nil || !strings.Contains(err.Error(), "407") {
		t.Fatalf("expected 407 error, got: %v", err)
	}

	// 认证成功 + 粘包保留用例
	goodDial, err := NewDialer("http://alice:secret@" + proxyLn.Addr().String())
	if err != nil {
		t.Fatalf("NewDialer good auth: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	conn, err := goodDial(ctx, "tcp", targetAddr)
	if err != nil {
		t.Fatalf("dial via http proxy: %v", err)
	}
	defer conn.Close()

	_, _ = io.WriteString(conn, "WORLD")
	buf := make([]byte, len("HELLO-WORLD"))
	if _, err := io.ReadFull(conn, buf); err != nil {
		t.Fatalf("read via http proxy: %v", err)
	}
	if string(buf) != "HELLO-WORLD" {
		t.Fatalf("expected HELLO-WORLD, got %q", string(buf))
	}
}

func TestSOCKS5ProxyWithAuth(t *testing.T) {
	targetAddr, stopTarget := startEchoServer(t, "")
	defer stopTarget()

	// 轻量 SOCKS5 服务器（支持 username/password 认证 + IPv4 CONNECT）
	proxyLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen socks5: %v", err)
	}
	defer proxyLn.Close()

	go func() {
		for {
			c, err := proxyLn.Accept()
			if err != nil {
				return
			}
			go handleMockSOCKS5(c, "u1", "p1")
		}
	}()

	dial, err := NewDialer("socks5://u1:p1@" + proxyLn.Addr().String())
	if err != nil {
		t.Fatalf("NewDialer socks5: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	conn, err := dial(ctx, "tcp", targetAddr)
	if err != nil {
		t.Fatalf("dial via socks5: %v", err)
	}
	defer conn.Close()

	_, _ = io.WriteString(conn, "socks-ok")
	buf := make([]byte, len("socks-ok"))
	if _, err := io.ReadFull(conn, buf); err != nil {
		t.Fatalf("read via socks5: %v", err)
	}
	if string(buf) != "socks-ok" {
		t.Fatalf("expected socks-ok, got %q", string(buf))
	}
}

func handleMockSOCKS5(cc net.Conn, wantUser, wantPass string) {
	defer cc.Close()
	hdr := make([]byte, 2)
	if _, err := io.ReadFull(cc, hdr); err != nil || hdr[0] != 0x05 {
		return
	}
	methods := make([]byte, int(hdr[1]))
	if _, err := io.ReadFull(cc, methods); err != nil {
		return
	}
	// 要求用户名/密码认证 (0x02)
	if _, err := cc.Write([]byte{0x05, 0x02}); err != nil {
		return
	}
	verLen := make([]byte, 2)
	if _, err := io.ReadFull(cc, verLen); err != nil || verLen[0] != 0x01 {
		return
	}
	user := make([]byte, int(verLen[1]))
	if _, err := io.ReadFull(cc, user); err != nil {
		return
	}
	pLen := make([]byte, 1)
	if _, err := io.ReadFull(cc, pLen); err != nil {
		return
	}
	pass := make([]byte, int(pLen[0]))
	if _, err := io.ReadFull(cc, pass); err != nil {
		return
	}
	if string(user) != wantUser || string(pass) != wantPass {
		_, _ = cc.Write([]byte{0x01, 0x01})
		return
	}
	_, _ = cc.Write([]byte{0x01, 0x00})

	req := make([]byte, 4)
	if _, err := io.ReadFull(cc, req); err != nil || req[1] != 0x01 {
		return
	}
	var host string
	switch req[3] {
	case 0x01: // IPv4
		ip := make([]byte, 4)
		if _, err := io.ReadFull(cc, ip); err != nil {
			return
		}
		host = net.IP(ip).String()
	case 0x03: // Domain
		dl := make([]byte, 1)
		if _, err := io.ReadFull(cc, dl); err != nil {
			return
		}
		dom := make([]byte, int(dl[0]))
		if _, err := io.ReadFull(cc, dom); err != nil {
			return
		}
		host = string(dom)
	default:
		return
	}
	portB := make([]byte, 2)
	if _, err := io.ReadFull(cc, portB); err != nil {
		return
	}
	port := int(portB[0])<<8 | int(portB[1])
	up, err := net.Dial("tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		_, _ = cc.Write([]byte{0x05, 0x05, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
		return
	}
	defer up.Close()
	_, _ = cc.Write([]byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, 0, 0})
	go func() { _, _ = io.Copy(up, cc) }()
	_, _ = io.Copy(cc, up)
}
