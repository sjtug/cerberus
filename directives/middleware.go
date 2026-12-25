package directives

import (
	"cmp"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/invopop/ctxi18n/i18n"
	"github.com/sjtug/cerberus/core"
	"github.com/sjtug/cerberus/internal/ipblock"
	"github.com/sjtug/cerberus/internal/randpool"
	"github.com/sjtug/cerberus/web"
	"go.uber.org/zap"
)

// Middleware is the actual middleware that will be used to challenge requests.
type Middleware struct {
	// The base URL for the challenge. It must be the same as the deployed endpoint route.
	BaseURL string `json:"base_url,omitempty"`
	// If true, the middleware will not perform any challenge. It will only block known bad IPs.
	BlockOnly bool `json:"block_only,omitempty"`
	// Optional per-route challenge difficulty override (uses global difficulty when 0).
	Difficulty int `json:"difficulty,omitempty"`
	// Optional Caddy request variable name (e.g. "challenge_difficulty") supplying an
	// escalated challenge difficulty for this request (cannot downgrade below route/global difficulty).
	DifficultyVar string `json:"difficulty_var,omitempty"`
	// Optional number of requests one approval allows on this route (uses the global value when 0).
	AccessPerApproval int32 `json:"access_per_approval,omitempty"`

	instance *core.Instance
	logger   *zap.Logger
}

func (m *Middleware) invokeAuth(w http.ResponseWriter, r *http.Request, difficulty int, clearExisting bool, countPending bool) error {
	c := m.instance

	// Make sure the response is not cached so that users always see the latest challenge.
	w.Header().Set("Cache-Control", "no-cache")

	if countPending {
		ipBlockRaw := caddyhttp.GetVar(r.Context(), core.VarIPBlock)
		if ipBlockRaw != nil {
			ipBlock := ipBlockRaw.(ipblock.IPBlock)

			count := c.IncPending(ipBlock)
			if count > c.MaxPending {
				m.logger.Info(
					"Max failed/active challenges reached for IP block, rejecting",
					requestLogFields(
						r,
						&c.Config,
						zap.String("action", "reject"),
						zap.String("reason", "max_challenges_exceeded"),
						zap.Int("status", http.StatusForbidden),
						zap.Int32("pending", count),
						zap.Int32("max_pending", c.MaxPending),
					)...,
				)
				c.InsertBlocklist(ipBlock)
				c.RemovePending(ipBlock)

				return respondFailure(w, r, &c.Config, "IP blocked", "max_challenges_exceeded", true, http.StatusForbidden, m.BaseURL)
			}
		}
	}

	if clearExisting {
		clearCookie(w, c.CookieName)
	}

	difficulty = escalateDifficulty(r, c, difficulty)
	challenge, err := challengeFor(r, c, difficulty)
	if err != nil {
		m.logger.Error("failed to calculate challenge", requestLogFields(r, &c.Config, zap.Error(err))...)
		return err
	}

	nonce := randpool.ReadUint32()
	ts := time.Now().Unix()
	signature := calcSignature(challenge, difficulty, nonce, ts, c)

	w.Header().Set(c.HeaderName, "CHALLENGE")
	return renderTemplate(w, r, &c.Config, m.BaseURL, i18n.T(r.Context(), "challenge.title"), web.Challenge(challenge, difficulty, nonce, ts, signature))
}

func (m *Middleware) ServeHTTP(w http.ResponseWriter, r *http.Request, next caddyhttp.Handler) error {
	r = setupRequestID(r)
	r = setupManifest(r)
	r, err := setupLocale(r)
	if err != nil {
		return err
	}

	c := m.instance

	if ipBlock, err := ipblock.NewIPBlock(net.ParseIP(getClientIP(r)), c.PrefixCfg); err == nil {
		caddyhttp.SetVar(r.Context(), core.VarIPBlock, ipBlock)
		if c.ContainsBlocklist(ipBlock) {
			logDebug(
				m.logger,
				r,
				&c.Config,
				"IP is blocked",
				zap.String("action", "block"),
				zap.String("reason", "ip_blocked"),
				zap.Int("status", http.StatusForbidden),
			)
			return respondFailure(w, r, &c.Config, "", "ip_blocked", true, http.StatusForbidden, m.BaseURL)
		}
	}

	if m.BlockOnly {
		// If block only mode is enabled, we don't need to perform any challenge.
		// Continue to the next handler.
		w.Header().Set(c.HeaderName, "DISABLED")
		return next.ServeHTTP(w, r)
	}

	requiredDifficulty := resolveDifficulty(r, m, c)

	// Get the "cerberus-auth" cookie
	cookie, err := r.Cookie(c.CookieName)
	if err != nil {
		logDebug(m.logger, r, &c.Config, "cookie not found", zap.Error(err))
		return m.invokeAuth(w, r, requiredDifficulty, true, true)
	}

	if err := validateCookie(cookie); err != nil {
		logDebug(m.logger, r, &c.Config, "invalid cookie", zap.Error(err))
		return m.invokeAuth(w, r, requiredDifficulty, true, true)
	}

	token, err := jwt.ParseWithClaims(cookie.Value, jwt.MapClaims{}, func(_ *jwt.Token) (interface{}, error) {
		return c.GetPublicKey(), nil
	}, jwt.WithValidMethods([]string{jwt.SigningMethodEdDSA.Alg()}))
	if err != nil {
		logDebug(m.logger, r, &c.Config, "invalid token", zap.Error(err))
	}

	if err := validateToken(token); err != nil {
		logDebug(m.logger, r, &c.Config, "invalid token", zap.Error(err))
		return m.invokeAuth(w, r, requiredDifficulty, true, true)
	}

	// Perform all non-mutating claim, difficulty, and fingerprint checks BEFORE
	// decrementing approval state so invalid or step-up requests never burn approvals.
	claims := token.Claims.(jwt.MapClaims)

	tokenDifficulty, ok := claimDifficulty(claims, c.Difficulty)
	if !ok {
		logDebug(m.logger, r, &c.Config, "token contains invalid difficulty claim")
		return m.invokeAuth(w, r, requiredDifficulty, true, true)
	}

	challenge, ok := claims["challenge"].(string)
	if !ok {
		logDebug(m.logger, r, &c.Config, "token does not contain valid challenge claim")
		return m.invokeAuth(w, r, requiredDifficulty, true, true)
	}

	expected, err := challengeFor(r, c, tokenDifficulty)
	if err != nil {
		m.logger.Error("failed to calculate challenge", requestLogFields(r, &c.Config, zap.Error(err))...)
		return err
	}

	if challenge != expected {
		logDebug(m.logger, r, &c.Config, "challenge mismatch", zap.String("expected", expected), zap.String("actual", challenge))
		return m.invokeAuth(w, r, requiredDifficulty, true, true)
	}

	approvalIDRaw, ok := claims["approval_id"].(string)
	if !ok {
		logDebug(m.logger, r, &c.Config, "token does not contain valid approval_id claim")
		return m.invokeAuth(w, r, requiredDifficulty, true, true)
	}

	approvalID, err := uuid.Parse(approvalIDRaw)
	if err != nil {
		logDebug(m.logger, r, &c.Config, "invalid approval_id", zap.String("approval_id", approvalIDRaw), zap.Error(err))
		return m.invokeAuth(w, r, requiredDifficulty, true, true)
	}

	if tokenDifficulty < requiredDifficulty {
		logDebug(m.logger, r, &c.Config, "token difficulty below required",
			zap.Int("token_difficulty", tokenDifficulty),
			zap.Int("required_difficulty", requiredDifficulty),
		)
		// Preserve the browser's valid lower-tier cookie when its approval is still active,
		// and deduplicate pending increments per (approval_id, requiredDifficulty).
		stillValid := c.HasApproval(approvalID)
		countPending := true
		if stillValid {
			countPending = c.MarkStepUpPending(approvalID, requiredDifficulty)
		}
		return m.invokeAuth(w, r, requiredDifficulty, !stillValid, countPending)
	}

	approved := c.UseApproval(approvalID, cmp.Or(m.AccessPerApproval, c.AccessPerApproval))
	if !approved {
		logDebug(m.logger, r, &c.Config, "approval not found", zap.String("approval_id", approvalIDRaw))
		return m.invokeAuth(w, r, requiredDifficulty, true, true)
	}

	// OK: Continue to the next handler
	w.Header().Set(c.HeaderName, "PASS")
	return next.ServeHTTP(w, r)
}

func (m *Middleware) Provision(ctx caddy.Context) error {
	m.logger = ctx.Logger()

	appRaw, err := ctx.App("cerberus")
	if err != nil {
		return err
	}
	app := appRaw.(*App)

	instance := app.GetInstance()
	if instance == nil {
		return errors.New("no global cerberus app found")
	}
	m.instance = instance

	return nil
}

func (m *Middleware) Validate() error {
	if m.BaseURL == "" {
		return fmt.Errorf("base_url is required")
	}
	if m.Difficulty < 0 || m.Difficulty > core.MaxSupportedDifficulty {
		return fmt.Errorf("difficulty must be between 0 and %d", core.MaxSupportedDifficulty)
	}
	if m.AccessPerApproval < 0 {
		return errors.New("access_per_approval must not be negative")
	}
	return nil
}

func (Middleware) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{
		ID:  "http.handlers.cerberus",
		New: func() caddy.Module { return new(Middleware) },
	}
}

var (
	_ caddy.Provisioner           = (*Middleware)(nil)
	_ caddy.Validator             = (*Middleware)(nil)
	_ caddyhttp.MiddlewareHandler = (*Middleware)(nil)
)
