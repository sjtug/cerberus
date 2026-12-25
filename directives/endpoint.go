package directives

import (
	"crypto/subtle"
	"errors"
	"fmt"
	"math/bits"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
	"github.com/golang-jwt/jwt/v5"
	"github.com/sjtug/cerberus/core"
	"github.com/sjtug/cerberus/internal/ipblock"
	"github.com/sjtug/cerberus/web"
	"go.uber.org/zap"
)

// Endpoint is the handler that will be used to serve challenge endpoints and static files.
type Endpoint struct {
	instance *core.Instance
	logger   *zap.Logger
}

// rejectedError is an answer rejection; reason is its machine-readable log value.
type rejectedError struct{ msg, reason string }

func (e rejectedError) Error() string { return e.msg }

var (
	errWrongResponse    = rejectedError{"wrong response", "wrong_response"}
	errResponseMismatch = rejectedError{"response mismatch", "response_mismatch"}
)

// checkAnswer reports whether s is a 64-bit hash in lowercase hex, as the answer is formatted,
// with at least difficulty leading zero bits.
func checkAnswer(s string, difficulty int) bool {
	if difficulty < 1 || difficulty > core.MaxSupportedDifficulty || len(s) != 16 {
		return false
	}
	for _, ch := range s {
		if (ch < '0' || ch > '9') && (ch < 'a' || ch > 'f') {
			return false
		}
	}
	h, err := strconv.ParseUint(s, 16, 64)
	if err != nil {
		return false
	}
	return bits.LeadingZeros64(h) >= difficulty
}

// verifyAnswer checks that response is the proof of work of solution for the challenge data.
// It returns a rejectedError for a rejected answer.
func verifyAnswer(data string, solution uint64, response string, difficulty int) error {
	// Cheap rejection before running HashWX.
	if !checkAnswer(response, difficulty) {
		return errWrongResponse
	}
	hash, err := powHash(data, solution)
	if err != nil {
		return err
	}
	if subtle.ConstantTimeCompare(fmt.Appendf(nil, "%016x", hash), []byte(response)) != 1 {
		return errResponseMismatch
	}
	return nil
}

func normalizeRedirect(redir string) (string, error) {
	redir = strings.ReplaceAll(redir, "\\", "/")
	u, err := url.Parse(redir)
	if err != nil {
		return "", fmt.Errorf("invalid redirect URL: %w", err)
	}
	u.Path = strings.ReplaceAll(u.Path, "\\", "/")
	u.RawPath = ""

	if u.Hostname() != "" {
		return "", fmt.Errorf("redirect URL must be a local path")
	}
	if u.IsAbs() || u.Host != "" || !strings.HasPrefix(u.Path, "/") || strings.HasPrefix(u.Path, "//") {
		return "", fmt.Errorf("redirect URL must be a local path")
	}

	target := u.RequestURI()
	if target == "" {
		target = "/"
	}
	if u.Fragment != "" {
		target += "#" + u.EscapedFragment()
	}
	return target, nil
}

func (e *Endpoint) answerHandle(w http.ResponseWriter, r *http.Request) error {
	c := e.instance

	// Just to make sure the response is not cached, although this should be the default behavior for POST requests.
	w.Header().Set("Cache-Control", "no-cache")

	nonceStr := r.FormValue("nonce")
	if nonceStr == "" {
		e.logger.Info("nonce is empty", requestLogFields(r, &c.Config, zap.String("action", "fail"), zap.String("reason", "nonce_empty"), zap.Int("status", http.StatusBadRequest))...)
		return respondFailure(w, r, &c.Config, "nonce is empty", "nonce_empty", false, http.StatusBadRequest, ".")
	}
	nonce64, err := strconv.ParseUint(nonceStr, 10, 32)
	if err != nil {
		logDebug(e.logger, r, &c.Config, "nonce is not an integer", zap.String("action", "fail"), zap.String("reason", "nonce_invalid"), zap.Int("status", http.StatusBadRequest), zap.Error(err))
		return respondFailure(w, r, &c.Config, "nonce is not an integer", "nonce_invalid", false, http.StatusBadRequest, ".")
	}
	nonce := uint32(nonce64)
	if c.ContainsUsedNonce(nonce) {
		e.logger.Info("nonce already used", requestLogFields(r, &c.Config, zap.String("action", "fail"), zap.String("reason", "nonce_already_used"), zap.Int("status", http.StatusBadRequest))...)
		return respondFailure(w, r, &c.Config, "nonce already used", "nonce_already_used", false, http.StatusBadRequest, ".")
	}

	tsStr := r.FormValue("ts")
	if tsStr == "" {
		e.logger.Info("ts is empty", requestLogFields(r, &c.Config, zap.String("action", "fail"), zap.String("reason", "ts_empty"), zap.Int("status", http.StatusBadRequest))...)
		return respondFailure(w, r, &c.Config, "ts is empty", "ts_empty", false, http.StatusBadRequest, ".")
	}
	ts, err := strconv.ParseInt(tsStr, 10, 64)
	if err != nil {
		logDebug(e.logger, r, &c.Config, "ts is not a integer", zap.String("action", "fail"), zap.String("reason", "ts_invalid"), zap.Int("status", http.StatusBadRequest), zap.Error(err))
		return respondFailure(w, r, &c.Config, "ts is not a integer", "ts_invalid", false, http.StatusBadRequest, ".")
	}
	now := time.Now().Unix()
	nonceTTLSeconds := int64(core.NonceTTL / time.Second)
	if ts < now-nonceTTLSeconds || ts > now {
		e.logger.Info("invalid ts", requestLogFields(r, &c.Config, zap.String("action", "fail"), zap.String("reason", "ts_out_of_range"), zap.Int("status", http.StatusBadRequest), zap.Int64("ts", ts), zap.Int64("now", now))...)
		return respondFailure(w, r, &c.Config, "invalid ts", "ts_out_of_range", false, http.StatusBadRequest, ".")
	}

	signature := r.FormValue("signature")
	if signature == "" {
		e.logger.Info("signature is empty", requestLogFields(r, &c.Config, zap.String("action", "fail"), zap.String("reason", "signature_empty"), zap.Int("status", http.StatusBadRequest))...)
		return respondFailure(w, r, &c.Config, "signature is empty", "signature_empty", false, http.StatusBadRequest, ".")
	}

	solutionStr := r.FormValue("solution")
	if solutionStr == "" {
		e.logger.Info("solution is empty", requestLogFields(r, &c.Config, zap.String("action", "fail"), zap.String("reason", "solution_empty"), zap.Int("status", http.StatusBadRequest))...)
		return respondFailure(w, r, &c.Config, "solution is empty", "solution_empty", false, http.StatusBadRequest, ".")
	}
	solution, err := strconv.ParseUint(solutionStr, 10, 64)
	if err != nil || solution >= 1<<core.SolutionBits {
		logDebug(e.logger, r, &c.Config, "solution is not a valid integer", zap.String("action", "fail"), zap.String("reason", "solution_invalid"), zap.Int("status", http.StatusBadRequest), zap.Error(err))
		return respondFailure(w, r, &c.Config, "solution is not a valid integer", "solution_invalid", false, http.StatusBadRequest, ".")
	}

	response := r.FormValue("response")
	redir := r.FormValue("redir")

	difficulty, isStepped, err := parseSignatureWireFormat(signature, c.Difficulty, c.MaxDifficulty)
	if err != nil {
		logDebug(e.logger, r, &c.Config, "invalid difficulty signature", zap.String("action", "fail"), zap.String("reason", "signature_mismatch"), zap.Int("status", http.StatusForbidden), zap.Error(err))
		return respondFailure(w, r, &c.Config, "signature mismatch", "signature_mismatch", false, http.StatusForbidden, ".")
	}

	challenge, err := challengeFor(r, c, difficulty)
	if err != nil {
		e.logger.Error("failed to calculate challenge", requestLogFields(r, &c.Config, zap.Error(err))...)
		return err
	}

	var expectedSignature string
	if isStepped {
		expectedSignature = calcSteppedSignature(challenge, difficulty, nonce, ts, c)
	} else {
		expectedSignature = calcLegacySignature(challenge, nonce, ts, c)
	}
	if subtle.ConstantTimeCompare([]byte(signature), []byte(expectedSignature)) != 1 {
		logDebug(e.logger, r, &c.Config, "signature mismatch", zap.String("action", "fail"), zap.String("reason", "signature_mismatch"), zap.Int("status", http.StatusForbidden), zap.String("expected", expectedSignature), zap.String("actual", signature))
		return respondFailure(w, r, &c.Config, "signature mismatch", "signature_mismatch", false, http.StatusForbidden, ".")
	}

	// Commit nonce only after timestamp and Ed25519 signature are verified.
	if !c.InsertUsedNonce(nonce) {
		e.logger.Info("nonce already used", requestLogFields(r, &c.Config, zap.String("action", "fail"), zap.String("reason", "nonce_already_used"), zap.Int("status", http.StatusBadRequest))...)
		return respondFailure(w, r, &c.Config, "nonce already used", "nonce_already_used", false, http.StatusBadRequest, ".")
	}

	err = verifyAnswer(fmt.Sprintf("%s|%d|%d|%s|", challenge, nonce, ts, signature), solution, response, difficulty)
	var rejected rejectedError
	if errors.As(err, &rejected) {
		clearCookie(w, c.CookieName)
		e.logger.Error(rejected.msg, requestLogFields(r, &c.Config, zap.String("action", "fail"), zap.String("reason", rejected.reason), zap.Int("status", http.StatusForbidden), zap.String("response", response), zap.Uint64("solution", solution), zap.Int("difficulty", difficulty))...)
		return respondFailure(w, r, &c.Config, rejected.msg, rejected.reason, false, http.StatusForbidden, ".")
	}
	if err != nil {
		e.logger.Error("failed to calculate answer", requestLogFields(r, &c.Config, zap.Error(err))...)
		return err
	}

	// Now we know the user passed the challenge, we issue an approval and sign the result.
	approvalID := c.IssueApproval()
	token := jwt.NewWithClaims(jwt.SigningMethodEdDSA, jwt.MapClaims{
		"challenge":   challenge,
		"difficulty":  difficulty,
		"response":    response,
		"approval_id": approvalID,
		"iat":         time.Now().Unix(),
		"nbf":         time.Now().Add(-time.Minute).Unix(),
		"exp":         time.Now().Add(c.ApprovalTTL).Unix(),
	})
	tokenStr, err := token.SignedString(c.GetPrivateKey())
	if err != nil {
		e.logger.Error("failed to sign token", requestLogFields(r, &c.Config, zap.Error(err))...)
		return err
	}

	http.SetCookie(w, &http.Cookie{ // #nosec G124 -- Secure is intentionally omitted because HTTP deployments are supported.
		Name:     c.CookieName,
		Value:    tokenStr,
		Expires:  time.Now().Add(c.ApprovalTTL),
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})

	logDebug(e.logger, r, &c.Config, "user passed the challenge", zap.String("action", "pass"), zap.Int("difficulty", difficulty))

	ipBlockRaw := caddyhttp.GetVar(r.Context(), core.VarIPBlock)
	if ipBlockRaw != nil {
		ipBlock := ipBlockRaw.(ipblock.IPBlock)
		c.DecPending(ipBlock)
		c.AddSolve(ipBlock)
	}

	normalizedRedir, err := normalizeRedirect(redir)
	if err != nil {
		logDebug(e.logger, r, &c.Config, "invalid redirect URL", zap.String("action", "fail"), zap.String("reason", "invalid_redirect"), zap.Int("status", http.StatusBadRequest), zap.String("redir", redir), zap.Error(err))
		return respondFailure(w, r, &c.Config, "invalid redirect URL", "invalid_redirect", false, http.StatusBadRequest, ".")
	}

	w.Header().Set(c.HeaderName, "PASS")
	http.Redirect(w, r, normalizedRedir, http.StatusSeeOther) // #nosec G710 -- normalizedRedir is normalized to a path-only redirect target.
	return nil
}

// tryServeFile serves static files from the dist directory.
func tryServeFile(w http.ResponseWriter, r *http.Request) bool {
	if !strings.HasPrefix(r.URL.Path, "/static/") {
		return false
	}

	// Remove the /static/ prefix to get the actual file path
	filePath := strings.TrimSuffix(caddyhttp.SanitizedPathJoin("/dist/", strings.TrimPrefix(r.URL.Path, "/static/")), "/")

	// Add cache control headers for static assets
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable") // Cache for 1 year
	w.Header().Set("Vary", "Accept-Encoding")

	// Create a new request with the modified path
	req := *r
	req.URL.Path = filePath

	// Serve the file using http.FileServer
	http.FileServer(http.FS(web.Content)).ServeHTTP(w, &req)
	return true
}

func (e *Endpoint) ServeHTTP(w http.ResponseWriter, r *http.Request, _ caddyhttp.Handler) error {
	r = setupRequestID(r)
	r = setupManifest(r)
	r, err := setupLocale(r)
	if err != nil {
		return err
	}

	c := e.instance

	if ipBlock, err := ipblock.NewIPBlock(net.ParseIP(getClientIP(r)), c.PrefixCfg); err == nil {
		caddyhttp.SetVar(r.Context(), core.VarIPBlock, ipBlock)
		if c.ContainsBlocklist(ipBlock) {
			logDebug(
				e.logger,
				r,
				&c.Config,
				"IP is blocked",
				zap.String("action", "block"),
				zap.String("reason", "ip_blocked"),
				zap.Int("status", http.StatusForbidden),
			)
			return respondFailure(w, r, &c.Config, "", "ip_blocked", true, http.StatusForbidden, ".")
		}
	}

	if tryServeFile(w, r) {
		return nil
	}

	path := strings.TrimSuffix(r.URL.Path, "/")
	if path == "/answer" && r.Method == http.MethodPost {
		return e.answerHandle(w, r)
	}

	return respondFailure(w, r, &c.Config, "Not found", "not_found", false, http.StatusNotFound, ".")
}

func (e *Endpoint) Provision(ctx caddy.Context) error {
	e.logger = ctx.Logger()

	appRaw, err := ctx.App("cerberus")
	if err != nil {
		return err
	}
	app := appRaw.(*App)

	instance := app.GetInstance()
	if instance == nil {
		return errors.New("no global cerberus app found")
	}
	e.instance = instance

	return nil
}

func (Endpoint) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{
		ID:  "http.handlers.cerberus_endpoint",
		New: func() caddy.Module { return new(Endpoint) },
	}
}

var (
	_ caddy.Provisioner           = (*Endpoint)(nil)
	_ caddyhttp.MiddlewareHandler = (*Endpoint)(nil)
)
