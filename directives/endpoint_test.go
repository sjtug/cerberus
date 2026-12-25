package directives

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sjtug/cerberus/core"
	"github.com/sjtug/cerberus/web"
)

func TestNormalizeRedirect(t *testing.T) {
	tests := []struct {
		name    string
		redir   string
		want    string
		wantErr bool
	}{
		{
			name:    "absolute URL",
			redir:   "https://example.com/protected/path?x=1#section",
			wantErr: true,
		},
		{
			name:  "relative URL",
			redir: "/protected/path?x=1#section",
			want:  "/protected/path?x=1#section",
		},
		{
			name:    "external absolute URL",
			redir:   "https://attacker.example/phish",
			wantErr: true,
		},
		{
			name:    "protocol-relative URL",
			redir:   "//attacker.example/phish",
			wantErr: true,
		},
		{
			name:    "triple slash URL",
			redir:   "///attacker.example/phish",
			wantErr: true,
		},
		{
			name:    "encoded protocol-relative URL",
			redir:   "/%2f%2fattacker.example/phish",
			wantErr: true,
		},
		{
			name:    "backslash-like URL is normalized and rejected",
			redir:   `/\attacker.example/phish`,
			wantErr: true,
		},
		{
			name:    "encoded backslash-like URL is normalized and rejected",
			redir:   `/%5c%5cattacker.example/phish`,
			wantErr: true,
		},
		{
			name:  "backslash in safe path is normalized",
			redir: `/safe\path?x=1#section`,
			want:  "/safe/path?x=1#section",
		},
		{
			name:    "non-http scheme",
			redir:   "javascript:alert(1)",
			wantErr: true,
		},
		{
			name:    "path-relative URL",
			redir:   "next",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := normalizeRedirect(tt.redir)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("normalizeRedirect(%q) returned nil error", tt.redir)
				}
				return
			}
			if err != nil {
				t.Fatalf("normalizeRedirect(%q) returned error: %v", tt.redir, err)
			}
			if got != tt.want {
				t.Fatalf("normalizeRedirect(%q) = %q, want %q", tt.redir, got, tt.want)
			}
		})
	}
}

func TestCheckAnswer(t *testing.T) {
	tests := []struct {
		name       string
		s          string
		difficulty int
		want       bool
	}{
		{name: "exact leading zero bits pass", s: "0fffffffffffffff", difficulty: 4, want: true},
		{name: "one bit short fails", s: "1fffffffffffffff", difficulty: 4, want: false},
		{name: "odd difficulty boundary 1 accepted", s: "0001ffffffffffff", difficulty: 15, want: true},
		{name: "odd difficulty boundary 2 rejected", s: "0002ffffffffffff", difficulty: 15, want: false},
		{name: "zero hash passes max difficulty", s: "0000000000000000", difficulty: core.MaxSupportedDifficulty, want: true},
		{name: "zero difficulty rejected", s: "0000000000000000", difficulty: 0, want: false},
		{name: "unsupported difficulty rejected", s: "0000000000000000", difficulty: core.MaxSupportedDifficulty + 1, want: false},
		{name: "uppercase hex rejected", s: "0000FFFFFFFFFFFF", difficulty: 16, want: false},
		{name: "short input fails", s: "000", difficulty: 1, want: false},
		{name: "long input fails", s: "0" + strings.Repeat("f", 16), difficulty: 1, want: false},
		{name: "non-hex input fails", s: "000000000000000g", difficulty: 1, want: false},
		{name: "signed input fails", s: "+000000000000000", difficulty: 1, want: false},
		{name: "empty input fails", s: "", difficulty: 1, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := checkAnswer(tt.s, tt.difficulty)
			if got != tt.want {
				t.Fatalf("checkAnswer(%q, %d) = %v, want %v", tt.s, tt.difficulty, got, tt.want)
			}
		})
	}
}

// Vectors cross-checked against web/js/pow.search.js with the wasm2js backend.
func TestPowHash(t *testing.T) {
	const data = "challenge|1|2|sig|"
	for _, tt := range []struct {
		solution uint64
		want     uint64
	}{
		{0, 0x5c9a45db8a22f4ec},
		{65537, 0xfe0f1a0d7544e496},
	} {
		got, err := powHash(data, tt.solution)
		if err != nil {
			t.Fatal(err)
		}
		if got != tt.want {
			t.Errorf("powHash(%q, %d) = %016x, want %016x", data, tt.solution, got, tt.want)
		}
	}
}

func TestVerifyAnswer(t *testing.T) {
	const (
		data       = "challenge|1|2|sig|"
		difficulty = 4
	)
	// Find a real solution; 2^difficulty tries are expected.
	var solution uint64
	var answer string
	for ; ; solution++ {
		h, err := powHash(data, solution)
		if err != nil {
			t.Fatal(err)
		}
		if answer = fmt.Sprintf("%016x", h); checkAnswer(answer, difficulty) {
			break
		}
	}

	tests := []struct {
		name     string
		data     string
		solution uint64
		response string
		want     error
	}{
		{name: "valid answer", data: data, solution: solution, response: answer},
		{name: "well-formed wrong hash", data: data, solution: solution, response: "0000000000000000", want: errResponseMismatch},
		{name: "answer for another solution", data: data, solution: solution + 1, response: answer, want: errResponseMismatch},
		{name: "answer for another challenge", data: "other|1|2|sig|", solution: solution, response: answer, want: errResponseMismatch},
		{name: "too few leading zero bits", data: data, solution: solution, response: "ffffffffffffffff", want: errWrongResponse},
		{name: "uppercase answer", data: data, solution: solution, response: strings.ToUpper(answer), want: errWrongResponse},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := verifyAnswer(tt.data, tt.solution, tt.response, difficulty); !errors.Is(err, tt.want) {
				t.Fatalf("verifyAnswer() = %v, want %v", err, tt.want)
			}
		})
	}
}

func TestSetupLocaleResolvesHeader(t *testing.T) {
	ensureTestI18n()
	for header, want := range map[string]string{
		"":                        "en",
		"en,zh;q=0.8":             "en",
		"zh-CN,zh;q=0.9":          "zh",
		"ko,en;q=0.9":             "ko",
		"fr-FR,fr;q=0.9,en;q=0.8": "en",
		"de":                      "en",
	} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Header.Set("Accept-Language", header)
		r, err := setupLocale(r)
		if err != nil {
			t.Fatal(err)
		}
		if got := web.GetLocale(r.Context()); got != want {
			t.Errorf("Accept-Language %q resolved to %q, want %q", header, got, want)
		}
	}
}
