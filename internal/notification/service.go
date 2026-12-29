package notification

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/smtp"
	"net/url"
	"os/exec"
	"strings"
	"text/template"
	"time"

	"github.com/knarayanareddy/DIGITAL-WILL/internal/action"
	"github.com/knarayanareddy/DIGITAL-WILL/internal/will"
)

type Service struct {
	userName   string
	requireTLS bool
}

func New(userName string, requireTLS bool) *Service {
	return &Service{userName: userName, requireTLS: requireTLS}
}

func (s *Service) Execute(typ action.Type, cfg *action.Config, payload *will.Payload, w *will.Will) error {
	switch typ {
	case action.TypeSMTP:
		return s.sendSMTP(cfg, payload, w)
	case action.TypeWebhook:
		return s.sendWebhook(cfg, payload, w)
	case action.TypeScript:
		return s.runScript(cfg, payload, w)
	case action.TypeSignal:
		return fmt.Errorf("signal action type not implemented — see KNOWN_GAPS.md")
	default:
		return fmt.Errorf("unknown action type: %s", typ)
	}
}

func (s *Service) renderTemplate(tpl string, payload *will.Payload, w *will.Will) (string, error) {
	lastCheck := "never"
	if w.LastCheckIn != nil {
		lastCheck = time.Unix(*w.LastCheckIn, 0).Format(time.RFC3339)
	}

	data := map[string]string{
		"user_name":     s.userName,
		"will_name":     w.Name,
		"will_id":       w.ID,
		"triggered_at":  time.Now().Format(time.RFC3339),
		"last_check_in": lastCheck,
		"content":       payload.Content,
	}

	t, err := template.New("msg").Parse(tpl)
	if err != nil {
		return "", err
	}
	var buf bytes.Buffer
	if err := t.Execute(&buf, data); err != nil {
		return "", err
	}
	return buf.String(), nil
}

func sanitizeHeader(v string) string {
	v = strings.ReplaceAll(v, "\r", "")
	v = strings.ReplaceAll(v, "\n", "")
	return strings.TrimSpace(v)
}

func (s *Service) sendSMTP(cfg *action.Config, payload *will.Payload, w *will.Will) error {
	switch cfg.TLS {
	case "", "none", "starttls", "tls":
	default:
		return errors.New("invalid SMTP TLS mode")
	}
	if cfg.TLS == "none" && s.requireTLS {
		return errors.New("TLS required but action configured as none")
	}
	if cfg.Host == "" || cfg.Port < 1 || cfg.Port > 65535 {
		return errors.New("invalid SMTP host or port")
	}
	from := sanitizeHeader(cfg.From)
	to := sanitizeHeader(cfg.To)
	if from == "" || to == "" || strings.ContainsAny(from+to, "\r\n") {
		return errors.New("invalid SMTP from or to address")
	}

	subject, err := s.renderTemplate(cfg.Subject, payload, w)
	if err != nil {
		return err
	}
	subject = sanitizeHeader(subject)
	body, err := s.renderTemplate(cfg.Body, payload, w)
	if err != nil {
		return err
	}

	msg := fmt.Sprintf("From: %s\r\nTo: %s\r\nSubject: %s\r\n\r\n%s", from, to, subject, body)

	addr := fmt.Sprintf("%s:%d", cfg.Host, cfg.Port)

	if cfg.TLS == "tls" {
		tlsConfig := &tls.Config{
			ServerName: cfg.Host,
			MinVersion: tls.VersionTLS12,
		}
		conn, err := tls.Dial("tcp", addr, tlsConfig)
		if err != nil {
			return err
		}
		defer conn.Close()

		client, err := smtp.NewClient(conn, cfg.Host)
		if err != nil {
			return err
		}
		defer client.Close()

		if err := client.Auth(smtp.PlainAuth("", cfg.Username, cfg.Password, cfg.Host)); err != nil {
			return err
		}
		if err := client.Mail(from); err != nil {
			return err
		}
		if err := client.Rcpt(to); err != nil {
			return err
		}
		wc, err := client.Data()
		if err != nil {
			return err
		}
		if _, err := wc.Write([]byte(msg)); err != nil {
			wc.Close()
			return err
		}
		return wc.Close()
	}

	if cfg.TLS == "starttls" {
		client, err := smtp.Dial(addr)
		if err != nil {
			return err
		}
		defer client.Close()

		if ok, _ := client.Extension("STARTTLS"); !ok && s.requireTLS {
			return errors.New("server does not support STARTTLS")
		}
		tlsConfig := &tls.Config{ServerName: cfg.Host, MinVersion: tls.VersionTLS12}
		if err := client.StartTLS(tlsConfig); err != nil {
			return err
		}
		if err := client.Auth(smtp.PlainAuth("", cfg.Username, cfg.Password, cfg.Host)); err != nil {
			return err
		}
		if err := client.Mail(from); err != nil {
			return err
		}
		if err := client.Rcpt(to); err != nil {
			return err
		}
		wc, err := client.Data()
		if err != nil {
			return err
		}
		if _, err := wc.Write([]byte(msg)); err != nil {
			wc.Close()
			return err
		}
		return wc.Close()
	}

	// plain (only if requireTLS == false)
	auth := smtp.PlainAuth("", cfg.Username, cfg.Password, cfg.Host)
	return smtp.SendMail(addr, auth, from, []string{to}, []byte(msg))
}

func (s *Service) sendWebhook(cfg *action.Config, payload *will.Payload, w *will.Will) error {
	body, err := s.renderTemplate(cfg.Body, payload, w)
	if err != nil {
		return err
	}

	u, err := url.Parse(cfg.URL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return errors.New("invalid webhook URL (http/https required)")
	}
	method := strings.ToUpper(strings.TrimSpace(cfg.Method))
	if method == "" {
		method = http.MethodPost
	}
	switch method {
	case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
	default:
		return errors.New("invalid webhook method")
	}

	client := &http.Client{Timeout: 30 * time.Second}
	if cfg.TLSVerify != nil && !*cfg.TLSVerify {
		tr := &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}, //nolint:gosec // explicit opt-in
		}
		client.Transport = tr
	}

	req, err := http.NewRequest(method, cfg.URL, strings.NewReader(body))
	if err != nil {
		return err
	}
	for k, v := range cfg.Headers {
		if strings.EqualFold(k, "Host") || strings.ContainsAny(k, "\r\n") || strings.ContainsAny(v, "\r\n") {
			return errors.New("invalid webhook header")
		}
		req.Header.Set(k, v)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))

	if resp.StatusCode >= 300 {
		return fmt.Errorf("webhook failed with status %d", resp.StatusCode)
	}
	return nil
}

func (s *Service) runScript(cfg *action.Config, payload *will.Payload, w *will.Will) error {
	if strings.TrimSpace(cfg.Command) == "" {
		return errors.New("script command is required")
	}
	timeout := cfg.TimeoutSec
	if timeout == 0 {
		timeout = 30
	}
	if timeout < 1 || timeout > 300 {
		return errors.New("script timeout must be between 1 and 300 seconds")
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeout)*time.Second)
	defer cancel()

	args := make([]string, len(cfg.Args))
	for i, a := range cfg.Args {
		rendered, err := s.renderTemplate(a, payload, w)
		if err != nil {
			return err
		}
		args[i] = rendered
	}

	cmd := exec.CommandContext(ctx, cfg.Command, args...)

	env := make([]string, 0, len(cfg.Env))
	for k, v := range cfg.Env {
		if strings.ContainsAny(k, "=\x00") || strings.ContainsAny(k, "\r\n") {
			return errors.New("invalid script environment variable name")
		}
		rendered, err := s.renderTemplate(v, payload, w)
		if err != nil {
			return err
		}
		env = append(env, fmt.Sprintf("%s=%s", k, rendered))
	}
	cmd.Env = env

	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("script failed: %v (output: %s)", err, string(output[:min(500, len(output))]))
	}
	return nil
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
