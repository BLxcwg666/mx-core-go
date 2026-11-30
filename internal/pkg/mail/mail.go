package mail

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"html/template"
	"net"
	"net/http"
	stdmail "net/mail"
	"net/smtp"
	"strings"
	"time"

	"go.uber.org/zap"
	"golang.org/x/net/proxy"
)

// Config holds mail provider settings (matches FullConfig.Mail).
type Config struct {
	Enable    bool               `json:"enable"`
	Host      string             `json:"host"`
	Port      int                `json:"port"`
	Secure    bool               `json:"secure"`
	User      string             `json:"user"`
	Pass      string             `json:"pass"`
	From      string             `json:"from"`
	Name      string             `json:"name"`
	ReplyTo   string             `json:"reply_to"`
	Socks5    *SOCKS5ProxyConfig `json:"socks5,omitempty"`
	UseResend bool               `json:"use_resend"`
	ResendKey string             `json:"resend_key"`
}

type SOCKS5ProxyConfig struct {
	Enable bool   `json:"enable"`
	Host   string `json:"host"`
	Port   int    `json:"port"`
	User   string `json:"user"`
	Pass   string `json:"pass"`
}

// Message is a single email to send.
type Message struct {
	To      []string
	Subject string
	HTML    string
	Text    string
	Headers map[string]string
}

// Sender sends emails via SMTP or Resend.
type Sender struct {
	cfg       Config
	logger    *zap.Logger
	templates map[string]string
}

// Template kinds, matching the admin panel's email template tabs.
const (
	TemplateOwner      = "owner"
	TemplateGuest      = "guest"
	TemplateNewsletter = "newsletter"
)

func New(cfg Config, opts ...SenderOption) *Sender {
	s := &Sender{cfg: cfg, logger: zap.NewNop()}
	for _, o := range opts {
		o(s)
	}
	return s
}

// SenderOption configures a mail Sender.
type SenderOption func(*Sender)

// WithTemplates sets user-defined EJS templates by kind; empty kinds keep the built-in template.
func WithTemplates(templates map[string]string) SenderOption {
	return func(s *Sender) {
		s.templates = templates
	}
}

// renderCustom renders the user's template for kind, or returns ok=false to use the built-in one.
func (s *Sender) renderCustom(kind string, props map[string]interface{}) (string, bool) {
	tpl := strings.TrimSpace(s.templates[kind])
	if tpl == "" {
		return "", false
	}
	html, err := RenderEJS(tpl, props)
	if err != nil {
		s.logger.Warn("render custom email template failed, using built-in template", zap.String("kind", kind), zap.Error(err))
		return "", false
	}
	return html, true
}

// WithLogger sets the logger for the mail sender.
func WithLogger(l *zap.Logger) SenderOption {
	return func(s *Sender) {
		if l != nil {
			s.logger = l.Named("MailService")
		}
	}
}

// Send dispatches an email. Uses Resend if configured, otherwise SMTP.
func (s *Sender) Send(msg Message) error {
	if !s.cfg.Enable {
		return nil
	}
	provider := "smtp"
	var err error
	if s.cfg.UseResend && s.cfg.ResendKey != "" {
		provider = "resend"
		err = s.sendResend(msg)
	} else {
		err = s.sendSMTP(msg)
	}
	if err != nil {
		s.logger.Warn("邮件发送失败", zap.Strings("to", msg.To), zap.String("subject", msg.Subject), zap.Error(err))
		return err
	}
	s.logger.Info("邮件发送成功", zap.Strings("to", msg.To), zap.String("subject", msg.Subject), zap.String("provider", provider))
	return nil
}

// sendSMTP sends via SMTP and supports implicit TLS / SOCKS5 proxy.
func (s *Sender) sendSMTP(msg Message) error {
	host := strings.TrimSpace(s.cfg.Host)
	if host == "" {
		return fmt.Errorf("smtp host is required")
	}
	port := s.cfg.Port
	if port == 0 {
		if s.cfg.Secure {
			port = 465
		} else {
			port = 587
		}
	}
	addr := fmt.Sprintf("%s:%d", host, port)

	fromHeader := s.resolveFromHeader()
	if fromHeader == "" {
		return fmt.Errorf("smtp from address is required")
	}
	recipients := normalizeRecipients(msg.To)
	if len(recipients) == 0 {
		return fmt.Errorf("email recipient is required")
	}
	envelopeFrom := envelopeAddress(fromHeader)
	body := buildMessageBytes(fromHeader, recipients, msg, s.cfg.ReplyTo)

	conn, err := s.dialSMTP(addr, host)
	if err != nil {
		return s.friendlySMTPError(err, port)
	}
	client, err := smtp.NewClient(conn, host)
	if err != nil {
		conn.Close()
		return s.friendlySMTPError(err, port)
	}
	defer client.Close()

	if !s.cfg.Secure {
		if ok, _ := client.Extension("STARTTLS"); ok {
			if err := client.StartTLS(&tls.Config{ServerName: host}); err != nil {
				return s.friendlySMTPError(err, port)
			}
		}
	}

	if strings.TrimSpace(s.cfg.User) != "" {
		if ok, _ := client.Extension("AUTH"); !ok {
			return s.friendlySMTPError(fmt.Errorf("smtp server does not support AUTH"), port)
		}
		auth := smtp.PlainAuth("", s.cfg.User, s.cfg.Pass, host)
		if err := client.Auth(auth); err != nil {
			return s.friendlySMTPError(err, port)
		}
	}

	if err := client.Mail(envelopeFrom); err != nil {
		return s.friendlySMTPError(err, port)
	}
	for _, to := range recipients {
		if err := client.Rcpt(to); err != nil {
			return s.friendlySMTPError(err, port)
		}
	}
	wc, err := client.Data()
	if err != nil {
		return s.friendlySMTPError(err, port)
	}
	if _, err := wc.Write(body); err != nil {
		_ = wc.Close()
		return s.friendlySMTPError(err, port)
	}
	if err := wc.Close(); err != nil {
		return s.friendlySMTPError(err, port)
	}
	if err := client.Quit(); err != nil {
		return s.friendlySMTPError(err, port)
	}
	return nil
}

func buildMessageBytes(from string, to []string, msg Message, replyTo string) []byte {
	var body bytes.Buffer
	writeHeader := func(key, value string) {
		if strings.TrimSpace(key) == "" || strings.TrimSpace(value) == "" {
			return
		}
		body.WriteString(fmt.Sprintf("%s: %s\r\n", key, value))
	}
	body.WriteString("MIME-Version: 1.0\r\n")
	body.WriteString(fmt.Sprintf("From: %s\r\n", from))
	body.WriteString(fmt.Sprintf("To: %s\r\n", strings.Join(to, ", ")))
	body.WriteString(fmt.Sprintf("Subject: %s\r\n", msg.Subject))
	if replyTo != "" {
		writeHeader("Reply-To", replyTo)
	}
	for key, value := range msg.Headers {
		writeHeader(key, value)
	}
	hasHTML := strings.TrimSpace(msg.HTML) != ""
	hasText := strings.TrimSpace(msg.Text) != ""
	if hasHTML && hasText {
		boundary := fmt.Sprintf("mix-space-%d", time.Now().UnixNano())
		body.WriteString(fmt.Sprintf("Content-Type: multipart/alternative; boundary=%q\r\n", boundary))
		body.WriteString("\r\n")
		body.WriteString(fmt.Sprintf("--%s\r\n", boundary))
		body.WriteString("Content-Type: text/plain; charset=UTF-8\r\n")
		body.WriteString("Content-Transfer-Encoding: 8bit\r\n\r\n")
		body.WriteString(msg.Text)
		body.WriteString("\r\n")
		body.WriteString(fmt.Sprintf("--%s\r\n", boundary))
		body.WriteString("Content-Type: text/html; charset=UTF-8\r\n")
		body.WriteString("Content-Transfer-Encoding: 8bit\r\n\r\n")
		body.WriteString(msg.HTML)
		body.WriteString("\r\n")
		body.WriteString(fmt.Sprintf("--%s--\r\n", boundary))
	} else if hasHTML {
		body.WriteString("Content-Type: text/html; charset=UTF-8\r\n")
		body.WriteString("Content-Transfer-Encoding: 8bit\r\n\r\n")
		body.WriteString(msg.HTML)
	} else {
		body.WriteString("Content-Type: text/plain; charset=UTF-8\r\n")
		body.WriteString("Content-Transfer-Encoding: 8bit\r\n\r\n")
		body.WriteString(msg.Text)
	}
	return body.Bytes()
}

func (s *Sender) dialSMTP(addr, host string) (net.Conn, error) {
	dialer, err := s.smtpDialer()
	if err != nil {
		return nil, err
	}
	conn, err := dialer.Dial("tcp", addr)
	if err != nil {
		return nil, err
	}
	if !s.cfg.Secure {
		return conn, nil
	}
	tlsConn := tls.Client(conn, &tls.Config{ServerName: host})
	if err := tlsConn.Handshake(); err != nil {
		conn.Close()
		return nil, err
	}
	return tlsConn, nil
}

func (s *Sender) smtpDialer() (proxy.Dialer, error) {
	baseDialer := &net.Dialer{Timeout: 15 * time.Second}
	if s.cfg.Socks5 == nil || !s.cfg.Socks5.Enable {
		return baseDialer, nil
	}
	host := strings.TrimSpace(s.cfg.Socks5.Host)
	if host == "" {
		return nil, fmt.Errorf("socks5 host is required")
	}
	port := s.cfg.Socks5.Port
	if port == 0 {
		port = 1080
	}
	var auth *proxy.Auth
	user := strings.TrimSpace(s.cfg.Socks5.User)
	if user != "" || s.cfg.Socks5.Pass != "" {
		auth = &proxy.Auth{User: user, Password: s.cfg.Socks5.Pass}
	}
	return proxy.SOCKS5("tcp", fmt.Sprintf("%s:%d", host, port), auth, baseDialer)
}

func normalizeRecipients(to []string) []string {
	recipients := make([]string, 0, len(to))
	for _, item := range to {
		if trimmed := strings.TrimSpace(item); trimmed != "" {
			recipients = append(recipients, trimmed)
		}
	}
	return recipients
}

func (s *Sender) resolveFromHeader() string {
	raw := strings.TrimSpace(s.cfg.From)
	if raw == "" {
		raw = strings.TrimSpace(s.cfg.User)
	}
	if raw == "" {
		return ""
	}
	return formatAddressHeader(raw, s.cfg.Name)
}

func formatAddressHeader(raw, name string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}

	addr, err := stdmail.ParseAddress(raw)
	if err == nil && addr.Address != "" {
		if strings.TrimSpace(addr.Name) != "" || strings.TrimSpace(name) == "" {
			return addr.String()
		}
		return (&stdmail.Address{Name: strings.TrimSpace(name), Address: addr.Address}).String()
	}

	if strings.TrimSpace(name) == "" || strings.ContainsAny(raw, "<>") {
		return raw
	}

	return (&stdmail.Address{Name: strings.TrimSpace(name), Address: raw}).String()
}

func envelopeAddress(raw string) string {
	if addr, err := stdmail.ParseAddress(strings.TrimSpace(raw)); err == nil && addr.Address != "" {
		return addr.Address
	}
	return strings.TrimSpace(raw)
}

func (s *Sender) friendlySMTPError(err error, port int) error {
	if err == nil {
		return nil
	}
	raw := err.Error()
	lower := strings.ToLower(raw)
	host := strings.TrimSpace(s.cfg.Host)
	proxyHint := ""
	if s.cfg.Socks5 != nil && s.cfg.Socks5.Enable {
		proxyHint = fmt.Sprintf("，以及代理 %s:%d 是好的吗？", strings.TrimSpace(s.cfg.Socks5.Host), defaultProxyPort(s.cfg.Socks5.Port))
	}

	switch {
	case strings.Contains(lower, "first record does not look like a tls handshake"):
		return fmt.Errorf("TLS 握手失败：端口和加密模式配错了？（当前端口 %d，secure=%t；通常 465=true，587=false）", port, s.cfg.Secure)
	case strings.Contains(lower, "does not support auth"):
		return fmt.Errorf("SMTP 服务器不支持 AUTH 登录，看看服务器配置，或当前端口/加密模式配错了？")
	case strings.Contains(lower, "535") || strings.Contains(lower, "authentication failed"):
		return fmt.Errorf("SMTP 认证失败：用户名/密码/授权码肯定有一个不对啦（原始错误：%s）", raw)
	case strings.Contains(lower, "connection refused"):
		return fmt.Errorf("无法连接 SMTP 服务器 %s:%d，网坏了？%s", host, port, proxyHint)
	case strings.Contains(lower, "i/o timeout") || strings.Contains(lower, "context deadline exceeded"):
		return fmt.Errorf("连接 SMTP 服务器 %s:%d 超时，网坏了？%s", host, port, proxyHint)
	default:
		return err
	}
}

func defaultProxyPort(port int) int {
	if port == 0 {
		return 1080
	}
	return port
}

// sendResend sends via the Resend HTTP API.
func (s *Sender) sendResend(msg Message) error {
	from := s.resolveFromHeader()

	payloadBody := map[string]interface{}{
		"from":    from,
		"to":      msg.To,
		"subject": msg.Subject,
	}
	if strings.TrimSpace(msg.HTML) != "" {
		payloadBody["html"] = msg.HTML
	}
	if strings.TrimSpace(msg.Text) != "" {
		payloadBody["text"] = msg.Text
	}
	if len(msg.Headers) > 0 {
		payloadBody["headers"] = msg.Headers
	}
	payload, _ := json.Marshal(payloadBody)

	req, err := http.NewRequest("POST", "https://api.resend.com/emails", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+s.cfg.ResendKey)
	req.Header.Set("Content-Type", "application/json")

	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		var errResp struct {
			Message string `json:"message"`
		}
		json.NewDecoder(resp.Body).Decode(&errResp)
		return fmt.Errorf("resend error %d: %s", resp.StatusCode, errResp.Message)
	}
	return nil
}

const commentNotifyTpl = `<!DOCTYPE html>
<html lang="zh-CN">
<head>
  <meta http-equiv="Content-Type" content="text/html; charset=UTF-8" />
</head>
<body style="background-color:#fff;margin:0 auto;font-family:ui-sans-serif,system-ui,-apple-system,BlinkMacSystemFont,Segoe UI,Roboto,Helvetica Neue,Arial,Noto Sans,sans-serif;padding:.5rem">
  <table align="center" width="100%" role="presentation" cellspacing="0" cellpadding="0" border="0" style="max-width:100%;border-width:1px;border-style:solid;border-radius:.25rem;box-shadow:0 4px 6px -1px rgb(0 0 0 / .1),0 2px 4px -2px rgb(0 0 0 / .1);margin:40px auto;padding:20px;width:550px;border-color:rgb(14,165,233);position:relative;overflow:hidden">
    <tbody>
      <tr><td>
        <table align="center" width="100%" role="presentation" border="0" cellpadding="0" cellspacing="0" style="text-align:center;margin-top:24px">
          <tbody><tr><td>
            <img src="{{.OwnerAvatar}}" style="display:block;outline:none;border:none;text-decoration:none;margin:0 auto;border-radius:.75rem;height:3rem;width:3rem" />
          </td></tr></tbody>
        </table>
        <h1 style="color:#000;font-size:18px;font-weight:400;text-align:center;margin:30px 0">『<strong>{{.Title}}</strong>』 的评论收到了回复</h1>
        <p style="font-size:14px;line-height:24px;margin:16px 0;color:#000"><strong>{{.Author}}</strong> 的回复：</p>
        <table align="center" width="100%" role="presentation" border="0" cellpadding="0" cellspacing="0" style="background-color:rgb(243,244,246);border-radius:.75rem;padding:0 1rem">
          <tbody><tr><td><p style="font-size:12px;line-height:24px;margin:16px 0;color:rgb(51,51,51)">{{.Content}}</p></td></tr></tbody>
        </table>
        {{if .ReplyContent}}
        <p style="font-size:14px;line-height:24px;margin:16px 0;color:#000">原评论：</p>
        <table align="center" width="100%" role="presentation" border="0" cellpadding="0" cellspacing="0" style="background-color:rgb(243,244,246);border-radius:.75rem;padding:0 1rem">
          <tbody><tr><td><p style="font-size:12px;line-height:24px;margin:16px 0;color:rgb(51,51,51)">{{.ReplyContent}}</p></td></tr></tbody>
        </table>
        {{end}}
        <p style="font-size:14px;line-height:24px;margin:16px 0;color:#000">其他信息：</p>
        <table align="center" width="100%" role="presentation" border="0" cellpadding="0" cellspacing="0" style="background-color:rgb(243,244,246);border-radius:.75rem;padding:0 1rem">
          <tbody><tr><td><p style="font-size:12px;line-height:24px;margin:16px 0;color:rgb(51,51,51)">IP: {{.IP}}<br />Mail: {{.Mail}}<br />Agent: {{.Agent}}<br />HomePage: {{.URL}}</p></td></tr></tbody>
        </table>
        <table align="center" width="100%" role="presentation" border="0" cellpadding="0" cellspacing="0" style="text-align:center;margin:32px 0">
          <tbody><tr><td>
            <a href="{{.ArticleURL}}" target="_blank" style="line-height:100%;text-decoration:none;display:inline-block;max-width:100%;padding:12px 20px;background-color:rgb(14,165,233);border-radius:.25rem;color:#fff;font-size:12px;font-weight:600;text-align:center">查看完整内容</a>
          </td></tr></tbody>
        </table>
        <hr style="width:100%;border:none;border-top:1px solid #eaeaea;margin:26px 0" />
        <p style="font-size:12px;line-height:24px;margin:16px 0;color:rgb(107,114,128)">萤火虫消失之后，那光的轨迹仍久久地印在我的脑际。那微弱浅淡的光点，仿佛迷失方向的魂灵，在漆黑厚重的夜幕中彷徨。——《挪威的森林》村上春树</p>
        <p style="font-size:10px;line-height:24px;margin:16px 0;text-align:center;color:rgb(156,163,175)">本邮件为系统自动发送，请勿直接回复~<br />©{{year}} Copyright {{.Master}}</p>
      </td></tr>
    </tbody>
  </table>
</body>
</html>`

const subscribeVerifyTpl = `<!DOCTYPE html>
<html>
<body style="font-family:sans-serif;background:#f5f5f5;padding:20px">
<div style="max-width:600px;margin:0 auto;background:#fff;border-radius:8px;padding:24px">
  <h2 style="color:#333">订阅验证</h2>
  <p>感谢您订阅！请点击下方按钮完成邮箱验证：</p>
  <p style="margin-top:24px">
    <a href="{{.VerifyURL}}" style="background:#4f46e5;color:#fff;padding:8px 16px;text-decoration:none;border-radius:4px">验证邮箱</a>
  </p>
  <p style="color:#999;font-size:12px">如果不是您本人操作，请忽略此邮件。</p>
</div>
</body>
</html>`

const replyNotifyTpl = `<!DOCTYPE html>
<html lang="zh-CN">
<head>
  <meta http-equiv="Content-Type" content="text/html; charset=UTF-8" />
</head>
<body style="background-color:#fff;margin:0 auto;font-family:ui-sans-serif,system-ui,-apple-system,BlinkMacSystemFont,Segoe UI,Roboto,Helvetica Neue,Arial,Noto Sans,sans-serif;padding:.5rem">
  <table align="center" width="100%" role="presentation" cellspacing="0" cellpadding="0" border="0" style="max-width:100%;border-width:1px;border-style:solid;border-radius:.25rem;box-shadow:0 4px 6px -1px rgb(0 0 0 / .1),0 2px 4px -2px rgb(0 0 0 / .1);margin:40px auto;padding:20px;width:550px;border-color:rgb(14,165,233);position:relative;overflow:hidden">
    <tbody>
      <tr><td>
        <table align="center" width="100%" role="presentation" border="0" cellpadding="0" cellspacing="0" style="text-align:center;margin-top:24px">
          <tbody><tr><td>
            <img src="{{.OwnerAvatar}}" style="display:block;outline:none;border:none;text-decoration:none;margin:0 auto;border-radius:.75rem;height:3rem;width:3rem" />
          </td></tr></tbody>
        </table>
        <h1 style="color:#000;font-size:18px;font-weight:400;text-align:center;margin:30px 0">您在 『<strong>{{.Title}}</strong>』 的评论有了新的回复呐~</h1>
        <p style="font-size:14px;line-height:24px;margin:16px 0;color:#000"><strong>{{.Master}}</strong> 给您的回复：</p>
        <table align="center" width="100%" role="presentation" border="0" cellpadding="0" cellspacing="0" style="background-color:rgb(243,244,246);border-radius:.75rem;padding:0 1rem">
          <tbody><tr><td><p style="font-size:12px;line-height:24px;margin:16px 0;color:rgb(51,51,51)">{{.ReplyContent}}</p></td></tr></tbody>
        </table>
        {{if .OriginalContent}}
        <p style="font-size:14px;line-height:24px;margin:16px 0;color:#000">你之前的回复是：</p>
        <table align="center" width="100%" role="presentation" border="0" cellpadding="0" cellspacing="0" style="background-color:rgb(243,244,246);border-radius:.75rem;padding:0 1rem">
          <tbody><tr><td><p style="font-size:12px;line-height:24px;margin:16px 0;color:rgb(51,51,51)">{{.OriginalContent}}</p></td></tr></tbody>
        </table>
        {{end}}
        <table align="center" width="100%" role="presentation" border="0" cellpadding="0" cellspacing="0" style="text-align:center;margin:32px 0">
          <tbody><tr><td>
            <a href="{{.ArticleURL}}" target="_blank" style="line-height:100%;text-decoration:none;display:inline-block;max-width:100%;padding:12px 20px;background-color:rgb(14,165,233);border-radius:.25rem;color:#fff;font-size:12px;font-weight:600;text-align:center">查看完整内容</a>
          </td></tr></tbody>
        </table>
        <hr style="width:100%;border:none;border-top:1px solid #eaeaea;margin:26px 0" />
        <p style="font-size:12px;line-height:24px;margin:16px 0;color:rgb(107,114,128)">萤火虫消失之后，那光的轨迹仍久久地印在我的脑际。那微弱浅淡的光点，仿佛迷失方向的魂灵，在漆黑厚重的夜幕中彷徨。——《挪威的森林》村上春树</p>
        <p style="font-size:10px;line-height:24px;margin:16px 0;text-align:center;color:rgb(156,163,175)">本邮件为系统自动发送，请勿直接回复~<br />©{{year}} Copyright {{.Master}}</p>
      </td></tr>
    </tbody>
  </table>
</body>
</html>`

const newsletterTpl = `<!DOCTYPE html>
<html lang="zh-CN">
<head>
  <meta http-equiv="Content-Type" content="text/html; charset=UTF-8" />
</head>
<body style="background-color:#fff;margin:0 auto;font-family:ui-sans-serif,system-ui,-apple-system,BlinkMacSystemFont,Segoe UI,Roboto,Helvetica Neue,Arial,Noto Sans,sans-serif;padding:.5rem">
  <table align="center" width="100%" role="presentation" cellspacing="0" cellpadding="0" border="0" style="max-width:100%;border-radius:.375rem;box-shadow:0 4px 6px -1px rgb(0 0 0 / .1),0 2px 4px -2px rgb(0 0 0 / .1);margin:40px auto;padding:20px;width:550px;position:relative;overflow:hidden;border:1px solid rgb(251,113,133)">
    <tbody>
      <tr><td>
        <table align="center" width="100%" role="presentation" border="0" cellpadding="0" cellspacing="0" style="text-align:center;margin-top:24px">
          <tbody><tr><td>
            <img src="{{.OwnerAvatar}}" style="display:block;outline:none;border:none;text-decoration:none;margin:0 auto;border-radius:.75rem;height:3rem;width:3rem" />
          </td></tr></tbody>
        </table>
        <p style="font-size:14px;line-height:24px;margin:16px 0">你关注的 @{{.OwnerName}} 刚刚发布了：</p>
        <h1 style="font-size:20px;text-align:center">{{.Title}}</h1>
        <p style="font-size:14px;line-height:24px;margin:16px 0">{{.Text}}</p>
        <table align="center" width="100%" role="presentation" border="0" cellpadding="0" cellspacing="0" style="text-align:center;margin-top:32px;margin-bottom:32px;position:relative">
          <tbody><tr><td>
            <a href="{{.DetailURL}}" target="_blank" style="line-height:100%;text-decoration:none;display:inline-block;max-width:100%;padding:12px 20px;background-color:rgb(251,113,133);border-radius:.25rem;color:#fff;font-size:12px;font-weight:600;text-align:center">查看完整内容</a>
            {{if .UnsubscribeURL}}
            <a href="{{.UnsubscribeURL}}" target="_blank" style="color:rgb(156,163,175);text-decoration:none;position:absolute;right:0;font-size:12px;top:.75rem">退订</a>
            {{end}}
          </td></tr></tbody>
        </table>
        <hr style="width:100%;border:none;border-top:1px solid #eaeaea" />
        <p style="font-size:10px;line-height:24px;margin:16px 0;text-align:center;color:rgb(156,163,175)">本邮件为系统自动发送，请勿直接回复~<br />©{{year}} Copyright {{.OwnerName}}</p>
      </td></tr>
    </tbody>
  </table>
</body>
</html>`

// CommentNotifyData is the data for comment notification emails.
type CommentNotifyData struct {
	Title        string
	Content      string
	Author       string
	Mail         string
	ArticleURL   string
	ReplyContent string
	Master       string
	IP           string
	Agent        string
	URL          string
	OwnerAvatar  string
	SiteName     string

	// Only used by custom templates.
	Avatar      string
	Location    string
	IsWhispers  bool
	Created     time.Time
	RefID       string
	RefText     string
	RefCreated  time.Time
	RefModified *time.Time
	OwnerMail   string
	OwnerURL    string
}

// SubscribeVerifyData is the data for subscription verification emails.
type SubscribeVerifyData struct {
	VerifyURL string
}

// ReplyNotifyData is the data for reply notification emails.
type ReplyNotifyData struct {
	Title           string
	OriginalContent string
	ReplyContent    string
	ArticleURL      string
	Master          string
	OwnerAvatar     string
	SiteName        string

	// Only used by custom templates.
	Mail      string
	IP        string
	Created   time.Time
	OwnerMail string
	OwnerURL  string
}

// NewsletterData is the data for newsletter emails.
type NewsletterData struct {
	OwnerName      string
	OwnerAvatar    string
	Title          string
	Text           string
	DetailURL      string
	UnsubscribeURL string
	SiteName       string

	// Only used by custom templates.
	RefID             string
	Created           time.Time
	SubscriberEmail   string
	SubscriberBitmask int
}

func renderTemplate(tpl string, data interface{}) (string, error) {
	t, err := template.New("").Funcs(template.FuncMap{
		"year": func() int {
			return time.Now().Year()
		},
	}).Parse(tpl)
	if err != nil {
		return "", err
	}
	var buf bytes.Buffer
	if err := t.Execute(&buf, data); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// SendCommentNotify sends a new-comment notification to the admin.
func (s *Sender) SendCommentNotify(to string, data CommentNotifyData) error {
	if strings.TrimSpace(data.Master) == "" {
		data.Master = "Mix Space"
	}
	if strings.TrimSpace(data.OwnerAvatar) == "" {
		data.OwnerAvatar = "https://cdn.jsdelivr.net/gh/mx-space/.github@main/uwu.png"
	}
	if strings.TrimSpace(data.IP) == "" {
		data.IP = "-"
	}
	if strings.TrimSpace(data.Agent) == "" {
		data.Agent = "-"
	}
	if strings.TrimSpace(data.URL) == "" {
		data.URL = "-"
	}
	siteName := strings.TrimSpace(data.SiteName)
	if siteName == "" {
		siteName = "Mix Space"
	}
	html, ok := s.renderCustom(TemplateOwner, ownerTemplateProps(data))
	if !ok {
		var err error
		if html, err = renderTemplate(commentNotifyTpl, data); err != nil {
			return err
		}
	}
	return s.Send(Message{
		To:      []string{to},
		Subject: fmt.Sprintf("[%s] 有新回复了耶~", siteName),
		HTML:    html,
	})
}

// SendSubscribeVerify sends a verification email to a new subscriber.
func (s *Sender) SendSubscribeVerify(to string, data SubscribeVerifyData) error {
	html, err := renderTemplate(subscribeVerifyTpl, data)
	if err != nil {
		return err
	}
	return s.Send(Message{
		To:      []string{to},
		Subject: "请验证您的订阅邮箱",
		HTML:    html,
	})
}

// SendReplyNotify sends a reply notification to the original commenter.
func (s *Sender) SendReplyNotify(to string, data ReplyNotifyData) error {
	if strings.TrimSpace(data.Master) == "" {
		data.Master = "Mix Space"
	}
	if strings.TrimSpace(data.OwnerAvatar) == "" {
		data.OwnerAvatar = "https://cdn.jsdelivr.net/gh/mx-space/.github@main/uwu.png"
	}
	siteName := strings.TrimSpace(data.SiteName)
	if siteName == "" {
		siteName = "Mix Space"
	}
	html, ok := s.renderCustom(TemplateGuest, guestTemplateProps(data))
	if !ok {
		var err error
		if html, err = renderTemplate(replyNotifyTpl, data); err != nil {
			return err
		}
	}
	return s.Send(Message{
		To:      []string{to},
		Subject: fmt.Sprintf("[%s] 主人给你了新的回复呐", siteName),
		HTML:    html,
	})
}

// SendNewsletter sends a newsletter email for newly published content.
func (s *Sender) SendNewsletter(to string, data NewsletterData) error {
	if strings.TrimSpace(data.OwnerName) == "" {
		data.OwnerName = "Mix Space"
	}
	if strings.TrimSpace(data.OwnerAvatar) == "" {
		data.OwnerAvatar = "https://cdn.jsdelivr.net/gh/mx-space/.github@main/uwu.png"
	}
	siteName := strings.TrimSpace(data.SiteName)
	if siteName == "" {
		siteName = "Mix Space"
	}
	html, ok := s.renderCustom(TemplateNewsletter, newsletterTemplateProps(data))
	if !ok {
		var err error
		if html, err = renderTemplate(newsletterTpl, data); err != nil {
			return err
		}
	}
	var headers map[string]string
	if strings.TrimSpace(data.UnsubscribeURL) != "" {
		headers = map[string]string{
			"List-Unsubscribe": fmt.Sprintf("<%s>", data.UnsubscribeURL),
		}
	}
	return s.Send(Message{
		To:      []string{to},
		Subject: fmt.Sprintf("[%s] 发布了新内容~", siteName),
		HTML:    html,
		Headers: headers,
	})
}
