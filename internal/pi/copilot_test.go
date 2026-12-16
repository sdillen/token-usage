package pi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

const copilotBody = `{"copilot_plan":"business","quota_reset_date":"2099-01-01","quota_snapshots":{
  "chat":{"unlimited":true,"entitlement":0,"percent_remaining":100},
  "premium_interactions":{"unlimited":false,"entitlement":1900,"percent_remaining":95.1}}}`

func TestParseCopilot(t *testing.T) {
	plan, limits, err := parseCopilot([]byte(copilotBody))
	if err != nil {
		t.Fatal(err)
	}
	if plan != "Copilot Business" {
		t.Errorf("plan = %q", plan)
	}
	if len(limits) != 1 || limits[0].Label != "Premium requests (monthly)" || limits[0].ResetsAt.IsZero() {
		t.Fatalf("limits = %+v", limits)
	}
	if got := limits[0].Percent; got < 0.048 || got > 0.050 {
		t.Errorf("percent = %v, want ~0.049", got)
	}
	if _, _, err := parseCopilot([]byte(`{}`)); err == nil {
		t.Error("expected an error for an empty payload")
	}
}

func TestCollectCopilot(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "token gho_x" {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(copilotBody))
	}))
	defer srv.Close()

	dir := t.TempDir()
	auth := `{"github-copilot":{"type":"oauth","refresh":"gho_x","access":"tid=1"}}`
	if err := os.WriteFile(filepath.Join(dir, "auth.json"), []byte(auth), 0o600); err != nil {
		t.Fatal(err)
	}
	c := New(dir)
	c.copilotEndpoint = srv.URL
	c.now = func() time.Time { return time.Date(2026, 10, 10, 12, 0, 0, 0, time.UTC) }

	r := c.Collect(context.Background(), false)
	if r.Plan != "Copilot Business" || len(r.Limits) != 1 || r.LimitsNote != "" {
		t.Errorf("report = %+v", r)
	}
	c.Collect(context.Background(), false)
	if n := calls.Load(); n != 1 {
		t.Errorf("endpoint called %d times, want 1", n)
	}
	c.Collect(context.Background(), true)
	if n := calls.Load(); n != 2 {
		t.Errorf("endpoint called %d times after force, want 2", n)
	}
}

func TestCollectCopilotFailureKeepsOldLimits(t *testing.T) {
	fail := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if fail {
			http.Error(w, "x", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(copilotBody))
	}))
	defer srv.Close()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "auth.json"), []byte(`{"github-copilot":{"refresh":"t"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	c := New(dir)
	c.copilotEndpoint = srv.URL
	c.Collect(context.Background(), false)
	fail = true
	r := c.Collect(context.Background(), true)
	if len(r.Limits) != 1 || r.LimitsNote == "" {
		t.Errorf("limits = %+v, note %q", r.Limits, r.LimitsNote)
	}
}

func TestCollectWithoutCopilotLogin(t *testing.T) {
	r := New(t.TempDir()).Collect(context.Background(), false)
	if r.Plan != "" || len(r.Limits) != 0 || r.LimitsNote != "" {
		t.Errorf("report = %+v", r)
	}
}
