package directives

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"math"
	"math/bits"
	"net"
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

// solvePoW counts bits itself rather than relying on production checkAnswer.
func solvePoW(t *testing.T, challenge string, difficulty int, nonce uint32, ts int64, signature string) (uint64, string) {
	t.Helper()
	data := fmt.Sprintf("%s|%d|%d|%s|", challenge, nonce, ts, signature)
	for sol := uint64(0); sol < 1<<(difficulty+8); sol++ {
		hash, err := powHash(data, sol)
		if err != nil {
			t.Fatalf("powHash: %v", err)
		}
		if bits.LeadingZeros64(hash) >= difficulty {
			return sol, fmt.Sprintf("%016x", hash)
		}
	}
	t.Fatalf("failed to solve PoW at difficulty %d", difficulty)
	return 0, ""
}

func TestCheckAnswerBoundariesForAllDifficulties(t *testing.T) {
	for d := 1; d <= core.MaxSupportedDifficulty; d++ {
		minFail := uint64(1) << (64 - d)
		for hash, want := range map[uint64]bool{0: true, minFail - 1: true, minFail: false, math.MaxUint64: false} {
			if got := checkAnswer(fmt.Sprintf("%016x", hash), d); got != want {
				t.Errorf("checkAnswer(%016x, %d) = %v, want %v", hash, d, got, want)
			}
		}
	}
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
		difficulty_var challenge_difficulty
	}`)
	var mw Middleware
	if err := mw.UnmarshalCaddyfile(mwDisp); err != nil {
		t.Fatalf("middleware unmarshal: %v", err)
	}
	if mw.BaseURL != "/.cerberus" || mw.Difficulty != 6 || mw.DifficultyVar != "challenge_difficulty" {
		t.Fatalf("unexpected middleware config: %+v", mw)
	}
}

func TestConfigAndMiddlewareValidationBounds(t *testing.T) {
	validBase := func() core.Config {
		cfg := core.Config{Difficulty: 4}
		if err := cfg.Provision(zap.NewNop()); err != nil {
			t.Fatal(err)
		}
		return cfg
	}

	const tooHigh = core.MaxSupportedDifficulty + 1

	c1 := validBase()
	c1.Difficulty = tooHigh
	c1.MaxDifficulty = tooHigh
	if err := c1.Validate(); err == nil {
		t.Fatal("expected error for unsupported difficulty")
	}

	c2 := validBase()
	c2.MaxDifficulty = tooHigh
	if err := c2.Validate(); err == nil {
		t.Fatal("expected error for unsupported max_difficulty")
	}

	c3 := validBase()
	c3.Difficulty = 6
	c3.MaxDifficulty = 4
	if err := c3.Validate(); err == nil {
		t.Fatal("expected error for max_difficulty < difficulty")
	}

	mw := Middleware{BaseURL: "/.cerberus", Difficulty: tooHigh}
	if err := mw.Validate(); err == nil {
		t.Fatal("expected error for unsupported middleware difficulty")
	}
}

func TestRejectedReloadDoesNotMutateActiveInstanceConfig(t *testing.T) {
	cfgA := core.Config{Difficulty: 4, MaxDifficulty: 10}
	if err := cfgA.Provision(zap.NewNop()); err != nil {
		t.Fatal(err)
	}
	instA, err := core.PrepareInstance(cfgA, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	core.CommitInstance(instA)
	t.Cleanup(func() { core.ReleaseInstance(instA) })

	// 1. Candidate with invalid max_difficulty < difficulty must be rejected without mutating instA.
	badCfg := cfgA
	badCfg.Difficulty = 8
	badCfg.MaxDifficulty = 4
	if _, err := core.PrepareInstance(badCfg, zap.NewNop()); err == nil {
		t.Fatal("expected PrepareInstance to reject invalid candidate config")
	}
	if instA.Difficulty != 4 || instA.MaxDifficulty != 10 {
		t.Fatalf("active instance mutated after rejected reload: got (%d,%d) want (4,10)", instA.Difficulty, instA.MaxDifficulty)
	}

	// 2. Valid compatible candidate that is never committed (simulating later HTTP route failure)
	// must NOT mutate instA's immutable Config snapshot either.
	candCfg := cfgA
	candCfg.Difficulty = 7
	candCfg.MaxDifficulty = 12
	instCand, err := core.PrepareInstance(candCfg, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	core.ReleaseInstance(instCand)
	if instA.Difficulty != 4 || instA.MaxDifficulty != 10 {
		t.Fatalf("active instance mutated after rolled-back candidate: got (%d,%d) want (4,10)", instA.Difficulty, instA.MaxDifficulty)
	}
}

func TestStrictNumericParsingAndDifficultyResolution(t *testing.T) {
	inst := newSteppedTestInstance(t, 2, 8)
	mw := &Middleware{
		BaseURL:       "/.cerberus",
		Difficulty:    4,
		DifficultyVar: "challenge_difficulty",
		instance:      inst,
		logger:        zap.NewNop(),
	}

	mkReq := func(varVal any) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "https://mirror.test/a.iso", nil)
		vars := map[string]any{}
		if varVal != nil {
			vars["challenge_difficulty"] = varVal
		}
		return r.WithContext(context.WithValue(r.Context(), caddyhttp.VarsCtxKey, vars))
	}

	cases := []struct {
		name string
		val  any
		want int
	}{
		{"nil", nil, 4},
		{"lower_string", "3", 4},
		{"string_escalate", "6", 6},
		{"int_escalate", 7, 7},
		{"uint32_escalate", uint32(6), 6},
		{"json_number_escalate", json.Number("7"), 7},
		{"float64_integral", float64(6), 6},
		{"clamp_max_difficulty", "99", 8},
		{"uint64_overflow_rejected_uniformly", uint64(math.MaxUint64), 4},
		{"string_overflow_rejected_uniformly", "18446744073709551615", 4},
		{"fractional_float_rejected", 6.5, 4},
		{"nan_rejected", math.NaN(), 4},
		{"pos_inf_rejected", math.Inf(1), 4},
		{"neg_inf_rejected", math.Inf(-1), 4},
		{"negative_int", -5, 4},
		{"garbage_string", "not-a-number", 4},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveDifficulty(mkReq(tc.val), mw, inst); got != tc.want {
				t.Fatalf("resolveDifficulty(%v) = %d, want %d", tc.val, got, tc.want)
			}
		})
	}

	// Explicit lower per-route difficulty overrides global difficulty while difficulty_var still escalates.
	softerMW := &Middleware{
		BaseURL:       "/.cerberus",
		Difficulty:    1,
		DifficultyVar: "challenge_difficulty",
		instance:      inst,
		logger:        zap.NewNop(),
	}
	if got := resolveDifficulty(mkReq(nil), softerMW, inst); got != 1 {
		t.Fatalf("softer route difficulty got %d want 1", got)
	}
	if got := resolveDifficulty(mkReq("5"), softerMW, inst); got != 5 {
		t.Fatalf("escalated var on softer route got %d want 5", got)
	}

	// claimDifficulty distinguishes missing (legacy fallback) from present-but-malformed (reject).
	if d, ok := claimDifficulty(jwt.MapClaims{}, 4); !ok || d != 4 {
		t.Fatalf("absent claim = (%d,%v), want (4,true)", d, ok)
	}
	for _, bad := range []any{"bad", 0, -1, core.MaxSupportedDifficulty + 1, 4.5, math.NaN(), nil} {
		if d, ok := claimDifficulty(jwt.MapClaims{"difficulty": bad}, 4); ok {
			t.Fatalf("malformed difficulty claim %v should be rejected, got (%d,true)", bad, d)
		}
	}
}

func TestSteppedDifficultyEndToEndIsolatedTamperAndReloadStability(t *testing.T) {
	inst := newSteppedTestInstance(t, 1, 6)
	ep := &Endpoint{instance: inst, logger: zap.NewNop()}
	mw := &Middleware{
		BaseURL:       "/.cerberus",
		DifficultyVar: "challenge_difficulty",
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
			vars["challenge_difficulty"] = diffVar
		}
		return req.WithContext(context.WithValue(req.Context(), caddyhttp.VarsCtxKey, vars))
	}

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

	// 1. Isolated single-field downgrade tamper: ONLY signature prefix changes (same nonce, same ts, same solution/response).
	// Also proves unsigned/tampered request does NOT consume nonce 101!
	tamperedSig := "s1." + strings.TrimPrefix(sig, "s3.")
	tamperForm := url.Values{
		"nonce":     {strconv.FormatUint(uint64(nonce), 10)},
		"ts":        {strconv.FormatInt(ts, 10)},
		"signature": {tamperedSig},
		"solution":  {strconv.FormatUint(sol, 10)},
		"response":  {resp},
		"redir":     {"/ubuntu.iso"},
	}
	tamperRec := httptest.NewRecorder()
	if err := ep.ServeHTTP(tamperRec, mkBaseReq(http.MethodPost, "https://mirror.test/answer", strings.NewReader(tamperForm.Encode()), nil), nil); err != nil {
		t.Fatalf("tamper answer err: %v", err)
	}
	if tamperRec.Code != http.StatusForbidden {
		t.Fatalf("isolated tampered signature got %d want 403", tamperRec.Code)
	}
	if inst.ContainsUsedNonce(nonce) {
		t.Fatal("failed signature verification must not consume nonce")
	}

	// 2. Expired timestamp (> NonceTTL seconds ago) must be rejected (verifies seconds unit fix).
	expiredTS := time.Now().Add(-(core.NonceTTL + 10*time.Second)).Unix()
	expiredSig := calcSignature(chal, steppedDiff, nonce, expiredTS, inst)
	expiredForm := url.Values{
		"nonce":     {strconv.FormatUint(uint64(nonce), 10)},
		"ts":        {strconv.FormatInt(expiredTS, 10)},
		"signature": {expiredSig},
		"solution":  {strconv.FormatUint(sol, 10)},
		"response":  {resp},
		"redir":     {"/ubuntu.iso"},
	}
	expiredRec := httptest.NewRecorder()
	if err := ep.ServeHTTP(expiredRec, mkBaseReq(http.MethodPost, "https://mirror.test/answer", strings.NewReader(expiredForm.Encode()), nil), nil); err != nil {
		t.Fatal(err)
	}
	if expiredRec.Code != http.StatusBadRequest {
		t.Fatalf("expired timestamp got %d want 400", expiredRec.Code)
	}

	// 3. Wire-format independence across global difficulty reload (C8):
	// Even if a replacement generation raises global difficulty from 1 -> 3 (matching the
	// in-flight s3.<hex> challenge), the verifier inspects the s3. wire tag and still accepts it.
	reloadedCfg := inst.Config
	reloadedCfg.Difficulty = 3
	reloadedInst := &core.Instance{InstanceState: inst.InstanceState, Config: reloadedCfg}
	reloadedEP := &Endpoint{instance: reloadedInst, logger: zap.NewNop()}

	validForm := url.Values{
		"nonce":     {strconv.FormatUint(uint64(nonce), 10)},
		"ts":        {strconv.FormatInt(ts, 10)},
		"signature": {sig},
		"solution":  {strconv.FormatUint(sol, 10)},
		"response":  {resp},
		"redir":     {"/ubuntu.iso"},
	}
	ansRec := httptest.NewRecorder()
	if err := reloadedEP.ServeHTTP(ansRec, mkBaseReq(http.MethodPost, "https://mirror.test/answer", strings.NewReader(validForm.Encode()), nil), nil); err != nil {
		t.Fatalf("valid stepped answer across reload err: %v", err)
	}
	if ansRec.Code != http.StatusSeeOther {
		t.Fatalf("valid stepped answer across reload status=%d want 303", ansRec.Code)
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

	// 4. Monotone pass-through: d=3 cookie satisfies d=1, d=2, and d=3 routes.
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

	// 5. Step-up preserves browser cookie (no clearing Set-Cookie) and deduplicates pending counts.
	escReq := mkBaseReq(http.MethodGet, "https://mirror.test/ubuntu.iso", nil, "4")
	escReq.AddCookie(cookie)
	escRec := httptest.NewRecorder()
	if err := mw.ServeHTTP(escRec, escReq, nextOK); err != nil {
		t.Fatalf("escalated ServeHTTP: %v", err)
	}
	if escRec.Header().Get(inst.HeaderName) != "CHALLENGE" {
		t.Fatalf("d=3 cookie at d=4 route header=%q want CHALLENGE", escRec.Header().Get(inst.HeaderName))
	}
	for _, sc := range escRec.Result().Cookies() {
		if sc.Name == inst.CookieName && sc.MaxAge < 0 {
			t.Fatalf("step-up must NOT delete valid lower-tier cookie, got Set-Cookie: %v", sc)
		}
	}
	unescaped := html.UnescapeString(escRec.Body.String())
	if !strings.Contains(unescaped, `"difficulty":4`) || !strings.Contains(unescaped, `"signature":"s4.`) {
		t.Fatalf("expected stepped challenge at difficulty 4 with s4. signature in response body: %s", unescaped)
	}
}

func TestStepUpPendingDeduplicationAndFingerprintApprovalPreservation(t *testing.T) {
	inst := newTestInstance(t, core.Config{
		Difficulty:        1,
		MaxDifficulty:     6,
		MaxPending:        2,
		AccessPerApproval: 1,
	})
	mw := &Middleware{
		BaseURL:       "/.cerberus",
		DifficultyVar: "challenge_difficulty",
		instance:      inst,
		logger:        zap.NewNop(),
	}
	mkReq := func(ua string, diffVar any) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "https://mirror.test/a.iso", nil)
		r.RemoteAddr = "198.51.100.55:1234"
		r.Header.Set("User-Agent", ua)
		r.Header.Set("Accept-Language", "en-US")
		vars := map[string]any{caddyhttp.ClientIPVarKey: "198.51.100.55"}
		if diffVar != nil {
			vars["challenge_difficulty"] = diffVar
		}
		return r.WithContext(context.WithValue(r.Context(), caddyhttp.VarsCtxKey, vars))
	}

	probe := mkReq("Mozilla/5.0 Good", nil)
	chal, err := challengeFor(probe, inst, 1)
	if err != nil {
		t.Fatal(err)
	}
	approvalID := inst.IssueApproval()
	tok := jwt.NewWithClaims(jwt.SigningMethodEdDSA, jwt.MapClaims{
		"challenge":   chal,
		"difficulty":  1,
		"approval_id": approvalID,
		"iat":         time.Now().Unix(),
		"nbf":         time.Now().Add(-time.Minute).Unix(),
		"exp":         time.Now().Add(time.Hour).Unix(),
	})
	tokStr, err := tok.SignedString(inst.GetPrivateKey())
	if err != nil {
		t.Fatal(err)
	}
	cookie := &http.Cookie{
		Name:     inst.CookieName,
		Value:    tokStr,
		Secure:   true,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	}
	nextOK := caddyhttp.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) error {
		w.WriteHeader(http.StatusOK)
		return nil
	})

	// 1. Fingerprint mismatch (different UA) must NOT burn the 1 approval (C7).
	mismatchReq := mkReq("Mozilla/5.0 Different", nil)
	mismatchReq.AddCookie(cookie)
	mismatchRec := httptest.NewRecorder()
	if err := mw.ServeHTTP(mismatchRec, mismatchReq, nextOK); err != nil {
		t.Fatal(err)
	}
	if mismatchRec.Header().Get(inst.HeaderName) != "CHALLENGE" {
		t.Fatalf("fingerprint mismatch header=%q want CHALLENGE", mismatchRec.Header().Get(inst.HeaderName))
	}
	if !inst.HasApproval(approvalID) {
		t.Fatal("fingerprint mismatch must not consume approval")
	}

	// 2. Repeated step-up navigations from the same valid approval to d=3 must deduplicate pending count (C6)
	// so 5 concurrent/repeated tabs do not exceed MaxPending=2!
	for i := 0; i < 5; i++ {
		stepReq := mkReq("Mozilla/5.0 Good", "3")
		stepReq.AddCookie(cookie)
		stepRec := httptest.NewRecorder()
		if err := mw.ServeHTTP(stepRec, stepReq, nextOK); err != nil {
			t.Fatal(err)
		}
		if stepRec.Code == http.StatusForbidden {
			t.Fatalf("repeated step-up tab %d unexpectedly triggered max_pending block", i)
		}
		if stepRec.Header().Get(inst.HeaderName) != "CHALLENGE" {
			t.Fatalf("step-up tab %d header=%q want CHALLENGE", i, stepRec.Header().Get(inst.HeaderName))
		}
	}
	ipBlk, err := ipblock.NewIPBlock(net.ParseIP("198.51.100.55"), inst.PrefixCfg)
	if err != nil {
		t.Fatal(err)
	}
	if inst.ContainsBlocklist(ipBlk) {
		t.Fatal("deduplicated step-ups should not block IP")
	}

	// 3. Original approval is STILL intact for the baseline route.
	okReq := mkReq("Mozilla/5.0 Good", nil)
	okReq.AddCookie(cookie)
	okRec := httptest.NewRecorder()
	if err := mw.ServeHTTP(okRec, okReq, nextOK); err != nil {
		t.Fatal(err)
	}
	if okRec.Code != http.StatusOK || okRec.Header().Get(inst.HeaderName) != "PASS" {
		t.Fatalf("original approval should still PASS baseline route: status=%d hdr=%q", okRec.Code, okRec.Header().Get(inst.HeaderName))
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
		got, isStepped, err := parseSignatureWireFormat(hexSig, 4, 12)
		if err != nil || isStepped || got != 4 {
			t.Fatalf("parseSignatureWireFormat(%q) = (%d, %v, %v), want (4, false, nil)", hexSig, got, isStepped, err)
		}
	}
	// Non-canonical stepped encodings (leading zeros, signs, wrong hex len, out-of-range) must fail.
	padHex := strings.Repeat("a", 128)
	for _, badSig := range []string{
		"s03." + padHex,
		"s+3." + padHex,
		"s0." + padHex,
		fmt.Sprintf("s%d.", core.MaxSupportedDifficulty+1) + padHex,
		"s3.deadbeef",
		"s3." + strings.Repeat("A", 128),
		"s3.",
		"x3." + padHex,
	} {
		if _, _, err := parseSignatureWireFormat(badSig, 4, core.MaxSupportedDifficulty); err == nil {
			t.Fatalf("parseSignatureWireFormat(%q) should fail", badSig)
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
	// and steps up cleanly on escalated route without deleting the cookie or burning an approval.
	approvalID := inst.IssueApproval()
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

	escReq := mkReq(http.MethodGet, "https://mirror.test/file.iso", nil, "3")
	escReq.AddCookie(legacyCookie)
	escRec := httptest.NewRecorder()
	if err := mw.ServeHTTP(escRec, escReq, nextOK); err != nil {
		t.Fatal(err)
	}
	if escRec.Header().Get(inst.HeaderName) != "CHALLENGE" {
		t.Fatalf("legacy cookie on escalated route header=%q want CHALLENGE", escRec.Header().Get(inst.HeaderName))
	}
	for _, sc := range escRec.Result().Cookies() {
		if sc.Name == inst.CookieName && sc.MaxAge < 0 {
			t.Fatalf("legacy cookie should be preserved on step-up, got Set-Cookie: %v", sc)
		}
	}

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

func TestEscalationAppliesOnlyToNewChallenges(t *testing.T) {
	inst := newTestInstance(t, core.Config{Difficulty: 1, MaxDifficulty: 3, EscalateAfter: 1})
	ep := &Endpoint{instance: inst, logger: zap.NewNop()}
	mw := &Middleware{BaseURL: "/.cerberus", AccessPerApproval: 2, instance: inst, logger: zap.NewNop()}
	next := caddyhttp.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) error {
		w.WriteHeader(http.StatusOK)
		return nil
	})
	const clientIP = "198.51.100.77"

	visit := func(ip string, cookie *http.Cookie) *httptest.ResponseRecorder {
		t.Helper()
		req, _ := newCaddyTestRequest(http.MethodGet, "https://mirror.test/a.iso", ip, nil)
		if cookie != nil {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		if err := mw.ServeHTTP(rec, req, next); err != nil {
			t.Fatal(err)
		}
		return rec
	}
	challenged := func(rec *httptest.ResponseRecorder, difficulty int) {
		t.Helper()
		if body := html.UnescapeString(rec.Body.String()); !strings.Contains(body, fmt.Sprintf(`"difficulty":%d,`, difficulty)) {
			t.Fatalf("expected a challenge of difficulty %d, got status %d", difficulty, rec.Code)
		}
	}
	solve := func(difficulty int, nonce uint32) *http.Cookie {
		t.Helper()
		probe, _ := newCaddyTestRequest(http.MethodGet, "https://mirror.test/a.iso", clientIP, nil)
		chal, err := challengeFor(probe, inst, difficulty)
		if err != nil {
			t.Fatal(err)
		}
		ts := time.Now().Unix()
		sig := calcSignature(chal, difficulty, nonce, ts, inst)
		solution, response := solvePoW(t, chal, difficulty, nonce, ts, sig)
		form := url.Values{
			"nonce":     {strconv.FormatUint(uint64(nonce), 10)},
			"ts":        {strconv.FormatInt(ts, 10)},
			"signature": {sig},
			"solution":  {strconv.FormatUint(solution, 10)},
			"response":  {response},
			"redir":     {"/a.iso"},
		}
		req, _ := newCaddyTestRequest(http.MethodPost, "https://mirror.test/answer", clientIP, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		if err := ep.ServeHTTP(rec, req, nil); err != nil {
			t.Fatal(err)
		}
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("answer status = %d, want 303", rec.Code)
		}
		return rec.Result().Cookies()[0]
	}

	challenged(visit(clientIP, nil), 1)
	cookie := solve(1, 1)
	solve(1, 2) // counts decay at once, so a single solve stays below 1
	challenged(visit(clientIP, nil), 2)

	// The route allows two requests per approval, whatever the current escalation.
	for i := range 2 {
		if rec := visit(clientIP, cookie); rec.Code != http.StatusOK || rec.Header().Get(inst.HeaderName) != "PASS" {
			t.Fatalf("request %d with an earned approval was not passed", i+1)
		}
	}
	challenged(visit(clientIP, cookie), 2)

	for nonce := range uint32(6) {
		solve(2, nonce+3)
	}
	challenged(visit(clientIP, nil), 3) // clamped by MaxDifficulty
	challenged(visit("203.0.113.9", nil), 1)
}

func TestUnmarshalCaddyfileEscalation(t *testing.T) {
	for value, want := range map[string]int{"100": 100, "off": -1} {
		var app App
		if err := app.UnmarshalCaddyfile(caddyfile.NewTestDispenser("cerberus {\n escalate_after " + value + "\n}")); err != nil {
			t.Fatal(err)
		}
		if app.EscalateAfter != want {
			t.Errorf("escalate_after %s = %d, want %d", value, app.EscalateAfter, want)
		}
	}
	var mw Middleware
	if err := mw.UnmarshalCaddyfile(caddyfile.NewTestDispenser("cerberus {\n access_per_approval 2\n}")); err != nil {
		t.Fatal(err)
	}
	if mw.AccessPerApproval != 2 {
		t.Errorf("access_per_approval = %d, want 2", mw.AccessPerApproval)
	}
	for _, bad := range []string{"escalate_after 0", "escalate_after -5", "escalate_after soon"} {
		if err := new(App).UnmarshalCaddyfile(caddyfile.NewTestDispenser("cerberus {\n " + bad + "\n}")); err == nil {
			t.Errorf("%q should be rejected", bad)
		}
	}
	if err := new(Middleware).UnmarshalCaddyfile(caddyfile.NewTestDispenser("cerberus {\n access_per_approval 0\n}")); err == nil {
		t.Error("access_per_approval 0 should be rejected")
	}
}
