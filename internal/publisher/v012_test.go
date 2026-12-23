package publisher

import (
	"strings"
	"testing"

	"github.com/NodeStoneDev/magneticflux/internal/protocol/v011"
	"github.com/NodeStoneDev/magneticflux/internal/protocol/v012"
)

func TestV012ManifestMetadata(t *testing.T) {
	ctx := sideObjectBuildContext()
	if got, want := MinisigPath("v012/minecraft/latest.json", "v012", 7), "v012/minecraft/latest.json.7.minisig"; got != want {
		t.Fatalf("MinisigPath(v012) = %q, want %q", got, want)
	}
	if got, want := MinisigPath("v011/minecraft/latest.json", "v011", 7), "v011/minecraft/latest.json.minisig"; got != want {
		t.Fatalf("MinisigPath(v011) = %q, want %q", got, want)
	}
	comment := trustedCommentFor(ctx, "r2", &v012.Builder{})
	if comment != "namespace:minecraft revision:3 date:2026-11-28T12:00:00Z" {
		t.Fatalf("v0.12 trusted comment = %q", comment)
	}
	legacy := trustedCommentFor(ctx, "r2", &v011.Builder{})
	if !strings.HasPrefix(legacy, "namespace:minecraft revision:3 date:2026-11-28T12:00:00Z") || !strings.Contains(legacy, "protocol:v011") {
		t.Fatalf("v0.11 trusted comment changed: %q", legacy)
	}
}
