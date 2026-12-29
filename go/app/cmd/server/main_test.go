package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestParseBindAddrMatchesRustMain(t *testing.T) {
	makeLookup := func(m map[string]string) func(string) (string, bool) {
		return func(k string) (string, bool) {
			v, ok := m[k]
			return v, ok
		}
	}

	cases := []struct {
		name string
		env  map[string]string
		want string
	}{
		{"defaults", map[string]string{}, "0.0.0.0:3001"},
		{"empty values use defaults", map[string]string{"PORT": "", "HOST_NAME": ""}, "0.0.0.0:3001"},
		{"localhost maps to 127.0.0.1", map[string]string{"HOST_NAME": "LocalHost", "PORT": "4321"}, "127.0.0.1:4321"},
		{"explicit ipv4", map[string]string{"HOST_NAME": "127.0.0.1", "PORT": "8080"}, "127.0.0.1:8080"},
		{"explicit ipv6", map[string]string{"HOST_NAME": "::1", "PORT": "8080"}, "[::1]:8080"},
		{"unparseable host falls back to 0.0.0.0", map[string]string{"HOST_NAME": "not-an-ip", "PORT": "3002"}, "0.0.0.0:3002"},
		{"invalid port falls back to 3001", map[string]string{"HOST_NAME": "127.0.0.1", "PORT": "99999"}, "127.0.0.1:3001"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseBindAddr(makeLookup(tc.env)); got != tc.want {
				t.Errorf("parseBindAddr = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestHasVersionFlag(t *testing.T) {
	if !hasVersionFlag([]string{"--version"}) {
		t.Error("expected --version true")
	}
	if !hasVersionFlag([]string{"-V"}) {
		t.Error("expected -V true")
	}
	if !hasVersionFlag([]string{"--foo", "-V"}) {
		t.Error("expected mixed args with -V true")
	}
	if hasVersionFlag([]string{"-v"}) || hasVersionFlag(nil) {
		t.Error("expected -v / nil false")
	}
}

func TestHealthcheckFlagAndRunner(t *testing.T) {
	if !hasHealthcheckFlag([]string{"--healthcheck"}) {
		t.Fatal("expected --healthcheck true")
	}
	if hasHealthcheckFlag([]string{"--version"}) || hasHealthcheckFlag(nil) {
		t.Fatal("expected --healthcheck false")
	}

	makeLookup := func(m map[string]string) func(string) (string, bool) {
		return func(k string) (string, bool) {
			v, ok := m[k]
			return v, ok
		}
	}
	if got := resolveHealthcheckURL(makeLookup(map[string]string{})); got != "http://127.0.0.1:3001/health" {
		t.Fatalf("default healthcheck url = %q", got)
	}
	if got := resolveHealthcheckURL(makeLookup(map[string]string{"PORT": "4321"})); got != "http://127.0.0.1:4321/health" {
		t.Fatalf("custom healthcheck url = %q", got)
	}

	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer okSrv.Close()
	if code := runHealthcheck(okSrv.URL + "/health"); code != 0 {
		t.Fatalf("expected exit 0 on 200 OK, got %d", code)
	}

	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer failSrv.Close()
	if code := runHealthcheck(failSrv.URL + "/health"); code != 1 {
		t.Fatalf("expected exit 1 on 503, got %d", code)
	}
}
