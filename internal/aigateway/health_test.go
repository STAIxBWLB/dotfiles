package aigateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/config"
)

// Only an answer that states its health counts as healthy or unhealthy.
func TestReadHealth(t *testing.T) {
	for _, c := range []struct {
		code       int
		body, want string
	}{
		{200, `{"status":"healthy"}`, Healthy},
		{200, `{"status":"degraded"}`, Unhealthy},
		{503, `{"status":"unhealthy"}`, Unhealthy},
		{503, `{"status":"healthy"}`, Unhealthy},
		{503, `upstream`, HealthNotChecked},
		{200, `{}`, HealthNotChecked},
		{200, `<html>`, HealthNotChecked},
		{404, `{"status":"healthy"}`, HealthNotChecked},
		{302, `{"status":"healthy"}`, HealthNotChecked},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(c.code)
			_, _ = w.Write([]byte(c.body))
		}))
		m := New(t.TempDir(), "linux", true)
		if got := m.readHealth(context.Background(), srv.URL); got != c.want {
			t.Errorf("%d %s: got %s, want %s", c.code, c.body, got, c.want)
		}
		if got := m.healthy(context.Background(), config.GatewayConfig{URL: srv.URL}, hostState{}); got != (c.want == Healthy) {
			t.Errorf("%d %s: healthy is %t", c.code, c.body, got)
		}
		srv.Close()
	}
}
