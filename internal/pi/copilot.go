package pi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sdillen/token-usage/internal/usage"
)

const (
	// DefaultCopilotEndpoint is the GitHub endpoint that Copilot clients use to
	// look up the plan and quotas of the signed-in user. It is undocumented
	// and may change without notice.
	DefaultCopilotEndpoint = "https://api.github.com/copilot_internal/user"

	// copilotProvider is the key of the provider in pi's auth.json.
	copilotProvider = "github-copilot"

	// copilotMinProbeInterval keeps the endpoint from being asked more often
	// than the numbers change.
	copilotMinProbeInterval = 60 * time.Second
)

// copilotCache is the in-memory copy of the last successful probe.
type copilotCache struct {
	fetchedAt time.Time
	plan      string
	limits    []usage.Limit
}

// copilotToken returns the GitHub OAuth token that pi stored for Copilot. It
// is the "refresh" token of pi's OAuth login; the short-lived "access" token
// is a Copilot API token and is not accepted by the user endpoint.
func (c *Collector) copilotToken() (string, error) {
	data, err := os.ReadFile(filepath.Join(c.dir, "auth.json"))
	if err != nil {
		return "", err
	}
	var auth map[string]struct {
		Refresh string `json:"refresh"`
	}
	if err := json.Unmarshal(data, &auth); err != nil {
		return "", err
	}
	tok := auth[copilotProvider].Refresh
	if tok == "" {
		return "", errors.New("no GitHub Copilot login found")
	}
	return tok, nil
}

// copilotUsage fills the plan and limits of the report. A missing login is
// not reported, as most pi users do not use Copilot. Failed probes fall back
// to the last numbers with a note.
func (c *Collector) copilotUsage(ctx context.Context, report *usage.Report, force bool) {
	tok, err := c.copilotToken()
	if err != nil {
		return
	}
	now := c.now()
	if !force && !c.copilot.fetchedAt.IsZero() && now.Sub(c.copilot.fetchedAt) < copilotMinProbeInterval {
		report.Plan, report.Limits = c.copilot.plan, resetExpired(c.copilot.limits, now)
		return
	}
	plan, limits, err := c.probeCopilot(ctx, tok)
	if err != nil {
		if !c.copilot.fetchedAt.IsZero() {
			report.Plan, report.Limits = c.copilot.plan, resetExpired(c.copilot.limits, now)
		}
		report.LimitsNote = "Copilot: " + err.Error()
		return
	}
	c.copilot = copilotCache{fetchedAt: now, plan: plan, limits: limits}
	report.Plan, report.Limits = plan, limits
}

func (c *Collector) probeCopilot(ctx context.Context, tok string) (string, []usage.Limit, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.copilotEndpoint, nil)
	if err != nil {
		return "", nil, err
	}
	req.Header.Set("Authorization", "token "+tok)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "token-usage")

	resp, err := c.client.Do(req)
	if err != nil {
		return "", nil, errors.New("could not reach GitHub")
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized, http.StatusForbidden:
		return "", nil, errors.New("GitHub rejected the login, run `/login` in pi again")
	case http.StatusTooManyRequests:
		return "", nil, errors.New("usage endpoint is rate limiting checks")
	default:
		return "", nil, fmt.Errorf("usage endpoint returned status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", nil, err
	}
	return parseCopilot(body)
}

type copilotQuota struct {
	Entitlement      float64  `json:"entitlement"`
	PercentRemaining *float64 `json:"percent_remaining"`
	Unlimited        bool     `json:"unlimited"`
}

// parseCopilot extracts the plan and the quotas that are actually limited.
// Quotas marked unlimited, such as chat on paid plans, are left out.
func parseCopilot(body []byte) (string, []usage.Limit, error) {
	var p struct {
		Plan      string                  `json:"copilot_plan"`
		ResetDate string                  `json:"quota_reset_date"`
		Snapshots map[string]copilotQuota `json:"quota_snapshots"`
	}
	if err := json.Unmarshal(body, &p); err != nil {
		return "", nil, err
	}
	var resets time.Time
	if t, err := time.Parse(time.DateOnly, p.ResetDate); err == nil {
		resets = t
	}

	var limits []usage.Limit
	for _, key := range []string{"premium_interactions", "chat", "completions"} {
		q, ok := p.Snapshots[key]
		if !ok || q.Unlimited || q.Entitlement <= 0 || q.PercentRemaining == nil {
			continue
		}
		used := math.Min(math.Max(1-*q.PercentRemaining/100, 0), 1)
		limits = append(limits, usage.Limit{Label: copilotLabel(key), Percent: used, ResetsAt: resets})
	}

	plan := "Copilot"
	if p.Plan != "" {
		plan += " " + strings.ToUpper(p.Plan[:1]) + p.Plan[1:]
	}
	if len(limits) == 0 {
		if p.Plan == "" {
			return "", nil, errors.New("usage endpoint returned no quotas")
		}
		return plan, nil, nil
	}
	return plan, limits, nil
}

func copilotLabel(key string) string {
	switch key {
	case "premium_interactions":
		return "Premium requests (monthly)"
	case "chat":
		return "Chat (monthly)"
	}
	return "Completions (monthly)"
}

// resetExpired zeroes windows whose period ended since they were measured.
func resetExpired(limits []usage.Limit, now time.Time) []usage.Limit {
	out := make([]usage.Limit, len(limits))
	for i, l := range limits {
		if !l.ResetsAt.IsZero() && !l.ResetsAt.After(now) {
			l.Percent, l.ResetsAt = 0, time.Time{}
		}
		out[i] = l
	}
	return out
}
