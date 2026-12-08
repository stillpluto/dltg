package netproxy

import (
	"bufio"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/net/proxy"
)

// DialFunc 与 gotd/td dcs.PlainOptions.Dial 签名保持一致。
type DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error)

// NewDialer 根据代理 URL 构造拨号函数，支持直连、SOCKS5/SOCKS5H 与 HTTP CONNECT 隧道。
func NewDialer(proxyURL string) (DialFunc, error) {
	raw := strings.TrimSpace(proxyURL)
	baseDialer := &net.Dialer{
		Timeout:   15 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	if raw == "" {
		return baseDialer.DialContext, nil
	}

	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("parse proxy url %q: %w", raw, err)
	}

	switch strings.ToLower(u.Scheme) {
	case "socks5", "socks5h":
		var auth *proxy.Auth
		if u.User != nil {
			pw, _ := u.User.Password()
			auth = &proxy.Auth{
				User:     u.User.Username(),
				Password: pw,
			}
		}
		d, err := proxy.SOCKS5("tcp", u.Host, auth, baseDialer)
		if err != nil {
			return nil, fmt.Errorf("create socks5 dialer: %w", err)
		}
		cd, ok := d.(proxy.ContextDialer)
		if !ok {
			return func(ctx context.Context, network, addr string) (net.Conn, error) {
				return d.Dial(network, addr)
			}, nil
		}
		return cd.DialContext, nil

	case "http":
		var authHeader string
		if u.User != nil {
			pw, _ := u.User.Password()
			creds := base64.StdEncoding.EncodeToString([]byte(u.User.Username() + ":" + pw))
			authHeader = "Basic " + creds
		}
		proxyHost := u.Host
		return func(ctx context.Context, network, addr string) (net.Conn, error) {
			return dialHTTPConnect(ctx, baseDialer, proxyHost, authHeader, addr)
		}, nil

	default:
		return nil, fmt.Errorf("unsupported proxy scheme %q", u.Scheme)
	}
}

func dialHTTPConnect(ctx context.Context, baseDialer *net.Dialer, proxyHost, authHeader, targetAddr string) (net.Conn, error) {
	conn, err := baseDialer.DialContext(ctx, "tcp", proxyHost)
	if err != nil {
		return nil, fmt.Errorf("dial http proxy %s: %w", proxyHost, err)
	}

	// 若握手阶段尚未结束而 ctx 被取消，主动关闭底层连接解除阻塞。
	stopCancel := context.AfterFunc(ctx, func() {
		_ = conn.Close()
	})
	cleanup := true
	defer func() {
		if cleanup {
			stopCancel()
			_ = conn.Close()
		}
	}()

	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	} else {
		_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
	}

	req := &http.Request{
		Method: http.MethodConnect,
		URL:    &url.URL{Opaque: targetAddr},
		Host:   targetAddr,
		Header: make(http.Header),
	}
	if authHeader != "" {
		req.Header.Set("Proxy-Authorization", authHeader)
	}
	if err := req.Write(conn); err != nil {
		return nil, fmt.Errorf("write CONNECT request to %s: %w", proxyHost, err)
	}

	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		return nil, fmt.Errorf("read CONNECT response from %s: %w", proxyHost, err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("http proxy CONNECT %s rejected with %s", targetAddr, resp.Status)
	}

	// 停止取消监听（若已在取消过程中则关闭连接并报错），并清除握手 deadline。
	if !stopCancel() {
		return nil, ctx.Err()
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		return nil, fmt.Errorf("clear proxy handshake deadline: %w", err)
	}

	cleanup = false
	if br.Buffered() > 0 {
		return &bufferedConn{Conn: conn, r: br}, nil
	}
	return conn, nil
}

// bufferedConn 确保 bufio.Reader 在读取 CONNECT 响应时预读出的后续字节不会丢失。
type bufferedConn struct {
	net.Conn
	r io.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) {
	return c.r.Read(p)
}
