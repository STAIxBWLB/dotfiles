package cli

import (
	"bytes"
	"strings"
	"testing"

	"github.com/STAIxBWLB/dotfiles/internal/aigateway"
)

func TestGatewayFindingsMarkAlteredValues(t *testing.T) {
	var out bytes.Buffer
	printGatewayFindings(&Printer{Out: &out, Err: &out}, []aigateway.Finding{
		{Check: "connection", Subject: "a\u2028b", Detail: "ok"},
		{Check: "connection", Subject: "plain", Detail: "ok"},
	})
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], "shown altered") || strings.Contains(lines[1], "shown altered") {
		t.Fatalf("an altered subject must say so, a plain one must not:\n%s", out.String())
	}
}
