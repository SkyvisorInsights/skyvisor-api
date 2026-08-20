package push

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/SkyvisorInsights/skyvisor-api/internal/domain"
)

var ErrNotConfigured = errors.New("apns is not configured")

// Config is token-based APNs authentication (.p8 key).
type Config struct {
	// KeyPEM is the contents of the AuthKey_XXX.p8 file (PEM text).
	KeyPEM string
	// KeyPath loads KeyPEM from disk when KeyPEM is empty.
	KeyPath string
	KeyID   string // 10-char Key ID from Apple Developer
	TeamID  string // 10-char Team ID
	// Topic is usually the iOS app bundle identifier.
	Topic string
	// Production selects api.push.apple.com vs api.sandbox.push.apple.com.
	Production bool
	HTTPClient *http.Client
}

// Pusher delivers flight alerts to registered devices.
type Pusher interface {
	SendAlert(ctx context.Context, device domain.PushDevice, title, body string, data map[string]string) error
	Configured() bool
}

// APNS implements token-authenticated HTTP/2 push to Apple.
type APNS struct {
	cfg    Config
	key    *ecdsa.PrivateKey
	http   *http.Client
	mu     sync.Mutex
	jwt    string
	jwtExp time.Time
	host   string
}

func NewAPNS(cfg Config) (*APNS, error) {
	if cfg.KeyID == "" || cfg.TeamID == "" || cfg.Topic == "" {
		return nil, ErrNotConfigured
	}
	pemBytes := []byte(strings.TrimSpace(cfg.KeyPEM))
	if len(pemBytes) == 0 && cfg.KeyPath != "" {
		raw, err := os.ReadFile(cfg.KeyPath)
		if err != nil {
			return nil, fmt.Errorf("read apns key: %w", err)
		}
		pemBytes = raw
	}
	if len(pemBytes) == 0 {
		return nil, ErrNotConfigured
	}
	key, err := parsePKCS8ECPrivateKey(pemBytes)
	if err != nil {
		return nil, fmt.Errorf("parse apns key: %w", err)
	}
	host := "https://api.sandbox.push.apple.com"
	if cfg.Production {
		host = "https://api.push.apple.com"
	}
	client := cfg.HTTPClient
	if client == nil {
		// Go's default transport supports HTTP/2 when available.
		client = &http.Client{Timeout: 12 * time.Second}
	}
	return &APNS{cfg: cfg, key: key, http: client, host: host}, nil
}

func (a *APNS) Configured() bool {
	return a != nil && a.key != nil && a.cfg.Topic != ""
}

func (a *APNS) SendAlert(ctx context.Context, device domain.PushDevice, title, body string, data map[string]string) error {
	if !a.Configured() {
		return ErrNotConfigured
	}
	if !strings.EqualFold(device.Platform, "ios") {
		return nil
	}
	token := strings.TrimSpace(device.Token)
	if token == "" {
		return errors.New("empty device token")
	}
	// Device tokens are hex; strip spaces/angle brackets clients sometimes send.
	token = strings.ReplaceAll(token, " ", "")
	token = strings.Trim(token, "<>")

	bearer, err := a.bearer(time.Now())
	if err != nil {
		return err
	}

	payload := map[string]any{
		"aps": map[string]any{
			"alert": map[string]string{
				"title": title,
				"body":  body,
			},
			"sound": "default",
		},
	}
	for k, v := range data {
		if k == "aps" {
			continue
		}
		payload[k] = v
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	url := a.host + "/3/device/" + token
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("authorization", "bearer "+bearer)
	req.Header.Set("apns-topic", a.cfg.Topic)
	req.Header.Set("apns-push-type", "alert")
	req.Header.Set("apns-priority", "10")
	req.Header.Set("content-type", "application/json")

	resp, err := a.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode >= 300 {
		return fmt.Errorf("apns status %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	return nil
}

func (a *APNS) bearer(now time.Time) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.jwt != "" && now.Before(a.jwtExp.Add(-30*time.Second)) {
		return a.jwt, nil
	}
	// APNs JWTs may live up to 1 hour.
	exp := now.Add(50 * time.Minute)
	token, err := signES256JWT(a.key, a.cfg.KeyID, a.cfg.TeamID, now)
	if err != nil {
		return "", err
	}
	a.jwt = token
	a.jwtExp = exp
	return token, nil
}

func signES256JWT(key *ecdsa.PrivateKey, keyID, teamID string, now time.Time) (string, error) {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"ES256","kid":"` + keyID + `"}`))
	claimsJSON, err := json.Marshal(map[string]any{
		"iss": teamID,
		"iat": now.Unix(),
	})
	if err != nil {
		return "", err
	}
	claims := base64.RawURLEncoding.EncodeToString(claimsJSON)
	signingInput := header + "." + claims
	hash := sha256.Sum256([]byte(signingInput))
	r, s, err := ecdsa.Sign(rand.Reader, key, hash[:])
	if err != nil {
		return "", err
	}
	// JOSE ES256 signature is r||s, each 32 bytes for P-256.
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

func parsePKCS8ECPrivateKey(pemBytes []byte) (*ecdsa.PrivateKey, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, errors.New("no PEM block in APNs key")
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		// Some Apple keys are PKCS#1 EC PRIVATE KEY.
		if ecKey, ecErr := x509.ParseECPrivateKey(block.Bytes); ecErr == nil {
			return ecKey, nil
		}
		return nil, err
	}
	ecKey, ok := key.(*ecdsa.PrivateKey)
	if !ok {
		return nil, errors.New("apns key is not an EC private key")
	}
	if ecKey.Curve != elliptic.P256() {
		return nil, errors.New("apns key must use P-256")
	}
	// Ensure D is set (paranoia for incomplete keys).
	if ecKey.D == nil || ecKey.D.Cmp(big.NewInt(0)) == 0 {
		return nil, errors.New("invalid apns private key scalar")
	}
	return ecKey, nil
}

// LogPusher logs push attempts (local/dev default when APNs is not configured).
type LogPusher struct{}

func (LogPusher) Configured() bool { return true }

func (LogPusher) SendAlert(_ context.Context, device domain.PushDevice, title, body string, data map[string]string) error {
	slog.Info("push alert", "platform", device.Platform, "token_suffix", suffix(device.Token, 8), "title", title, "body", body, "data", data)
	return nil
}

// MultiPusher fans out to platform-specific pushers.
type MultiPusher struct {
	APNS Pusher
	// Future: FCM for android.
	Fallback Pusher
}

func (m MultiPusher) Configured() bool {
	return (m.APNS != nil && m.APNS.Configured()) || (m.Fallback != nil && m.Fallback.Configured())
}

func (m MultiPusher) SendAlert(ctx context.Context, device domain.PushDevice, title, body string, data map[string]string) error {
	switch strings.ToLower(device.Platform) {
	case "ios":
		if m.APNS != nil && m.APNS.Configured() {
			return m.APNS.SendAlert(ctx, device, title, body, data)
		}
	}
	if m.Fallback != nil {
		return m.Fallback.SendAlert(ctx, device, title, body, data)
	}
	return nil
}

func suffix(value string, n int) string {
	if len(value) <= n {
		return value
	}
	return value[len(value)-n:]
}

// FormatPushAlert builds a short mobile notification from a stream event.
func FormatPushAlert(event domain.StreamEvent) (title, body string, data map[string]string) {
	title = "SkyVisor"
	if event.Flight != nil && event.Flight.Number != "" {
		title = event.Flight.Number
	}
	body = event.Message
	if body == "" {
		body = "Your flight was updated"
	}
	data = map[string]string{
		"type":     event.Type,
		"watch_id": event.WatchID,
	}
	if event.Flight != nil {
		data["flight_number"] = event.Flight.Number
		data["status"] = event.Flight.Status
	}
	return title, body, data
}
