package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHealthcheck(t *testing.T) {
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(status)
	}))
	defer srv.Close()
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))

	if got := healthcheck(port); got != 0 {
		t.Errorf("healthy controller: exit %d", got)
	}
	status = http.StatusServiceUnavailable
	if got := healthcheck(port); got != 1 {
		t.Errorf("unhealthy controller: exit %d", got)
	}
	srv.Close()
	if got := healthcheck(port); got != 1 {
		t.Errorf("unreachable controller: exit %d", got)
	}
}

func TestHealthcheck_RejectsABadPort(t *testing.T) {
	for _, port := range []string{"x", "0", "70000", "80/evil"} {
		if got := healthcheck(port); got != 1 {
			t.Errorf("PORT %q: exit %d", port, got)
		}
	}
}
