package aigateway

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"time"

	"github.com/STAIxBWLB/dotfiles/internal/config"
)

const healthPath = "/api/monitoring/health"

// No proxy, cookie jar or redirects. This probe only requests the anonymous
// health response from the gateway origin selected by dot.
var healthHTTP = &http.Client{
	Transport: &http.Transport{},
	Timeout:   5 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

func (m *Manager) healthy(ctx context.Context, entry config.GatewayConfig, state hostState) bool {
	// Health is read at the gateway origin, where the management routes dot
	// uses live (#665 Delivery 2b), whatever path the inference URL has.
	var bases []string
	if origin, err := gatewayOrigin(entry.URL); err == nil {
		bases = []string{origin}
	}
	if state.RunsHere {
		scheme := state.Scheme
		if scheme == "" {
			// Legacy enrollment has no scheme. Control can run without synced config.
			origin, err := url.Parse(entry.URL)
			if err != nil {
				return false
			}
			scheme = origin.Scheme
			if scheme == "" {
				scheme = "http"
			}
		}
		if scheme != "http" && scheme != "https" {
			return false
		}
		host := state.Listen
		if addr, err := netip.ParseAddr(host); err == nil && addr.IsUnspecified() {
			host = "127.0.0.1"
			if addr.Is6() {
				host = "::1"
			}
		}
		bases = []string{scheme + "://" + net.JoinHostPort(host, state.Port)}
	}
	for _, base := range bases {
		if m.probeHealth(ctx, base) {
			return true
		}
	}
	return false
}

func (m *Manager) probeHealth(ctx context.Context, base string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+healthPath, nil)
	if err != nil || req.URL.User != nil {
		return false
	}
	res, err := m.healthClient.Do(req)
	if err != nil {
		return false
	}
	defer res.Body.Close()
	var health struct {
		Status string `json:"status"`
	}
	return res.StatusCode == http.StatusOK &&
		json.NewDecoder(io.LimitReader(res.Body, 8<<10)).Decode(&health) == nil &&
		health.Status == "healthy"
}
