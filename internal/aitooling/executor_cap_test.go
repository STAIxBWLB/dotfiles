package aitooling

import (
	"io"
	"strings"
	"testing"
)

func TestLimitedBufferCapsIOCopy(t *testing.T) {
	const limit = 1 << 20
	var out limitedBuffer
	source := struct{ io.Reader }{strings.NewReader(strings.Repeat("x", limit+1))}
	n, err := io.Copy(&out, source)
	if err != nil || n != limit+1 || len(out.String()) != limit {
		t.Fatalf("io.Copy = %d, %v; captured %d bytes", n, err, len(out.String()))
	}
}
