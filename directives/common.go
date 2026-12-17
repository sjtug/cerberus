package directives

import (
	"context"
	"crypto/ed25519"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/a-h/templ"
	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/invopop/ctxi18n"
	"github.com/invopop/ctxi18n/i18n"
	"github.com/sjtug/cerberus/core"
	"github.com/sjtug/cerberus/internal/ipblock"
	"github.com/sjtug/cerberus/web"
	"github.com/zeebo/blake3"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

const (
	IV1 = "/L4y6KgWa8vHEujU3O6JyI8osQxwh1nE0Eoay4nD3vw/y36eSFT0s/GTGfrngN6+"
	IV2 = "KHo5hHR3ZfisR7xeG1gJwO3LSc1cYyDUQ5+StoAjV8jLhp01NBNi4joHYTWXDqF0"
)

func clearCookie(w http.ResponseWriter, cookieName string) {
	http.SetCookie(w, &http.Cookie{ // #nosec G124 -- Secure is intentionally omitted because HTTP deployments are supported.
		Name:     cookieName,
		Value:    "",
		Expires:  time.Now().Add(-time.Hour),
		MaxAge:   -1,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
}

func validateCookie(cookie *http.Cookie) error {
	if err := cookie.Valid(); err != nil {
		return err
	}

	if time.Now().After(cookie.Expires) && !cookie.Expires.IsZero() {
		return errors.New("cookie expired")
	}

	return nil
}

func validateToken(token *jwt.Token) error {
	if token == nil {
		return fmt.Errorf("token is nil")
	}

	if !token.Valid {
		return fmt.Errorf("token is not valid")
	}

	claims := token.Claims.(jwt.MapClaims)

	exp, ok := claims["exp"].(float64)
	if !ok {
		return fmt.Errorf("token does not contain exp claim")
	}

	if exp := time.Unix(int64(exp), 0); exp.Before(time.Now()) {
		return fmt.Errorf("token expired at %s", exp)
	}

	return nil
}

func blake3sum(text string) (string, error) {
	hash := blake3.New()
	_, err := hash.WriteString(text)
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// blake3Prf calculates the PRF output for a given challenge prefix and nonce.
//
// The expected prefix is 64 bytes of hex-encoded blake3 hash.
// The nonce is a 64-bit integer (word ordering is swapped to accomodate JS number mantissa limits).
func blake3Prf(prefix string, nonce uint64) (string, error) {
	hash := blake3.New()
	_, err := hash.WriteString(prefix)
	if err != nil {
		return "", err
	}
	var nonceBytes [8]byte
	swappedNonce := (nonce << 32) | (nonce >> 32)
	binary.LittleEndian.PutUint64(nonceBytes[:], swappedNonce)
	_, err = hash.Write(nonceBytes[:])
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func challengeFor(r *http.Request, c *core.Instance, difficulty int) (string, error) {
	fp := c.GetFingerprint()

	payload := fmt.Sprintf("Accept-Language=%s,X-Real-IP=%s,User-Agent=%s,Fingerprint=%s,Difficulty=%d,IV=%s",
		r.Header.Get("Accept-Language"),
		getClientIP(r),
		r.Header.Get("User-Agent"),
		fp,
		difficulty,
		IV1,
	)

	return blake3sum(payload)
}

func calcSignature(challenge string, difficulty int, nonce uint32, ts int64, c *core.Instance) string {
	if difficulty == c.Difficulty {
		payload := fmt.Sprintf("Challenge=%s,Nonce=%d,TS=%d,IV=%s", challenge, nonce, ts, IV2)
		signature := ed25519.Sign(c.GetPrivateKey(), []byte(payload))
		return hex.EncodeToString(signature)
	}
	payload := fmt.Sprintf("Challenge=%s,Difficulty=%d,Nonce=%d,TS=%d,IV=%s", challenge, difficulty, nonce, ts, IV2)
	signature := ed25519.Sign(c.GetPrivateKey(), []byte(payload))
	// Prefix with non-hex 's' so legacy plain-hex Ed25519 signatures ([0-9a-f]+)
	// can never collide with stepped difficulty signatures.
	return fmt.Sprintf("s%d.%s", difficulty, hex.EncodeToString(signature))
}

func parseSignatureDifficulty(sig string, defaultDifficulty, maxDifficulty int) (int, error) {
	if !strings.HasPrefix(sig, "s") {
		return defaultDifficulty, nil
	}
	dot := strings.IndexByte(sig, '.')
	if dot <= 1 || dot == len(sig)-1 {
		return 0, errors.New("malformed stepped difficulty signature")
	}
	d, err := strconv.Atoi(sig[1:dot])
	if err != nil || d < 1 {
		return 0, errors.New("invalid stepped difficulty in signature")
	}
	if maxDifficulty > 0 && d > maxDifficulty {
		return 0, errors.New("stepped difficulty exceeds max_difficulty")
	}
	return d, nil
}

func parseDifficultyVar(r *http.Request, varName string) int {
	if r == nil || varName == "" {
		return 0
	}
	raw := caddyhttp.GetVar(r.Context(), varName)
	if raw == nil {
		return 0
	}
	switch v := raw.(type) {
	case int:
		return v
	case int32:
		return int(v)
	case int64:
		if v > math.MaxInt {
			return math.MaxInt
		}
		if v < 0 {
			return 0
		}
		return int(v)
	case uint:
		if uint64(v) > math.MaxInt {
			return math.MaxInt
		}
		return int(v) // #nosec G115 -- range checked above
	case uint64:
		if v > math.MaxInt {
			return math.MaxInt
		}
		return int(v) // #nosec G115 -- range checked above
	case float64:
		if v >= float64(math.MaxInt) {
			return math.MaxInt
		}
		if v < 0 {
			return 0
		}
		return int(v)
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			return 0
		}
		return n
	default:
		return 0
	}
}

func resolveDifficulty(r *http.Request, m *Middleware, c *core.Instance) int {
	d := c.Difficulty
	if m != nil {
		if m.Difficulty > 0 {
			d = m.Difficulty
		}
		if vd := parseDifficultyVar(r, m.DifficultyVar); vd > d {
			d = vd
		}
	}
	if c.MaxDifficulty > 0 && d > c.MaxDifficulty {
		d = c.MaxDifficulty
	}
	if d < 1 {
		d = 1
	}
	return d
}

func claimDifficulty(claims jwt.MapClaims, fallback int) int {
	raw, ok := claims["difficulty"]
	if !ok || raw == nil {
		return fallback
	}
	switch v := raw.(type) {
	case float64:
		if int(v) >= 1 {
			return int(v)
		}
	case int:
		if v >= 1 {
			return v
		}
	case int64:
		if int(v) >= 1 {
			return int(v)
		}
	}
	return fallback
}

func getClientIP(r *http.Request) string {
	if r == nil {
		return ""
	}
	address, ok := caddyhttp.GetVar(r.Context(), caddyhttp.ClientIPVarKey).(string)
	if !ok || address == "" {
		address = r.RemoteAddr
	}
	clientIP, _, err := net.SplitHostPort(address)
	if err != nil {
		clientIP = address // no port
	}

	return clientIP
}

func getRequestID(r *http.Request) string {
	if r == nil {
		return ""
	}
	id, _ := caddyhttp.GetVar(r.Context(), core.VarReqID).(string)
	return id
}

func requestLogFields(r *http.Request, cfg *core.Config, extra ...zap.Field) []zap.Field {
	fields := make([]zap.Field, 0, 7+len(extra))
	if r != nil {
		if reqID := getRequestID(r); reqID != "" {
			fields = append(fields, zap.String("request_id", reqID))
		}
		if clientIP := getClientIP(r); clientIP != "" {
			fields = append(fields, zap.String("client_ip", clientIP))
		}
		if cfg != nil {
			if ipBlock, ok := caddyhttp.GetVar(r.Context(), core.VarIPBlock).(ipblock.IPBlock); ok {
				fields = append(fields, zap.String("ip", ipBlock.ToIPNet(cfg.PrefixCfg).String()))
			}
		}
		if r.Host != "" {
			fields = append(fields, zap.String("host", r.Host))
		}
		if r.Method != "" {
			fields = append(fields, zap.String("method", r.Method))
		}
		if r.URL != nil {
			if uri := r.URL.RequestURI(); uri != "" {
				fields = append(fields, zap.String("uri", uri))
			}
		}
		if ua := r.UserAgent(); ua != "" {
			fields = append(fields, zap.String("user_agent", ua))
		}
	}
	fields = append(fields, extra...)
	return fields
}

func logDebug(logger *zap.Logger, r *http.Request, cfg *core.Config, msg string, extra ...zap.Field) {
	if logger == nil || !logger.Core().Enabled(zapcore.DebugLevel) {
		return
	}
	logger.Debug(msg, requestLogFields(r, cfg, extra...)...)
}

func recordFailureMetadata(r *http.Request, reason string) {
	if r == nil {
		return
	}
	reqID := getRequestID(r)
	if reason != "" {
		caddyhttp.SetVar(r.Context(), core.VarReason, reason)
	}
	if extra, ok := r.Context().Value(caddyhttp.ExtraLogFieldsCtxKey).(*caddyhttp.ExtraLogFields); ok && extra != nil {
		if reqID != "" {
			extra.Set(zap.String("cerberus_request_id", reqID))
		}
		if reason != "" {
			extra.Set(zap.String("cerberus_reason", reason))
		}
	}
}

func respondFailure(w http.ResponseWriter, r *http.Request, c *core.Config, msg string, reason string, blocked bool, status int, baseURL string) error {
	recordFailureMetadata(r, reason)

	// Do not cache failure responses.
	w.Header().Set("Cache-Control", "no-cache")

	if blocked {
		if c.Drop {
			// Drop the connection
			panic(http.ErrAbortHandler)
		}
		w.Header().Set(c.HeaderName, "BLOCKED")
		// Close the connection to the client
		r.Close = true
		w.Header().Set("Connection", "close")
		return renderTemplate(w, r, c, baseURL,
			i18n.T(r.Context(), "error.access_restricted"),
			web.Error(
				i18n.T(r.Context(), "error.ip_blocked"),
				i18n.T(r.Context(), "error.wait_before_retry"),
				"",
			),
			templ.WithStatus(status),
		)
	}

	w.Header().Set(c.HeaderName, "FAIL")
	return renderTemplate(w, r, c, baseURL,
		i18n.T(r.Context(), "error.error_occurred"),
		web.Error(
			i18n.T(r.Context(), "error.server_error"),
			i18n.T(r.Context(), "error.browser_config_or_bug"),
			i18n.T(r.Context(), "error.error_details", i18n.M{"error": msg}),
		),
		templ.WithStatus(status),
	)
}

func setupLocale(r *http.Request) (*http.Request, error) {
	locale := r.Header.Get("Accept-Language")
	if locale == "" {
		locale = "en"
	}

	ctx, err := ctxi18n.WithLocale(r.Context(), locale)
	if err != nil {
		return nil, err
	}

	ctx = context.WithValue(ctx, web.LocaleCtxKey, locale)

	return r.WithContext(ctx), nil
}

func setupRequestID(r *http.Request) *http.Request {
	if _, ok := r.Context().Value(caddyhttp.VarsCtxKey).(map[string]any); !ok {
		r = r.WithContext(context.WithValue(r.Context(), caddyhttp.VarsCtxKey, make(map[string]any)))
	}

	if existing := getRequestID(r); existing != "" {
		return r
	}

	var id string
	if repl, ok := r.Context().Value(caddy.ReplacerCtxKey).(*caddy.Replacer); ok && repl != nil {
		if extra, hasExtra := r.Context().Value(caddyhttp.ExtraLogFieldsCtxKey).(*caddyhttp.ExtraLogFields); hasExtra && extra != nil {
			if v, ok := repl.GetString("http.request.uuid"); ok {
				id = v
			}
		}
	}
	if id == "" {
		if rid, ok := caddyhttp.GetVar(r.Context(), "uuid").(fmt.Stringer); ok && rid != nil {
			id = rid.String()
		}
	}
	if id == "" {
		id = uuid.New().String()
	}

	caddyhttp.SetVar(r.Context(), core.VarReqID, id)
	return r
}

func setupManifest(r *http.Request) *http.Request {
	manifest, err := web.LoadManifest()
	if err != nil {
		panic(err)
	}

	return r.WithContext(context.WithValue(r.Context(), web.ManifestCtxKey, manifest))
}

func renderTemplate(w http.ResponseWriter, r *http.Request, c *core.Config, baseURL string, header string, child templ.Component, opts ...func(*templ.ComponentHandler)) error {
	ctx := templ.WithChildren(
		context.WithValue(
			context.WithValue(
				context.WithValue(
					context.WithValue(r.Context(), web.BaseURLCtxKey, baseURL),
					web.VersionCtxKey,
					core.Version,
				),
				web.MailCtxKey,
				c.Mail,
			),
			web.AssetURLCtxKey,
			c.AssetURL,
		),
		child,
	)
	templ.Handler(
		web.Base(c.Title, header),
		opts...,
	).ServeHTTP(w, r.WithContext(ctx))
	return nil
}
