package notify

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/smtp"
	"strings"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
)

// Mailer delivers flight-change alerts to a traveler's inbox.
type Mailer interface {
	SendAlert(context.Context, Alert) error
}

// Alert is one watch-change notification.
type Alert struct {
	To      string
	Subject string
	Body    string
}

// Config holds optional delivery settings. Precedence: Resend when
// ResendAPIKey is set, then SMTP when Host is set, else the log mailer.
type Config struct {
	Host         string
	Port         string
	Username     string
	Password     string
	From         string
	ResendAPIKey string
}

func New(cfg Config) Mailer {
	if strings.TrimSpace(cfg.ResendAPIKey) != "" && strings.TrimSpace(cfg.From) != "" {
		return NewResend(cfg.ResendAPIKey, cfg.From)
	}
	if strings.TrimSpace(cfg.Host) == "" || strings.TrimSpace(cfg.From) == "" {
		return LogMailer{}
	}
	if cfg.Port == "" {
		cfg.Port = "587"
	}
	return SMTPMailer{cfg: cfg}
}

// LogMailer writes alerts to structured logs (local/dev default).
type LogMailer struct{}

func (LogMailer) SendAlert(_ context.Context, alert Alert) error {
	slog.Info("flight alert", "to", alert.To, "subject", alert.Subject, "body", alert.Body)
	return nil
}

// SMTPMailer sends plain-text alerts over SMTP.
type SMTPMailer struct {
	cfg Config
}

func (m SMTPMailer) SendAlert(ctx context.Context, alert Alert) error {
	if alert.To == "" {
		return nil
	}
	addr := net.JoinHostPort(m.cfg.Host, m.cfg.Port)
	msg := strings.Join([]string{
		"From: " + m.cfg.From,
		"To: " + alert.To,
		"Subject: " + alert.Subject,
		"MIME-Version: 1.0",
		"Content-Type: text/plain; charset=UTF-8",
		"",
		alert.Body,
	}, "\r\n")

	done := make(chan error, 1)
	go func() {
		var auth smtp.Auth
		if m.cfg.Username != "" {
			auth = smtp.PlainAuth("", m.cfg.Username, m.cfg.Password, m.cfg.Host)
		}
		done <- smtp.SendMail(addr, auth, m.cfg.From, []string{alert.To}, []byte(msg))
	}()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-done:
		return err
	}
}

// FormatWatchAlert builds subject/body for a watch change event.
func FormatWatchAlert(event domain.StreamEvent) Alert {
	flightNumber := ""
	if event.Flight != nil {
		flightNumber = event.Flight.Number
	}
	subject := "SkyVisor: " + event.Message
	if flightNumber != "" && !strings.Contains(subject, flightNumber) {
		subject = "SkyVisor: " + flightNumber + " — " + event.Message
	}
	var b strings.Builder
	b.WriteString(event.Message)
	b.WriteString("\n\n")
	if event.Flight != nil {
		f := event.Flight
		fmt.Fprintf(&b, "Flight: %s\n", f.Number)
		fmt.Fprintf(&b, "Status: %s\n", f.Status)
		if f.DepartureIATA != "" || f.ArrivalIATA != "" {
			fmt.Fprintf(&b, "Route: %s → %s\n", f.DepartureIATA, f.ArrivalIATA)
		}
		if f.DepartureGate != "" {
			fmt.Fprintf(&b, "Departure gate: %s\n", f.DepartureGate)
		}
		if f.DepartureDelayMinutes != nil {
			fmt.Fprintf(&b, "Departure delay: %d min\n", *f.DepartureDelayMinutes)
		}
		if f.ArrivalGate != "" {
			fmt.Fprintf(&b, "Arrival gate: %s\n", f.ArrivalGate)
		}
		if f.ArrivalBaggage != "" {
			fmt.Fprintf(&b, "Baggage: %s\n", f.ArrivalBaggage)
		}
	}
	if !event.At.IsZero() {
		fmt.Fprintf(&b, "\nDetected at %s UTC\n", event.At.UTC().Format(time.RFC3339))
	}
	b.WriteString("\n— SkyVisor Insight\n")
	return Alert{Subject: subject, Body: b.String()}
}

// MemoryMailer records alerts for tests.
type MemoryMailer struct {
	Alerts []Alert
}

func (m *MemoryMailer) SendAlert(_ context.Context, alert Alert) error {
	m.Alerts = append(m.Alerts, alert)
	return nil
}
