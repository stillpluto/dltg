package tgclient

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/dcs"
	"github.com/gotd/td/telegram/message"
	"github.com/gotd/td/telegram/uploader"
	"github.com/gotd/td/tg"
	"github.com/pluto/dltg/internal/config"
	"github.com/pluto/dltg/internal/netproxy"
	"github.com/pluto/dltg/internal/service"
)

const (
	pingInterval   = 45 * time.Second
	pingTimeout    = 10 * time.Second
	minBackoff     = 1 * time.Second
	maxBackoff     = 30 * time.Second
	startupTimeout = 30 * time.Second
)

// Manager 维护个人账号的 MTProto 长连接、心跳保活、目标锁定与图文发送。
type Manager struct {
	cfg    *config.Config
	dial   netproxy.DialFunc
	logger *log.Logger

	mu         sync.RWMutex
	authStatus service.AuthState
	connected  bool
	lastError  string
	target     service.TargetSummary
	targetPeer *tg.InputPeerUser
	sender     *message.Sender
	uploader   *uploader.Uploader
	connCancel context.CancelFunc
}

// NewManager 构造 MTProto 管理器（需调用 Run 启动并维持连接）。
func NewManager(cfg *config.Config, logger *log.Logger) (*Manager, error) {
	dial, err := netproxy.NewDialer(cfg.Telegram.ProxyURL)
	if err != nil {
		return nil, err
	}
	if logger == nil {
		logger = log.Default()
	}
	return &Manager{
		cfg:        cfg,
		dial:       dial,
		logger:     logger,
		authStatus: service.AuthStateStarting,
		target: service.TargetSummary{
			UserID:      cfg.Target.UserID,
			Username:    cfg.Target.UsernameSnapshot,
			DisplayName: cfg.Target.DisplayName,
		},
	}, nil
}

// Status 返回只读状态快照。
func (m *Manager) Status() service.SenderStatusSnapshot {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return service.SenderStatusSnapshot{
		AuthStatus:       m.authStatus,
		MTProtoConnected: m.connected,
		Target:           m.target,
		LastError:        m.lastError,
	}
}

// Run 维持长连接与心跳探测；遇网络或休眠断线按指数退避重连，遇会话失效则静默待命等待人工介入。
func (m *Manager) Run(ctx context.Context) {
	backoff := minBackoff
	for {
		if ctx.Err() != nil {
			return
		}

		haltReconnect, err := m.runSession(ctx)
		if ctx.Err() != nil {
			return
		}
		if haltReconnect {
			m.logger.Printf("[tgclient] halted automatic reconnect: %v", err)
			<-ctx.Done()
			return
		}

		m.logger.Printf("[tgclient] connection ended (%v); reconnecting in %s", err, backoff)
		t := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

func (m *Manager) runSession(parentCtx context.Context) (bool, error) {
	connCtx, connCancel := context.WithCancel(parentCtx)
	defer connCancel()

	m.mu.Lock()
	m.connCancel = connCancel
	m.connected = false
	if m.authStatus != service.AuthStateAuthRequired && m.authStatus != service.AuthStateTargetMismatch {
		m.authStatus = service.AuthStateStarting
	}
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		m.connected = false
		m.sender = nil
		m.uploader = nil
		m.connCancel = nil
		m.mu.Unlock()
	}()

	client := telegram.NewClient(m.cfg.Telegram.APIID, m.cfg.Telegram.APIHash, telegram.Options{
		Resolver:       dcs.Plain(dcs.PlainOptions{Dial: m.dial}),
		SessionStorage: NewSecureFileStorage(m.cfg.Telegram.SessionPath),
		NoUpdates:      true,
	})

	var haltReconnect bool
	err := client.Run(connCtx, func(innerCtx context.Context) error {
		initCtx, initCancel := context.WithTimeout(innerCtx, startupTimeout)
		status, err := client.Auth().Status(initCtx)
		initCancel()
		if err != nil {
			de, fatal := ClassifyTGError(err)
			if fatal {
				m.markAuthFatal(service.AuthStateAuthRequired, de.Message)
				haltReconnect = true
			} else {
				m.markTransientError(err.Error())
			}
			return err
		}

		if !status.Authorized {
			m.markAuthFatal(service.AuthStateAuthRequired, "telegram session not authorized; run `dltg login`")
			haltReconnect = true
			return errors.New("not authorized")
		}

		resolveCtx, resolveCancel := context.WithTimeout(innerCtx, startupTimeout)
		pinnedUser, mismatch, err := resolvePinnedTarget(resolveCtx, client.API(), m.cfg.Target)
		resolveCancel()
		if err != nil {
			if mismatch {
				m.markAuthFatal(service.AuthStateTargetMismatch, err.Error())
				haltReconnect = true
				return err
			}
			de, fatal := ClassifyTGError(err)
			if fatal {
				m.markAuthFatal(service.AuthStateAuthRequired, de.Message)
				haltReconnect = true
				return err
			}
			m.markTransientError(err.Error())
			return err
		}

		up := client.Uploader()
		msgSender := message.NewSender(client.API()).WithUploader(up)

		m.mu.Lock()
		m.authStatus = service.AuthStateAuthenticated
		m.connected = true
		m.lastError = ""
		m.targetPeer = &tg.InputPeerUser{
			UserID:     pinnedUser.ID,
			AccessHash: pinnedUser.AccessHash,
		}
		m.target = service.TargetSummary{
			UserID:      pinnedUser.ID,
			Username:    pinnedUser.Username,
			DisplayName: formatDisplayName(pinnedUser),
		}
		m.sender = msgSender
		m.uploader = up
		m.mu.Unlock()

		m.logger.Printf("[tgclient] connected and pinned target user_id=%d", pinnedUser.ID)

		// 周期性心跳保活，尽快发现合盖休眠或代理断开造成的半开连接
		ticker := time.NewTicker(pingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-innerCtx.Done():
				return innerCtx.Err()
			case <-ticker.C:
				pCtx, pCancel := context.WithTimeout(innerCtx, pingTimeout)
				err := client.Ping(pCtx)
				pCancel()
				if err != nil {
					de, fatal := ClassifyTGError(err)
					if fatal {
						m.markAuthFatal(service.AuthStateAuthRequired, de.Message)
						haltReconnect = true
					} else {
						m.markTransientError(fmt.Sprintf("ping failed: %v", err))
					}
					return err
				}
			}
		}
	})

	if !haltReconnect && err != nil {
		if de, fatal := ClassifyTGError(err); fatal {
			m.markAuthFatal(service.AuthStateAuthRequired, de.Message)
			haltReconnect = true
		} else if parentCtx.Err() == nil {
			m.markTransientError(err.Error())
		}
	}
	return haltReconnect, err
}

func (m *Manager) markAuthFatal(state service.AuthState, msg string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.authStatus = state
	m.connected = false
	m.lastError = msg
}

func (m *Manager) markTransientError(msg string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.authStatus == service.AuthStateAuthRequired || m.authStatus == service.AuthStateTargetMismatch {
		return
	}
	m.connected = false
	m.lastError = msg
}

func (m *Manager) acquireReady() (*message.Sender, *uploader.Uploader, *tg.InputPeerUser, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	switch m.authStatus {
	case service.AuthStateAuthRequired:
		return nil, nil, nil, service.NewAuthRequiredError("telegram session requires re-authentication (run `dltg login`)", nil)
	case service.AuthStateTargetMismatch:
		return nil, nil, nil, service.NewAuthRequiredError("pinned target verification failed", nil)
	}
	if !m.connected || m.sender == nil || m.targetPeer == nil {
		return nil, nil, nil, service.NewUnavailableError("telegram client is not connected", nil)
	}
	return m.sender, m.uploader, m.targetPeer, nil
}

// SendText 向唯一锁定目标发送文本消息。
func (m *Manager) SendText(ctx context.Context, req service.SendTextRequest) (service.SendResult, error) {
	sender, _, peer, err := m.acquireReady()
	if err != nil {
		return service.SendResult{}, err
	}

	styled, err := BuildStyledText(req.Text, req.ParseMode)
	if err != nil {
		return service.SendResult{}, err
	}

	rnd, err := randomInt64()
	if err != nil {
		return service.SendResult{}, service.NewUnavailableError("generate random_id failed", err)
	}

	b := sender.To(peer).RandomID(rnd)
	if req.Silent {
		b = b.Silent()
	}
	if req.DisablePreview {
		b = b.NoWebpage()
	}

	updates, err := b.StyledText(ctx, styled)
	if err != nil {
		return service.SendResult{}, m.handleSendError(err)
	}
	msgID, date := ExtractSentMessageInfo(updates, time.Now())
	return service.SendResult{
		MessageID: msgID,
		Date:      date,
	}, nil
}

// SendMedia 上传临时媒体文件并向唯一锁定目标发送图片或原文件。
func (m *Manager) SendMedia(ctx context.Context, req service.SendMediaRequest) (service.SendResult, error) {
	sender, up, peer, err := m.acquireReady()
	if err != nil {
		return service.SendResult{}, err
	}
	if up == nil {
		return service.SendResult{}, service.NewUnavailableError("telegram uploader is not ready", nil)
	}

	var captionOpt []message.StyledTextOption
	if strings.TrimSpace(req.Caption) != "" {
		opt, err := BuildStyledText(req.Caption, req.ParseMode)
		if err != nil {
			return service.SendResult{}, err
		}
		captionOpt = []message.StyledTextOption{opt}
	}

	f, err := os.Open(req.TempPath)
	if err != nil {
		return service.SendResult{}, fmt.Errorf("open staged media: %w", err)
	}
	defer f.Close()

	filename := strings.TrimSpace(req.Filename)
	if filename == "" {
		filename = "file"
	}

	inputFile, err := up.FromReader(ctx, filename, f)
	if err != nil {
		return service.SendResult{}, m.handleSendError(err)
	}

	rnd, err := randomInt64()
	if err != nil {
		return service.SendResult{}, service.NewUnavailableError("generate random_id failed", err)
	}

	b := sender.To(peer).RandomID(rnd)
	if req.Silent {
		b = b.Silent()
	}

	var mediaOpt message.MediaOption
	if req.Kind == service.MediaKindPhoto {
		mediaOpt = message.UploadedPhoto(inputFile, captionOpt...)
	} else {
		doc := message.File(inputFile, captionOpt...).Filename(filename).ForceFile(true)
		if req.MIMEType != "" {
			doc = doc.MIME(req.MIMEType)
		}
		mediaOpt = doc
	}

	updates, err := b.Media(ctx, mediaOpt)
	if err != nil {
		return service.SendResult{}, m.handleSendError(err)
	}
	msgID, date := ExtractSentMessageInfo(updates, time.Now())
	return service.SendResult{
		MessageID: msgID,
		Date:      date,
	}, nil
}

func (m *Manager) handleSendError(err error) error {
	de, fatal := ClassifyTGError(err)
	if fatal {
		m.markAuthFatal(service.AuthStateAuthRequired, de.Message)
		m.mu.RLock()
		cancel := m.connCancel
		m.mu.RUnlock()
		if cancel != nil {
			cancel()
		}
	}
	return de
}

func randomInt64() (int64, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return 0, err
	}
	return int64(binary.LittleEndian.Uint64(b[:]) & ((1 << 63) - 1)), nil
}

func resolvePinnedTarget(ctx context.Context, api *tg.Client, target config.TargetConfig) (*tg.User, bool, error) {
	if target.UserID <= 0 {
		return nil, true, errors.New("target.user_id is not configured")
	}

	// 1. 优先使用 user_id + access_hash 直接核验
	if target.AccessHash != 0 {
		users, err := api.UsersGetUsers(ctx, []tg.InputUserClass{
			&tg.InputUser{
				UserID:     target.UserID,
				AccessHash: target.AccessHash,
			},
		})
		if err == nil {
			for _, u := range users {
				if usr, ok := u.(*tg.User); ok && usr.ID == target.UserID {
					return usr, false, nil
				}
			}
		}
	}

	// 2. 若提供了用户名快照，通过 username 解析并严格断言 user_id 一致，防止用户名易主劫持
	if uname := strings.TrimPrefix(strings.TrimSpace(target.UsernameSnapshot), "@"); uname != "" {
		resolved, err := api.ContactsResolveUsername(ctx, &tg.ContactsResolveUsernameRequest{Username: uname})
		if err != nil {
			return nil, false, fmt.Errorf("resolve pinned username @%s: %w", uname, err)
		}
		for _, u := range resolved.Users {
			if usr, ok := u.(*tg.User); ok {
				if usr.ID != target.UserID {
					return nil, true, fmt.Errorf("username @%s now resolves to user_id=%d, expected pinned user_id=%d", uname, usr.ID, target.UserID)
				}
				return usr, false, nil
			}
		}
	}

	// 3. 兜底从联系人列表或最近会话按 user_id 查找 access_hash
	if contacts, err := api.ContactsGetContacts(ctx, 0); err == nil {
		if mod, ok := contacts.AsModified(); ok {
			for _, u := range mod.Users {
				if usr, ok := u.(*tg.User); ok && usr.ID == target.UserID {
					return usr, false, nil
				}
			}
		}
	}
	if dialogs, err := api.MessagesGetDialogs(ctx, &tg.MessagesGetDialogsRequest{
		OffsetPeer: &tg.InputPeerEmpty{},
		Limit:      100,
	}); err == nil {
		if mod, ok := dialogs.AsModified(); ok {
			for _, u := range mod.GetUsers() {
				if usr, ok := u.(*tg.User); ok && usr.ID == target.UserID {
					return usr, false, nil
				}
			}
		}
	}

	return nil, false, fmt.Errorf("unable to resolve pinned target user_id=%d (ensure you have chatted with or saved the user)", target.UserID)
}

func formatDisplayName(u *tg.User) string {
	name := strings.TrimSpace(strings.TrimSpace(u.FirstName) + " " + strings.TrimSpace(u.LastName))
	if name != "" {
		return name
	}
	if u.Username != "" {
		return "@" + u.Username
	}
	return fmt.Sprintf("User#%d", u.ID)
}
