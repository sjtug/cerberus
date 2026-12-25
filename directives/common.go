package directives

import (
	"context"
	"crypto/ed25519"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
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
	"github.com/sjtug/cerberus/internal/hashwx"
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

// 1<<noncesPerSeedLog2 nonces share one HashWX function; each seed
// costs the browser a WebAssembly compilation.
const noncesPerSeedLog2 = 16

// powHash evaluates the proof of work for a solution to the challenge data:
// HashWX seeded with blake3(blake3(data) || u64le(solution >> 16)), applied to solution.
func powHash(data string, solution uint64) (uint64, error) {
	salt := blake3.Sum256([]byte(data))
	var input [len(salt) + 8]byte
	copy(input[:], salt[:])
	binary.LittleEndian.PutUint64(input[len(salt):], solution>>noncesPerSeedLog2)
	seed := blake3.Sum256(input[:])
	return hashwx.Hash(&seed, solution)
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

func calcLegacySignature(challenge string, nonce uint32, ts int64, c *core.Instance) string {
	payload := fmt.Sprintf("Challenge=%s,Nonce=%d,TS=%d,IV=%s", challenge, nonce, ts, IV2)
	signature := ed25519.Sign(c.GetPrivateKey(), []byte(payload))
	return hex.EncodeToString(signature)
}

func calcSteppedSignature(challenge string, difficulty int, nonce uint32, ts int64, c *core.Instance) string {
	payload := fmt.Sprintf("Challenge=%s,Difficulty=%d,Nonce=%d,TS=%d,IV=%s", challenge, difficulty, nonce, ts, IV2)
	signature := ed25519.Sign(c.GetPrivateKey(), []byte(payload))
	// Prefix with non-hex 's' so legacy plain-hex Ed25519 signatures ([0-9a-f]{128})
	// can never collide with stepped difficulty signatures.
	return fmt.Sprintf("s%d.%s", difficulty, hex.EncodeToString(signature))
}

func calcSignature(challenge string, difficulty int, nonce uint32, ts int64, c *core.Instance) string {
	if difficulty == c.Difficulty {
		return calcLegacySignature(challenge, nonce, ts, c)
	}
	return calcSteppedSignature(challenge, difficulty, nonce, ts, c)
}

// parseSignatureWireFormat parses the wire format of an incoming signature:
//
//	LegacySig  = 128HEXDIG-LOWER
//	SteppedSig = "s" Difficulty "." 128HEXDIG-LOWER   (canonical 1..maxAllowed, no leading zeros)
//
// Returns (difficulty, isStepped, err). Dispatching verification strictly on the
// parsed wire format ensures a live reload of global difficulty never invalidates
// an in-flight stepped challenge whose difficulty now equals the new global baseline.
func parseSignatureWireFormat(sig string, defaultDifficulty, maxDifficulty int) (int, bool, error) {
	maxAllowed := core.MaxSupportedDifficulty
	if maxDifficulty > 0 && maxDifficulty < maxAllowed {
		maxAllowed = maxDifficulty
	}
	if !strings.HasPrefix(sig, "s") {
		if strings.ContainsRune(sig, '.') {
			return 0, false, errors.New("malformed signature format")
		}
		return defaultDifficulty, false, nil
	}
	dot := strings.IndexByte(sig, '.')
	if dot <= 1 || dot == len(sig)-1 {
		return 0, false, errors.New("malformed stepped difficulty signature")
	}
	diffStr := sig[1:dot]
	// Reject leading zeros, signs, or non-ASCII digits for canonical wire encoding.
	if diffStr[0] < '1' || diffStr[0] > '9' {
		return 0, false, errors.New("non-canonical stepped difficulty in signature")
	}
	for i := 1; i < len(diffStr); i++ {
		if diffStr[i] < '0' || diffStr[i] > '9' {
			return 0, false, errors.New("invalid stepped difficulty in signature")
		}
	}
	d, err := strconv.Atoi(diffStr)
	if err != nil || d < 1 || d > maxAllowed {
		return 0, false, errors.New("stepped difficulty out of range")
	}
	hexPart := sig[dot+1:]
	if len(hexPart) != ed25519.SignatureSize*2 {
		return 0, false, errors.New("invalid stepped signature length")
	}
	for i := 0; i < len(hexPart); i++ {
		ch := hexPart[i]
		if (ch < '0' || ch > '9') && (ch < 'a' || ch > 'f') {
			return 0, false, errors.New("invalid stepped signature hex")
		}
	}
	return d, true, nil
}

type parsedIntStatus uint8

const (
	parsedAbsent parsedIntStatus = iota
	parsedValid
	parsedInvalid
)

// parseStrictInt64 parses an exact int64 value across supported Go/JSON types.
// Missing/nil yields parsedAbsent; NaN, Inf, fractional floats, out-of-int64
// overflows (including uint64 > MaxInt64 and overflowing strings), and unknown
// types uniformly yield parsedInvalid.
func parseStrictInt64(raw any) (int64, parsedIntStatus) {
	if raw == nil {
		return 0, parsedAbsent
	}
	switch v := raw.(type) {
	case int:
		return int64(v), parsedValid
	case int8:
		return int64(v), parsedValid
	case int16:
		return int64(v), parsedValid
	case int32:
		return int64(v), parsedValid
	case int64:
		return v, parsedValid
	case uint:
		if uint64(v) > math.MaxInt64 {
			return 0, parsedInvalid
		}
		return int64(v), parsedValid // #nosec G115 -- range checked above
	case uint8:
		return int64(v), parsedValid
	case uint16:
		return int64(v), parsedValid
	case uint32:
		return int64(v), parsedValid
	case uint64:
		if v > math.MaxInt64 {
			return 0, parsedInvalid
		}
		return int64(v), parsedValid // #nosec G115 -- range checked above
	case float32:
		f := float64(v)
		if math.IsNaN(f) || math.IsInf(f, 0) || math.Trunc(f) != f || f < -9007199254740992 || f > 9007199254740992 {
			return 0, parsedInvalid
		}
		return int64(f), parsedValid
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v || v < -9007199254740992 || v > 9007199254740992 {
			return 0, parsedInvalid
		}
		return int64(v), parsedValid
	case json.Number:
		s := strings.TrimSpace(v.String())
		if s == "" {
			return 0, parsedInvalid
		}
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return 0, parsedInvalid
		}
		return n, parsedValid
	case string:
		s := strings.TrimSpace(v)
		if s == "" {
			return 0, parsedInvalid
		}
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return 0, parsedInvalid
		}
		return n, parsedValid
	default:
		return 0, parsedInvalid
	}
}

func parseDifficultyVar(r *http.Request, varName string) (int, bool) {
	if r == nil || varName == "" {
		return 0, false
	}
	n, status := parseStrictInt64(caddyhttp.GetVar(r.Context(), varName))
	if status != parsedValid || n < 1 {
		return 0, false
	}
	if n > core.MaxSupportedDifficulty {
		return core.MaxSupportedDifficulty, true
	}
	return int(n), true
}

func maxAllowedDifficulty(c *core.Instance) int {
	if c.MaxDifficulty > 0 && c.MaxDifficulty < core.MaxSupportedDifficulty {
		return c.MaxDifficulty
	}
	return core.MaxSupportedDifficulty
}

// escalateDifficulty raises the difficulty of a new challenge for IP blocks that solve many.
// Existing approvals are unaffected: their difficulty is only checked against resolveDifficulty.
func escalateDifficulty(r *http.Request, c *core.Instance, difficulty int) int {
	ipBlock, ok := caddyhttp.GetVar(r.Context(), core.VarIPBlock).(ipblock.IPBlock)
	if !ok {
		return difficulty
	}
	return max(difficulty, min(difficulty+c.Escalation(ipBlock, c.EscalateAfter), maxAllowedDifficulty(c)))
}

func resolveDifficulty(r *http.Request, m *Middleware, c *core.Instance) int {
	maxAllowed := maxAllowedDifficulty(c)

	d := c.Difficulty
	if m != nil {
		if m.Difficulty > 0 {
			d = m.Difficulty
		}
		if vd, ok := parseDifficultyVar(r, m.DifficultyVar); ok && vd > d {
			d = vd
		}
	}
	if d > maxAllowed {
		d = maxAllowed
	}
	if d < 1 {
		d = 1
	}
	return d
}

// claimDifficulty extracts the signed JWT "difficulty" claim.
// Returns (fallback, true) when absent (legacy v0.5.0 cookies),
// (d, true) when present and valid in 1..MaxSupportedDifficulty,
// and (0, false) when present but malformed or out of range.
func claimDifficulty(claims jwt.MapClaims, fallback int) (int, bool) {
	raw, exists := claims["difficulty"]
	if !exists {
		return fallback, true
	}
	n, status := parseStrictInt64(raw)
	if status != parsedValid || n < 1 || n > core.MaxSupportedDifficulty {
		return 0, false
	}
	return int(n), true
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

	// The frontend only understands locale codes, not a whole Accept-Language header.
	ctx = context.WithValue(ctx, web.LocaleCtxKey, ctxi18n.Locale(ctx).Code().String())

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
