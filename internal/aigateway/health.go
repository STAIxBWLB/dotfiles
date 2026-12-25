package aigateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
		if m.readHealth(ctx, base) == Healthy {
			return true
		}
	}
	return false
}

// The answers to an anonymous health read. An answer that does not say how the
// gateway is counts as not checked, never as unhealthy.
const (
	Healthy          = "healthy"
	Unhealthy        = "unhealthy"
	HealthNotChecked = "not-checked"
)

func (m *Manager) readHealth(ctx context.Context, base string) string {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+healthPath, nil)
	if err != nil || req.URL.User != nil {
		return HealthNotChecked
	}
	res, err := m.healthClient.Do(req)
	if err != nil {
		return HealthNotChecked
	}
	defer res.Body.Close()
	var health struct {
		Status string `json:"status"`
	}
	if res.StatusCode != http.StatusOK && res.StatusCode != http.StatusServiceUnavailable ||
		json.NewDecoder(io.LimitReader(res.Body, 8<<10)).Decode(&health) != nil || health.Status == "" {
		return HealthNotChecked
	}
	if res.StatusCode == http.StatusOK && health.Status == Healthy {
		return Healthy
	}
	return Unhealthy
}

// The outcomes of reading what a gateway lists.
const (
	ListingRead    = "read"
	ListingNoToken = "no-token"
	ListingFailed  = "failed"
)

// Availability is what a gateway says about itself and its models. Detail says
// why a part was not read. It holds no address, token or response text.
type Availability struct {
	Health, Listing, Detail string
	Listed                  map[string]bool // nil unless Listing is ListingRead
}

// CheckAvailability reads the anonymous health and the listing of Routes. A
// gateway that Status or Routes would refuse gets no request.
func (m *Manager) CheckAvailability(ctx context.Context, t Target) Availability {
	a := Availability{Health: HealthNotChecked, Listing: ListingFailed}
	origin, err := gatewayOrigin(t.Entry.URL)
	if err == nil {
		err = Preflight(t)
	}
	if err != nil {
		a.Detail = err.Error()
		return a
	}
	a.Health = m.readHealth(ctx, origin)
	if a.Health == HealthNotChecked {
		a.Detail = fmt.Sprintf("The health check got no usable answer. Check ai.gateways.%s.url. ", t.Name)
	}
	var routes Routes
	if t.Entry.TokenEnv == "" {
		a.Listing = ListingNoToken
		a.Detail += fmt.Sprintf("The listing needs a token. Set ai.gateways.%s.token_env to the variable holding a scoped OmniRoute token.", t.Name)
	} else if routes, err = m.Routes(ctx, t); err == nil {
		a.Listing, a.Listed = ListingRead, routes.Listed()
	} else if refused := (*HTTPError)(nil); errors.As(err, &refused) {
		a.Detail += refused.Error()
	} else {
		// Other errors can name the gateway address.
		a.Detail += fmt.Sprintf("The listing was not read. Check ai.gateways.%s.url, then run dot ai gateway routes --gateway %s.", t.Name, t.Name)
	}
	if ctx.Err() != nil && (a.Health == HealthNotChecked || a.Listing == ListingFailed) {
		a.Detail = fmt.Sprintf("The time limit of the gateway checks ended first. Check ai.gateways.%s.url and retry.", t.Name)
	}
	return a
}
