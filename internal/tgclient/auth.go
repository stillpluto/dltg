package tgclient

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/telegram/dcs"
	"github.com/gotd/td/tg"
	"github.com/pluto/dltg/internal/config"
	"github.com/pluto/dltg/internal/netproxy"
	"golang.org/x/term"
)

type terminalAuthenticator struct {
	reader *bufio.Reader
	out    io.Writer
}

func (a *terminalAuthenticator) Phone(_ context.Context) (string, error) {
	fmt.Fprint(a.out, "请输入你的 Telegram 手机号（含国际区号，如 +8613800138000）: ")
	line, err := a.reader.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return strings.TrimSpace(line), nil
}

func (a *terminalAuthenticator) Password(_ context.Context) (string, error) {
	fmt.Fprint(a.out, "请输入两步验证密码 (2FA，输入时不回显): ")
	if term.IsTerminal(int(os.Stdin.Fd())) {
		b, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(a.out)
		if err != nil {
			return "", err
		}
		return string(b), nil
	}
	line, err := a.reader.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}

func (a *terminalAuthenticator) AcceptTermsOfService(_ context.Context, tos tg.HelpTermsOfService) error {
	fmt.Fprintf(a.out, "\n[Telegram 服务条款]\n%s\n", tos.Text)
	return nil
}

func (a *terminalAuthenticator) SignUp(_ context.Context) (auth.UserInfo, error) {
	return auth.UserInfo{}, errors.New("this account is not registered on Telegram; please register via official app first")
}

func (a *terminalAuthenticator) Code(_ context.Context, sent *tg.AuthSentCode) (string, error) {
	fmt.Fprintf(a.out, "验证码已发送（类型 %T），请输入验证码: ", sent.Type)
	line, err := a.reader.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return strings.TrimSpace(line), nil
}

// RunInteractiveLogin 连接 Telegram，完成登录态认证，并交互式绑定唯一目标账号。
func RunInteractiveLogin(ctx context.Context, cfg *config.Config, in io.Reader, out io.Writer) error {
	if err := cfg.ValidateTelegramAndProxy(); err != nil {
		return err
	}
	dial, err := netproxy.NewDialer(cfg.Telegram.ProxyURL)
	if err != nil {
		return err
	}

	reader := bufio.NewReader(in)
	client := telegram.NewClient(cfg.Telegram.APIID, cfg.Telegram.APIHash, telegram.Options{
		Resolver:       dcs.Plain(dcs.PlainOptions{Dial: dial}),
		SessionStorage: NewSecureFileStorage(cfg.Telegram.SessionPath),
		NoUpdates:      true,
	})

	return client.Run(ctx, func(innerCtx context.Context) error {
		flow := auth.NewFlow(&terminalAuthenticator{reader: reader, out: out}, auth.SendCodeOptions{})
		if err := client.Auth().IfNecessary(innerCtx, flow); err != nil {
			return fmt.Errorf("telegram authentication failed: %w", err)
		}

		self, err := client.Self(innerCtx)
		if err != nil {
			return fmt.Errorf("fetch current account info: %w", err)
		}
		fmt.Fprintf(out, "\n已登录账号: %s (@%s, user_id=%d)\n", formatDisplayName(self), self.Username, self.ID)

		if cfg.Target.UserID > 0 {
			fmt.Fprintf(out, "当前已绑定目标: %s (@%s, user_id=%d)\n", cfg.Target.DisplayName, cfg.Target.UsernameSnapshot, cfg.Target.UserID)
			fmt.Fprint(out, "是否重新选择目标账号？[y/N]: ")
			ans, _ := reader.ReadString('\n')
			if !isYes(ans) {
				// 仍尝试刷新一下 access_hash
				if usr, mismatch, err := resolvePinnedTarget(innerCtx, client.API(), cfg.Target); err == nil && !mismatch {
					cfg.Target.AccessHash = usr.AccessHash
					cfg.Target.UsernameSnapshot = usr.Username
					cfg.Target.DisplayName = formatDisplayName(usr)
				}
				return nil
			}
		}

		return promptAndPinTarget(innerCtx, client.API(), cfg, reader, out)
	})
}

// RunInteractiveTargetBind 连接已登录的 Telegram 会话，解析并二次确认唯一目标账号。
func RunInteractiveTargetBind(ctx context.Context, cfg *config.Config, query string, in io.Reader, out io.Writer) error {
	if err := cfg.ValidateTelegramAndProxy(); err != nil {
		return err
	}
	dial, err := netproxy.NewDialer(cfg.Telegram.ProxyURL)
	if err != nil {
		return err
	}

	reader := bufio.NewReader(in)
	client := telegram.NewClient(cfg.Telegram.APIID, cfg.Telegram.APIHash, telegram.Options{
		Resolver:       dcs.Plain(dcs.PlainOptions{Dial: dial}),
		SessionStorage: NewSecureFileStorage(cfg.Telegram.SessionPath),
		NoUpdates:      true,
	})

	return client.Run(ctx, func(innerCtx context.Context) error {
		status, err := client.Auth().Status(innerCtx)
		if err != nil {
			return err
		}
		if !status.Authorized {
			return errors.New("telegram session is not logged in; run `dltg login` first")
		}
		if strings.TrimSpace(query) == "" {
			return promptAndPinTarget(innerCtx, client.API(), cfg, reader, out)
		}
		return resolveAndConfirmQuery(innerCtx, client.API(), cfg, query, reader, out)
	})
}

func promptAndPinTarget(ctx context.Context, api *tg.Client, cfg *config.Config, reader *bufio.Reader, out io.Writer) error {
	for {
		fmt.Fprint(out, "\n请输入唯一目标接收账号的 @username、user_id 或 me（发给自己 Saved Messages）: ")
		line, err := reader.ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		query := strings.TrimSpace(line)
		if query == "" {
			fmt.Fprintln(out, "输入不能为空，请重试。")
			continue
		}
		if err := resolveAndConfirmQuery(ctx, api, cfg, query, reader, out); err != nil {
			fmt.Fprintf(out, "绑定未完成: %v\n", err)
			if errors.Is(err, io.EOF) {
				return err
			}
			continue
		}
		return nil
	}
}

func resolveAndConfirmQuery(ctx context.Context, api *tg.Client, cfg *config.Config, query string, reader *bufio.Reader, out io.Writer) error {
	usr, err := lookupTargetUser(ctx, api, query)
	if err != nil {
		return err
	}
	fmt.Fprintln(out, "\n请核对目标账号信息（确认后所有消息将严格只发往此账号）：")
	fmt.Fprintf(out, "  显示名称 : %s\n", formatDisplayName(usr))
	fmt.Fprintf(out, "  用户名   : @%s\n", usr.Username)
	fmt.Fprintf(out, "  User ID  : %d\n", usr.ID)
	if usr.Phone != "" {
		fmt.Fprintf(out, "  手机号   : +%s\n", usr.Phone)
	}
	fmt.Fprint(out, "确认绑定该账号为唯一接收方？[y/N]: ")
	ans, err := reader.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if !isYes(ans) {
		return errors.New("canceled by user")
	}

	cfg.Target = config.TargetConfig{
		UserID:           usr.ID,
		AccessHash:       usr.AccessHash,
		UsernameSnapshot: usr.Username,
		DisplayName:      formatDisplayName(usr),
	}
	return nil
}

func lookupTargetUser(ctx context.Context, api *tg.Client, query string) (*tg.User, error) {
	q := strings.TrimSpace(query)
	if strings.EqualFold(q, "me") || strings.EqualFold(q, "self") {
		users, err := api.UsersGetUsers(ctx, []tg.InputUserClass{&tg.InputUserSelf{}})
		if err != nil {
			return nil, err
		}
		for _, u := range users {
			if usr, ok := u.(*tg.User); ok {
				return usr, nil
			}
		}
		return nil, errors.New("self user not found")
	}

	if id, err := strconv.ParseInt(q, 10, 64); err == nil && id > 0 {
		usr, _, err := resolvePinnedTarget(ctx, api, config.TargetConfig{UserID: id})
		return usr, err
	}

	uname := strings.TrimPrefix(q, "@")
	resolved, err := api.ContactsResolveUsername(ctx, &tg.ContactsResolveUsernameRequest{Username: uname})
	if err != nil {
		return nil, fmt.Errorf("resolve @%s: %w", uname, err)
	}
	for _, u := range resolved.Users {
		if usr, ok := u.(*tg.User); ok {
			return usr, nil
		}
	}
	return nil, fmt.Errorf("@%s did not resolve to a Telegram user account (groups/channels are not supported)", uname)
}

func isYes(s string) bool {
	v := strings.ToLower(strings.TrimSpace(s))
	return v == "y" || v == "yes"
}
