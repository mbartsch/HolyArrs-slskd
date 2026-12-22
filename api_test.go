package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestAPIFailureLogs(t *testing.T) {
	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(previous)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/missing" || strings.HasPrefix(r.URL.Path, "/api/v0/transfers/downloads/batches") {
			w.WriteHeader(http.StatusNotFound)
		}
		fmt.Fprint(w, "secret-response")
	}))
	defer srv.Close()
	a := api{srv.URL, "Authorization", "Bearer secret-token", srv.Client(), new(atomic.Int64)}
	_, err := a.call(context.Background(), "POST", "/missing", map[string]string{"key": "secret-input"}, nil)
	if !errors.Is(err, statusError(404)) {
		t.Fatalf("HTTP error identity lost: %v", err)
	}
	for _, want := range []string{"HolyArrs", "method=POST", `path="/missing"`, "status=404", "elapsed="} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("missing %q in %s", want, &logs)
		}
	}
	if strings.Contains(logs.String(), "secret") || strings.Contains(logs.String(), srv.URL) {
		t.Fatalf("sensitive data logged: %s", &logs)
	}
	logs.Reset()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = a.call(ctx, "GET", "/cancelled", nil, nil)
	if !errors.Is(err, context.Canceled) || !strings.Contains(logs.String(), "context canceled") {
		t.Fatalf("missing cancellation detail: %v; %s", err, &logs)
	}
	logs.Reset()
	var output any
	_, err = a.call(context.Background(), "GET", "/invalid", nil, &output)
	if err == nil || !strings.Contains(logs.String(), "invalid JSON") {
		t.Fatalf("missing decode error: %v; %s", err, &logs)
	}
	logs.Reset()
	a.header = "X-API-Key"
	id := "12345678-abcd-4abc-8abc-123456789abc"
	_, err = a.call(context.Background(), "GET", "/api/v0/transfers/downloads/batches/"+id, nil, &output)
	if err == nil || !strings.Contains(logs.String(), `batch_id_parts="12345678 abcd 4abc 8abc 123456789abc"`) || strings.Contains(logs.String(), id) {
		t.Fatalf("batch ID will be masked: %v; %s", err, &logs)
	}
	logs.Reset()
	_, err = a.call(context.Background(), "POST", "/api/v0/transfers/downloads/batches", nil, nil)
	if !errors.Is(err, statusError(404)) || !strings.Contains(logs.String(), "peer is offline or blocked") {
		t.Fatalf("missing offline reason: %v; %s", err, &logs)
	}
	logs.Reset()
	if _, err := a.call(context.Background(), "GET", "/ok", nil, nil); err != nil || logs.Len() != 0 {
		t.Fatalf("successful request logged: %v; %s", err, &logs)
	}
}

func TestSlskdErrorsExplainTheLikelyFix(t *testing.T) {
	for _, tc := range []struct {
		status int
		method string
		path   string
		want   string
	}{
		{http.StatusUnauthorized, "GET", "/api/v0/transfers/downloads", "slskd refused the API key"},
		{http.StatusForbidden, "GET", "/api/v0/transfers/downloads", "readwrite role"},
		{http.StatusForbidden, "DELETE", "/api/v0/files/downloads/directories/abc", "remote_file_management"},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(tc.status) }))
		a := api{srv.URL, "X-API-Key", "synthetic", srv.Client(), new(atomic.Int64)}
		_, err := a.call(context.Background(), tc.method, tc.path, nil, nil)
		srv.Close()
		if !errors.Is(err, statusError(tc.status)) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("HTTP %d %s: %v", tc.status, tc.path, err)
		}
	}
}
