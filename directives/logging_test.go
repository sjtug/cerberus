package directives

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
	"github.com/google/uuid"
	"github.com/sjtug/cerberus/core"
	"github.com/sjtug/cerberus/internal/ipblock"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

var loadTestI18nOnce sync.Once

func ensureTestI18n() {
	loadTestI18nOnce.Do(func() {
		LoadI18n(os.DirFS("../translations"))
	})
}

func newTestInstance(t *testing.T, cfg core.Config) *core.Instance {
	t.Helper()
	ensureTestI18n()

	logger := zap.NewNop()
	if err := cfg.Provision(logger); err != nil {
		t.Fatalf("cfg.Provision failed: %v", err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("cfg.Validate failed: %v", err)
	}
	state, _, _, _, err := core.NewInstanceState(cfg)
	if err != nil {
		t.Fatalf("NewInstanceState failed: %v", err)
	}
	t.Cleanup(state.Close)

	return &core.Instance{
		InstanceState: state,
		Config:        cfg,
	}
}

func newCaddyTestRequest(method, target, clientIP string, body *strings.Reader) (*http.Request, *caddyhttp.ExtraLogFields) {
	var req *http.Request
	if body != nil {
		req = httptest.NewRequest(method, target, body)
	} else {
		req = httptest.NewRequest(method, target, nil)
	}

	extra := new(caddyhttp.ExtraLogFields)
	ctx := context.WithValue(req.Context(), caddyhttp.VarsCtxKey, map[string]any{
		caddyhttp.ClientIPVarKey: clientIP,
	})
	ctx = context.WithValue(ctx, caddyhttp.ExtraLogFieldsCtxKey, extra)
	req = req.WithContext(ctx)
	caddyhttp.NewTestReplacer(req)
	return req, extra
}

func extraLogFieldStrings(extra *caddyhttp.ExtraLogFields) map[string]string {
	out := make(map[string]string)
	fieldsVal := reflect.ValueOf(extra).Elem().FieldByName("fields")
	for i := range fieldsVal.Len() {
		f := fieldsVal.Index(i)
		out[f.FieldByName("Key").String()] = f.FieldByName("String").String()
	}
	return out
}

func TestSetupRequestID(t *testing.T) {
	t.Run("reuses caddy http.request.uuid and preserves across repeated calls", func(t *testing.T) {
		req, extra := newCaddyTestRequest(http.MethodGet, "https://mirror.example.edu.cn/test", "192.0.2.10", nil)

		req = setupRequestID(req)
		first := getRequestID(req)
		if _, err := uuid.Parse(first); err != nil {
			t.Fatalf("expected valid UUID, got %q: %v", first, err)
		}

		// Calling setupRequestID a second time (e.g. chained block_only + challenge middleware)
		// must preserve the existing request ID instead of overwriting it.
		req = setupRequestID(req)
		second := getRequestID(req)
		if second != first {
			t.Fatalf("setupRequestID overwrote existing request ID: got %q, want %q", second, first)
		}

		if got := caddyhttp.GetVar(req.Context(), "uuid").(fmt.Stringer).String(); got != first {
			t.Fatalf("cerberus request ID %q does not match Caddy uuid %q", first, got)
		}

		extraFields := extraLogFieldStrings(extra)
		if extraFields["uuid"] != first {
			t.Fatalf("expected Caddy ExtraLogFields uuid=%q, got %q", first, extraFields["uuid"])
		}
	})

	t.Run("reuses caddy uuid var without ExtraLogFields", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "https://mirror.example.edu.cn/test", nil)
		ctx := context.WithValue(req.Context(), caddyhttp.VarsCtxKey, map[string]any{
			"uuid": uuid.New(),
		})
		req = req.WithContext(ctx)
		caddyhttp.NewTestReplacer(req)

		req = setupRequestID(req)
		got := getRequestID(req)
		if _, err := uuid.Parse(got); err != nil {
			t.Fatalf("expected valid UUID, got %q: %v", got, err)
		}
		if want := caddyhttp.GetVar(req.Context(), "uuid").(fmt.Stringer).String(); got != want {
			t.Fatalf("got request ID %q, want Caddy uuid %q", got, want)
		}
	})

	t.Run("falls back to generated UUID without caddy context", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "https://mirror.example.edu.cn/test", nil)

		req = setupRequestID(req)
		first := getRequestID(req)
		if _, err := uuid.Parse(first); err != nil {
			t.Fatalf("expected valid UUID, got %q: %v", first, err)
		}

		req = setupRequestID(req)
		if second := getRequestID(req); second != first {
			t.Fatalf("second setupRequestID call changed request ID from %q to %q", first, second)
		}
	})
}

func TestMiddlewareMaxPendingLogsRequestIDAndMetadata(t *testing.T) {
	inst := newTestInstance(t, core.Config{
		Difficulty: 4,
		MaxPending: 1,
		HeaderName: "Cerberus-Sec",
		Mail:       "test@example.com",
	})

	obsCore, logs := observer.New(zapcore.InfoLevel)
	mw := &Middleware{
		BaseURL:  "/.cerberus",
		instance: inst,
		logger:   zap.New(obsCore),
	}
	noopNext := caddyhttp.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) error {
		return nil
	})

	// First request hits challenge (pending=1 <= MaxPending=1).
	req1, _ := newCaddyTestRequest(http.MethodGet, "https://mirror.example.edu.cn/archlinux/test?a=1", "192.0.2.10", nil)
	req1.Header.Set("User-Agent", "BadBot/1.0")
	rec1 := httptest.NewRecorder()
	if err := mw.ServeHTTP(rec1, req1, noopNext); err != nil {
		t.Fatalf("first ServeHTTP returned error: %v", err)
	}
	if rec1.Code != http.StatusOK {
		t.Fatalf("first request status = %d, want 200", rec1.Code)
	}
	if got := rec1.Header().Get("Cerberus-Sec"); got != "CHALLENGE" {
		t.Fatalf("first request header Cerberus-Sec = %q, want CHALLENGE", got)
	}
	reqID1 := getRequestID(req1)
	if !strings.Contains(rec1.Body.String(), "Request ID: "+reqID1) {
		t.Fatalf("challenge page does not contain matching Request ID %q", reqID1)
	}
	if logs.Len() != 0 {
		t.Fatalf("expected 0 info logs on initial challenge, got %d", logs.Len())
	}

	// Second request exceeds MaxPending (pending=2 > 1) and triggers block + Info log.
	req2, extra2 := newCaddyTestRequest(http.MethodGet, "https://mirror.example.edu.cn/archlinux/test?a=2", "192.0.2.10", nil)
	req2.Header.Set("User-Agent", "BadBot/1.0")
	rec2 := httptest.NewRecorder()
	if err := mw.ServeHTTP(rec2, req2, noopNext); err != nil {
		t.Fatalf("second ServeHTTP returned error: %v", err)
	}
	if rec2.Code != http.StatusForbidden {
		t.Fatalf("second request status = %d, want 403", rec2.Code)
	}
	if got := rec2.Header().Get("Cerberus-Sec"); got != "BLOCKED" {
		t.Fatalf("second request header Cerberus-Sec = %q, want BLOCKED", got)
	}

	reqID2 := getRequestID(req2)
	caddyUUID2 := caddyhttp.GetVar(req2.Context(), "uuid").(fmt.Stringer).String()
	if reqID2 != caddyUUID2 {
		t.Fatalf("cerberus request ID %q != Caddy uuid %q", reqID2, caddyUUID2)
	}
	if !strings.Contains(rec2.Body.String(), "Request ID: "+reqID2) {
		t.Fatalf("blocked page does not contain matching Request ID %q", reqID2)
	}

	entries := logs.All()
	if len(entries) != 1 {
		t.Fatalf("expected 1 info log entry, got %d", len(entries))
	}
	entry := entries[0]
	if entry.Message != "Max failed/active challenges reached for IP block, rejecting" {
		t.Fatalf("unexpected log message: %q", entry.Message)
	}
	fields := entry.ContextMap()
	wantStrings := map[string]string{
		"request_id": reqID2,
		"client_ip":  "192.0.2.10",
		"ip":         "192.0.2.10/32",
		"host":       "mirror.example.edu.cn",
		"method":     "GET",
		"uri":        "/archlinux/test?a=2",
		"user_agent": "BadBot/1.0",
		"action":     "reject",
		"reason":     "max_challenges_exceeded",
	}
	for k, want := range wantStrings {
		if got, _ := fields[k].(string); got != want {
			t.Errorf("log field %q = %v, want %q", k, fields[k], want)
		}
	}
	if got, _ := fields["status"].(int64); got != http.StatusForbidden {
		t.Errorf("log field status = %v, want %d", fields["status"], http.StatusForbidden)
	}
	if got, _ := fields["pending"].(int32); got != 2 {
		t.Errorf("log field pending = %v (%T), want int32(2)", fields["pending"], fields["pending"])
	}
	if got, _ := fields["max_pending"].(int32); got != 1 {
		t.Errorf("log field max_pending = %v (%T), want int32(1)", fields["max_pending"], fields["max_pending"])
	}

	if got := caddyhttp.GetVar(req2.Context(), core.VarReason); got != "max_challenges_exceeded" {
		t.Fatalf("VarReason = %v, want max_challenges_exceeded", got)
	}
	extraFields := extraLogFieldStrings(extra2)
	if extraFields["uuid"] != reqID2 {
		t.Errorf("ExtraLogFields uuid = %q, want %q", extraFields["uuid"], reqID2)
	}
	if extraFields["cerberus_request_id"] != reqID2 {
		t.Errorf("ExtraLogFields cerberus_request_id = %q, want %q", extraFields["cerberus_request_id"], reqID2)
	}
	if extraFields["cerberus_reason"] != "max_challenges_exceeded" {
		t.Errorf("ExtraLogFields cerberus_reason = %q, want max_challenges_exceeded", extraFields["cerberus_reason"])
	}
}

func TestMiddlewareBlockedIPMetadataAndDrop(t *testing.T) {
	t.Run("block response records debug log and ExtraLogFields", func(t *testing.T) {
		inst := newTestInstance(t, core.Config{HeaderName: "Cerberus-Sec"})
		block, err := ipblock.NewIPBlock(net.ParseIP("192.0.2.20"), inst.PrefixCfg)
		if err != nil {
			t.Fatalf("NewIPBlock failed: %v", err)
		}
		inst.InsertBlocklist(block)

		obsCore, logs := observer.New(zapcore.DebugLevel)
		mw := &Middleware{
			BaseURL:  "/.cerberus",
			instance: inst,
			logger:   zap.New(obsCore),
		}

		req, extra := newCaddyTestRequest(http.MethodGet, "https://mirror.example.edu.cn/ubuntu/", "192.0.2.20", nil)
		req.Header.Set("User-Agent", "Scraper/2.0")
		rec := httptest.NewRecorder()
		if err := mw.ServeHTTP(rec, req, caddyhttp.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) error {
			t.Fatal("next handler should not be called for blocked IP")
			return nil
		})); err != nil {
			t.Fatalf("ServeHTTP returned error: %v", err)
		}

		reqID := getRequestID(req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", rec.Code)
		}
		if !strings.Contains(rec.Body.String(), "Request ID: "+reqID) {
			t.Fatalf("HTML response missing Request ID %q", reqID)
		}

		entries := logs.All()
		if len(entries) != 1 || entries[0].Message != "IP is blocked" {
			t.Fatalf("unexpected debug entries: %+v", entries)
		}
		fields := entries[0].ContextMap()
		if fields["request_id"] != reqID || fields["reason"] != "ip_blocked" || fields["action"] != "block" || fields["ip"] != "192.0.2.20/32" {
			t.Fatalf("unexpected debug fields: %+v", fields)
		}

		extraFields := extraLogFieldStrings(extra)
		if extraFields["cerberus_request_id"] != reqID || extraFields["cerberus_reason"] != "ip_blocked" {
			t.Fatalf("unexpected ExtraLogFields: %+v", extraFields)
		}
	})

	t.Run("info level avoids flooding logs on repeat blocked IP while keeping ExtraLogFields", func(t *testing.T) {
		inst := newTestInstance(t, core.Config{HeaderName: "Cerberus-Sec"})
		block, err := ipblock.NewIPBlock(net.ParseIP("192.0.2.21"), inst.PrefixCfg)
		if err != nil {
			t.Fatalf("NewIPBlock failed: %v", err)
		}
		inst.InsertBlocklist(block)

		obsCore, logs := observer.New(zapcore.InfoLevel)
		mw := &Middleware{
			BaseURL:  "/.cerberus",
			instance: inst,
			logger:   zap.New(obsCore),
		}

		req, extra := newCaddyTestRequest(http.MethodGet, "https://mirror.example.edu.cn/ubuntu/", "192.0.2.21", nil)
		rec := httptest.NewRecorder()
		if err := mw.ServeHTTP(rec, req, caddyhttp.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) error {
			return nil
		})); err != nil {
			t.Fatalf("ServeHTTP returned error: %v", err)
		}

		if logs.Len() != 0 {
			t.Fatalf("expected 0 info logs on repeat blocked IP, got %d", logs.Len())
		}
		reqID := getRequestID(req)
		extraFields := extraLogFieldStrings(extra)
		if extraFields["cerberus_request_id"] != reqID || extraFields["cerberus_reason"] != "ip_blocked" {
			t.Fatalf("unexpected ExtraLogFields: %+v", extraFields)
		}
	})

	t.Run("drop mode records metadata before aborting connection", func(t *testing.T) {
		inst := newTestInstance(t, core.Config{Drop: true})
		block, err := ipblock.NewIPBlock(net.ParseIP("192.0.2.22"), inst.PrefixCfg)
		if err != nil {
			t.Fatalf("NewIPBlock failed: %v", err)
		}
		inst.InsertBlocklist(block)

		mw := &Middleware{
			BaseURL:  "/.cerberus",
			instance: inst,
			logger:   zap.NewNop(),
		}

		req, extra := newCaddyTestRequest(http.MethodGet, "https://mirror.example.edu.cn/ubuntu/", "192.0.2.22", nil)
		rec := httptest.NewRecorder()

		var recovered any
		func() {
			defer func() { recovered = recover() }()
			_ = mw.ServeHTTP(rec, req, caddyhttp.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) error {
				return nil
			}))
		}()

		if recovered != http.ErrAbortHandler {
			t.Fatalf("expected panic(http.ErrAbortHandler), got %v", recovered)
		}
		reqID := getRequestID(req)
		if got := caddyhttp.GetVar(req.Context(), core.VarReason); got != "ip_blocked" {
			t.Fatalf("VarReason = %v, want ip_blocked", got)
		}
		extraFields := extraLogFieldStrings(extra)
		if extraFields["cerberus_request_id"] != reqID || extraFields["cerberus_reason"] != "ip_blocked" {
			t.Fatalf("unexpected ExtraLogFields: %+v", extraFields)
		}
	})
}

func TestMiddlewareChainedBlockOnlyPreservesRequestID(t *testing.T) {
	inst := newTestInstance(t, core.Config{MaxPending: 1})
	obsCore, logs := observer.New(zapcore.InfoLevel)
	logger := zap.New(obsCore)

	blockOnlyMW := &Middleware{
		BaseURL:   "/.cerberus",
		BlockOnly: true,
		instance:  inst,
		logger:    logger,
	}
	challengeMW := &Middleware{
		BaseURL:  "/.cerberus",
		instance: inst,
		logger:   logger,
	}

	// Pre-populate pending count so the next request triggers rejection inside challengeMW.
	block, err := ipblock.NewIPBlock(net.ParseIP("192.0.2.30"), inst.PrefixCfg)
	if err != nil {
		t.Fatalf("NewIPBlock failed: %v", err)
	}
	inst.IncPending(block)

	req, _ := newCaddyTestRequest(http.MethodGet, "https://mirror.example.edu.cn/debian/", "192.0.2.30", nil)
	rec := httptest.NewRecorder()
	err = blockOnlyMW.ServeHTTP(rec, req, caddyhttp.HandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
		return challengeMW.ServeHTTP(w, r, caddyhttp.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) error {
			return nil
		}))
	}))
	if err != nil {
		t.Fatalf("chained ServeHTTP returned error: %v", err)
	}

	caddyUUID := caddyhttp.GetVar(req.Context(), "uuid").(fmt.Stringer).String()
	if !strings.Contains(rec.Body.String(), "Request ID: "+caddyUUID) {
		t.Fatalf("HTML response does not contain Caddy UUID %q", caddyUUID)
	}
	entries := logs.All()
	if len(entries) != 1 || entries[0].ContextMap()["request_id"] != caddyUUID {
		t.Fatalf("expected log request_id=%q, got %+v", caddyUUID, entries)
	}
}

func TestEndpointAnswerFailureLogsRequestIDAndMetadata(t *testing.T) {
	t.Run("nonce already used", func(t *testing.T) {
		inst := newTestInstance(t, core.Config{HeaderName: "Cerberus-Sec"})
		inst.InsertUsedNonce(12345)

		obsCore, logs := observer.New(zapcore.InfoLevel)
		ep := &Endpoint{
			instance: inst,
			logger:   zap.New(obsCore),
		}

		form := url.Values{"nonce": {"12345"}}
		req, extra := newCaddyTestRequest(http.MethodPost, "https://mirror.example.edu.cn/answer", "192.0.2.40", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("User-Agent", "Mozilla/5.0")
		rec := httptest.NewRecorder()

		if err := ep.ServeHTTP(rec, req, nil); err != nil {
			t.Fatalf("Endpoint.ServeHTTP returned error: %v", err)
		}
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", rec.Code)
		}

		reqID := getRequestID(req)
		if !strings.Contains(rec.Body.String(), "Request ID: "+reqID) {
			t.Fatalf("HTML error page missing Request ID %q", reqID)
		}

		entries := logs.All()
		if len(entries) != 1 {
			t.Fatalf("expected 1 log entry, got %d", len(entries))
		}
		if entries[0].Message != "nonce already used" {
			t.Fatalf("unexpected log message: %q", entries[0].Message)
		}
		fields := entries[0].ContextMap()
		wantStrings := map[string]string{
			"request_id": reqID,
			"client_ip":  "192.0.2.40",
			"ip":         "192.0.2.40/32",
			"host":       "mirror.example.edu.cn",
			"method":     "POST",
			"uri":        "/answer",
			"user_agent": "Mozilla/5.0",
			"action":     "fail",
			"reason":     "nonce_already_used",
		}
		for k, want := range wantStrings {
			if got, _ := fields[k].(string); got != want {
				t.Errorf("log field %q = %v, want %q", k, fields[k], want)
			}
		}
		if got, _ := fields["status"].(int64); got != http.StatusBadRequest {
			t.Errorf("log field status = %v, want %d", fields["status"], http.StatusBadRequest)
		}

		extraFields := extraLogFieldStrings(extra)
		if extraFields["cerberus_request_id"] != reqID || extraFields["cerberus_reason"] != "nonce_already_used" {
			t.Fatalf("unexpected ExtraLogFields: %+v", extraFields)
		}
	})

	t.Run("wrong response", func(t *testing.T) {
		inst := newTestInstance(t, core.Config{Difficulty: 4, HeaderName: "Cerberus-Sec"})
		obsCore, logs := observer.New(zapcore.InfoLevel)
		ep := &Endpoint{
			instance: inst,
			logger:   zap.New(obsCore),
		}

		const nonce uint32 = 67890
		ts := time.Now().Unix()

		// Build a request first to compute its exact valid challenge and signature.
		probeReq, _ := newCaddyTestRequest(http.MethodPost, "https://mirror.example.edu.cn/answer", "192.0.2.41", nil)
		probeReq.Header.Set("User-Agent", "TestClient/1.0")
		probeReq.Header.Set("Accept-Language", "en")
		challenge, err := challengeFor(probeReq, inst, inst.Difficulty)
		if err != nil {
			t.Fatalf("challengeFor failed: %v", err)
		}
		sig := calcSignature(challenge, inst.Difficulty, nonce, ts, inst)

		form := url.Values{
			"nonce":     {strconv.FormatUint(uint64(nonce), 10)},
			"ts":        {strconv.FormatInt(ts, 10)},
			"signature": {sig},
			"solution":  {"42"},
			"response":  {"deadbeef"},
			"redir":     {"/"},
		}
		req, extra := newCaddyTestRequest(http.MethodPost, "https://mirror.example.edu.cn/answer", "192.0.2.41", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("User-Agent", "TestClient/1.0")
		req.Header.Set("Accept-Language", "en")
		rec := httptest.NewRecorder()

		if err := ep.ServeHTTP(rec, req, nil); err != nil {
			t.Fatalf("Endpoint.ServeHTTP returned error: %v", err)
		}
		if rec.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", rec.Code)
		}

		reqID := getRequestID(req)
		if !strings.Contains(rec.Body.String(), "Request ID: "+reqID) {
			t.Fatalf("HTML error page missing Request ID %q", reqID)
		}

		entries := logs.All()
		if len(entries) != 1 || entries[0].Level != zapcore.ErrorLevel || entries[0].Message != "wrong response" {
			t.Fatalf("unexpected log entries: %+v", entries)
		}
		fields := entries[0].ContextMap()
		if fields["request_id"] != reqID || fields["reason"] != "wrong_response" || fields["action"] != "fail" || fields["client_ip"] != "192.0.2.41" || fields["ip"] != "192.0.2.41/32" {
			t.Fatalf("unexpected log fields: %+v", fields)
		}
		if got, _ := fields["difficulty"].(int64); got != 4 {
			t.Errorf("log field difficulty = %v, want 4", fields["difficulty"])
		}

		extraFields := extraLogFieldStrings(extra)
		if extraFields["cerberus_request_id"] != reqID || extraFields["cerberus_reason"] != "wrong_response" {
			t.Fatalf("unexpected ExtraLogFields: %+v", extraFields)
		}
	})
}
