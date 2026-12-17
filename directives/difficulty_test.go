package directives

import (
	"context"
	"fmt"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
	"github.com/golang-jwt/jwt/v5"
	"github.com/sjtug/cerberus/core"
	"github.com/sjtug/cerberus/internal/ipblock"
	"go.uber.org/zap"
)

func newSteppedTestInstance(t *testing.T, difficulty, maxDifficulty int) *core.Instance {
	t.Helper()
	return newTestInstance(t, core.Config{
		Difficulty:    difficulty,
		MaxDifficulty: maxDifficulty,
	})
}

func solvePoW(t *testing.T, challenge string, difficulty int, nonce uint32, ts int64, signature string) (uint64, string) {
	t.Helper()
	saltStr, err := blake3sum(fmt.Sprintf("%s|%d|%d|%s|", challenge, nonce, ts, signature))
	if err != nil {
		t.Fatalf("blake3sum: %v", err)
	}
	for sol := uint64(0); sol < 100000; sol++ {
		ans, err := blake3Prf(saltStr, sol)
		if err != nil {
			t.Fatalf("blake3Prf: %v", err)
		}
		if checkAnswer(ans, difficulty) {
			return sol, ans
		}
	}
	t.Fatalf("failed to solve PoW at difficulty %d", difficulty)
	return 0, ""
}

func TestUnmarshalCaddyfileSteppedDifficulty(t *testing.T) {
	appDisp := caddyfile.NewTestDispenser(`cerberus {
		difficulty 4
		max_difficulty 10
	}`)
	var app App
	if err := app.UnmarshalCaddyfile(appDisp); err != nil {
		t.Fatalf("app unmarshal: %v", err)
	}
	if app.Difficulty != 4 || app.MaxDifficulty != 10 {
		t.Fatalf("got difficulty=%d max_difficulty=%d want 4, 10", app.Difficulty, app.MaxDifficulty)
	}

	mwDisp := caddyfile.NewTestDispenser(`cerberus {
		base_url /.cerberus
		difficulty 6
		difficulty_var cerberus_difficulty
	}`)
	var mw Middleware
	if err := mw.UnmarshalCaddyfile(mwDisp); err != nil {
		t.Fatalf("middleware unmarshal: %v", err)
	}
	if mw.BaseURL != "/.cerberus" || mw.Difficulty != 6 || mw.DifficultyVar != "cerberus_difficulty" {
		t.Fatalf("unexpected middleware config: %+v", mw)
	}
}

func TestResolveDifficultyPrecedenceAndClamp(t *testing.T) {
	inst := newSteppedTestInstance(t, 2, 8)
	mw := &Middleware{
		BaseURL:       "/.cerberus",
		Difficulty:    4,
		DifficultyVar: "cerberus_difficulty",
		instance:      inst,
		logger:        zap.NewNop(),
	}

	mkReq := func(varVal any) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "https://mirror.test/a.iso", nil)
		vars := map[string]any{}
		if varVal != nil {
			vars["cerberus_difficulty"] = varVal
		}
		return r.WithContext(context.WithValue(r.Context(), caddyhttp.VarsCtxKey, vars))
	}

	if got := resolveDifficulty(mkReq(nil), mw, inst); got != 4 {
		t.Fatalf("route floor got %d want 4", got)
	}
	if got := resolveDifficulty(mkReq("3"), mw, inst); got != 4 {
		t.Fatalf("lower var must not downgrade route floor: got %d want 4", got)
	}
	if got := resolveDifficulty(mkReq("6"), mw, inst); got != 6 {
		t.Fatalf("string var escalation got %d want 6", got)
	}
	if got := resolveDifficulty(mkReq(7), mw, inst); got != 7 {
		t.Fatalf("int var escalation got %d want 7", got)
	}
	if got := resolveDifficulty(mkReq("99"), mw, inst); got != 8 {
		t.Fatalf("max_difficulty clamp got %d want 8", got)
	}
	if got := resolveDifficulty(mkReq("not-a-number"), mw, inst); got != 4 {
		t.Fatalf("invalid var got %d want 4", got)
	}

	// Explicit lower per-route difficulty overrides global difficulty, while
	// difficulty_var can still escalate above it.
	softerMW := &Middleware{
		BaseURL:       "/.cerberus",
		Difficulty:    1,
		DifficultyVar: "cerberus_difficulty",
		instance:      inst,
		logger:        zap.NewNop(),
	}
	if got := resolveDifficulty(mkReq(nil), softerMW, inst); got != 1 {
		t.Fatalf("explicit softer route difficulty got %d want 1", got)
	}
	if got := resolveDifficulty(mkReq("5"), softerMW, inst); got != 5 {
		t.Fatalf("escalated var on softer route got %d want 5", got)
	}
}

func TestSteppedDifficultyEndToEndAndDowngradeProtection(t *testing.T) {
	inst := newSteppedTestInstance(t, 1, 6)
	ep := &Endpoint{instance: inst, logger: zap.NewNop()}
	mw := &Middleware{
		BaseURL:       "/.cerberus",
		DifficultyVar: "cerberus_difficulty",
		instance:      inst,
		logger:        zap.NewNop(),
	}

	mkBaseReq := func(method, target string, body *strings.Reader, diffVar any) *http.Request {
		var req *http.Request
		if body != nil {
			req = httptest.NewRequest(method, target, body)
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		} else {
			req = httptest.NewRequest(method, target, nil)
		}
		req.RemoteAddr = "198.51.100.25:44321"
		req.Header.Set("User-Agent", "Mozilla/5.0 Test")
		req.Header.Set("Accept-Language", "en-US")
		vars := map[string]any{caddyhttp.ClientIPVarKey: "198.51.100.25"}
		if diffVar != nil {
			vars["cerberus_difficulty"] = diffVar
		}
		return req.WithContext(context.WithValue(req.Context(), caddyhttp.VarsCtxKey, vars))
	}

	// 1. Solve stepped difficulty 3 challenge and obtain signed JWT cookie.
	steppedDiff := 3
	req := mkBaseReq(http.MethodGet, "https://mirror.test/ubuntu.iso", nil, "3")
	chal, err := challengeFor(req, inst, steppedDiff)
	if err != nil {
		t.Fatal(err)
	}
	nonce := uint32(101)
	ts := time.Now().Unix()
	sig := calcSignature(chal, steppedDiff, nonce, ts, inst)
	if !strings.HasPrefix(sig, "s3.") {
		t.Fatalf("expected stepped signature prefix s3., got %q", sig)
	}
	sol, resp := solvePoW(t, chal, steppedDiff, nonce, ts, sig)

	// 2. Downgrade tamper attempt: rewriting prefix s3.<hex> -> s1.<hex> must fail 403.
	tamperedSig := "s1." + strings.TrimPrefix(sig, "s3.")
	form := url.Values{
		"nonce":     {strconv.FormatUint(uint64(nonce+1), 10)},
		"ts":        {strconv.FormatInt(ts, 10)},
		"signature": {tamperedSig},
		"solution":  {strconv.FormatUint(sol, 10)},
		"response":  {resp},
		"redir":     {"/ubuntu.iso"},
	}
	tamperReq := mkBaseReq(http.MethodPost, "https://mirror.test/answer", strings.NewReader(form.Encode()), nil)
	tamperRec := httptest.NewRecorder()
	if err := ep.ServeHTTP(tamperRec, tamperReq, nil); err != nil {
		t.Fatalf("tamper answer err: %v", err)
	}
	if tamperRec.Code != http.StatusForbidden {
		t.Fatalf("tampered stepped difficulty got %d want 403", tamperRec.Code)
	}

	// 3. Valid stepped answer returns 303 + cookie with difficulty=3.
	validForm := url.Values{
		"nonce":     {strconv.FormatUint(uint64(nonce), 10)},
		"ts":        {strconv.FormatInt(ts, 10)},
		"signature": {sig},
		"solution":  {strconv.FormatUint(sol, 10)},
		"response":  {resp},
		"redir":     {"/ubuntu.iso"},
	}
	ansReq := mkBaseReq(http.MethodPost, "https://mirror.test/answer", strings.NewReader(validForm.Encode()), nil)
	ansRec := httptest.NewRecorder()
	if err := ep.ServeHTTP(ansRec, ansReq, nil); err != nil {
		t.Fatalf("valid stepped answer err: %v", err)
	}
	if ansRec.Code != http.StatusSeeOther {
		t.Fatalf("valid stepped answer status=%d want 303", ansRec.Code)
	}
	cookies := ansRec.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatal("expected cerberus-auth cookie after passing stepped challenge")
	}
	cookie := cookies[0]

	nextOK := caddyhttp.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) error {
		w.WriteHeader(http.StatusOK)
		return nil
	})

	// 4. Monotone pass-through: d=3 cookie satisfies both d=1 (default) and d=3 routes.
	for _, diffVar := range []any{nil, "2", "3"} {
		r := mkBaseReq(http.MethodGet, "https://mirror.test/ubuntu.iso", nil, diffVar)
		r.AddCookie(cookie)
		rec := httptest.NewRecorder()
		if err := mw.ServeHTTP(rec, r, nextOK); err != nil {
			t.Fatalf("ServeHTTP(diffVar=%v): %v", diffVar, err)
		}
		if rec.Code != http.StatusOK || rec.Header().Get(inst.HeaderName) != "PASS" {
			t.Fatalf("d=3 cookie at required %v: status=%d hdr=%q want 200 PASS", diffVar, rec.Code, rec.Header().Get(inst.HeaderName))
		}
	}

	// 5. Escalation: d=3 cookie hitting a d=4 escalated route must re-challenge at d=4!
	escReq := mkBaseReq(http.MethodGet, "https://mirror.test/ubuntu.iso", nil, "4")
	escReq.AddCookie(cookie)
	escRec := httptest.NewRecorder()
	if err := mw.ServeHTTP(escRec, escReq, nextOK); err != nil {
		t.Fatalf("escalated ServeHTTP: %v", err)
	}
	if escRec.Header().Get(inst.HeaderName) != "CHALLENGE" {
		t.Fatalf("d=3 cookie at d=4 route header=%q want CHALLENGE", escRec.Header().Get(inst.HeaderName))
	}
	unescaped := html.UnescapeString(escRec.Body.String())
	if !strings.Contains(unescaped, `"difficulty":4`) || !strings.Contains(unescaped, `"signature":"s4.`) {
		t.Fatalf("expected stepped challenge at difficulty 4 with s4. signature in response body: %s", unescaped)
	}
}

func TestBackwardCompatibilityLegacyHexSignaturesAndCookies(t *testing.T) {
	// 1. Existing Config structs without MaxDifficulty validate cleanly.
	legacyCfg := core.Config{
		Difficulty:        4,
		MaxPending:        10,
		AccessPerApproval: 4,
		MaxMemUsage:       1024,
		PrefixCfg:         ipblock.Config{V4Prefix: 32, V6Prefix: 64},
	}
	if err := legacyCfg.Validate(); err != nil {
		t.Fatalf("legacy config without MaxDifficulty should validate: %v", err)
	}

	// 2. Legacy plain-hex signatures (including those starting with hex digit 'd')
	// must NEVER be misclassified as stepped difficulty signatures.
	for _, hexSig := range []string{
		"d0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		"deadbeef00112233",
		"0123456789abcdef",
	} {
		got, err := parseSignatureDifficulty(hexSig, 4, 12)
		if err != nil || got != 4 {
			t.Fatalf("parseSignatureDifficulty(%q) = (%d, %v), want (4, nil)", hexSig, got, err)
		}
	}

	// 3. End-to-end default difficulty flow: find a nonce whose legacy hex signature
	// starts with 'd' and prove /answer accepts it cleanly.
	inst := newSteppedTestInstance(t, 1, 8)
	ep := &Endpoint{instance: inst, logger: zap.NewNop()}
	mw := &Middleware{
		BaseURL:       "/.cerberus",
		DifficultyVar: "challenge_difficulty",
		instance:      inst,
		logger:        zap.NewNop(),
	}

	mkReq := func(method, target string, body *strings.Reader, diffVar any) *http.Request {
		var req *http.Request
		if body != nil {
			req = httptest.NewRequest(method, target, body)
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		} else {
			req = httptest.NewRequest(method, target, nil)
		}
		req.RemoteAddr = "198.51.100.99:12345"
		req.Header.Set("User-Agent", "Mozilla/5.0 Legacy")
		req.Header.Set("Accept-Language", "en-US")
		vars := map[string]any{caddyhttp.ClientIPVarKey: "198.51.100.99"}
		if diffVar != nil {
			vars["challenge_difficulty"] = diffVar
		}
		return req.WithContext(context.WithValue(req.Context(), caddyhttp.VarsCtxKey, vars))
	}

	probe := mkReq(http.MethodGet, "https://mirror.test/file.iso", nil, nil)
	chal, err := challengeFor(probe, inst, inst.Difficulty)
	if err != nil {
		t.Fatal(err)
	}
	ts := time.Now().Unix()
	var dNonce uint32
	var dSig string
	for n := uint32(1); n < 1000; n++ {
		s := calcSignature(chal, inst.Difficulty, n, ts, inst)
		if strings.HasPrefix(s, "d") {
			dNonce = n
			dSig = s
			break
		}
	}
	if dSig == "" {
		t.Fatal("failed to find a legacy hex signature starting with 'd'")
	}
	if strings.Contains(dSig, ".") {
		t.Fatalf("default difficulty signature must remain plain hex, got %q", dSig)
	}
	sol, resp := solvePoW(t, chal, inst.Difficulty, dNonce, ts, dSig)
	form := url.Values{
		"nonce":     {strconv.FormatUint(uint64(dNonce), 10)},
		"ts":        {strconv.FormatInt(ts, 10)},
		"signature": {dSig},
		"solution":  {strconv.FormatUint(sol, 10)},
		"response":  {resp},
		"redir":     {"/file.iso"},
	}
	ansRec := httptest.NewRecorder()
	if err := ep.ServeHTTP(ansRec, mkReq(http.MethodPost, "https://mirror.test/answer", strings.NewReader(form.Encode()), nil), nil); err != nil {
		t.Fatal(err)
	}
	if ansRec.Code != http.StatusSeeOther {
		t.Fatalf("legacy 'd'-prefixed hex signature got status=%d want 303", ansRec.Code)
	}

	// 4. Legacy v0.5.0 JWT cookie (missing "difficulty" claim) passes default route
	// and steps up cleanly on escalated route without burning an approval.
	approvalID := inst.IssueApproval(1)
	legacyToken := jwt.NewWithClaims(jwt.SigningMethodEdDSA, jwt.MapClaims{
		"challenge":   chal,
		"response":    resp,
		"approval_id": approvalID,
		"iat":         time.Now().Unix(),
		"nbf":         time.Now().Add(-time.Minute).Unix(),
		"exp":         time.Now().Add(time.Hour).Unix(),
	})
	tokenStr, err := legacyToken.SignedString(inst.GetPrivateKey())
	if err != nil {
		t.Fatal(err)
	}
	legacyCookie := &http.Cookie{
		Name:     inst.CookieName,
		Value:    tokenStr,
		Secure:   true,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	}

	nextOK := caddyhttp.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) error {
		w.WriteHeader(http.StatusOK)
		return nil
	})

	// Hitting escalated route (d=3) re-challenges WITHOUT consuming the 1 approval.
	escReq := mkReq(http.MethodGet, "https://mirror.test/file.iso", nil, "3")
	escReq.AddCookie(legacyCookie)
	escRec := httptest.NewRecorder()
	if err := mw.ServeHTTP(escRec, escReq, nextOK); err != nil {
		t.Fatal(err)
	}
	if escRec.Header().Get(inst.HeaderName) != "CHALLENGE" {
		t.Fatalf("legacy cookie on escalated route header=%q want CHALLENGE", escRec.Header().Get(inst.HeaderName))
	}

	// Same legacy cookie still has its 1 approval intact and passes the default route.
	defReq := mkReq(http.MethodGet, "https://mirror.test/file.iso", nil, nil)
	defReq.AddCookie(legacyCookie)
	defRec := httptest.NewRecorder()
	if err := mw.ServeHTTP(defRec, defReq, nextOK); err != nil {
		t.Fatal(err)
	}
	if defRec.Code != http.StatusOK || defRec.Header().Get(inst.HeaderName) != "PASS" {
		t.Fatalf("legacy cookie on default route status=%d hdr=%q want 200 PASS", defRec.Code, defRec.Header().Get(inst.HeaderName))
	}
}
