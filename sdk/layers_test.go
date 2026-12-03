package cloud

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

var (
	layerCount = regexp.MustCompile(`(?m)^\s*export layers=([0-9]+);`)
	layerCopy  = regexp.MustCompile(`(?m)^COPY --link --from=build /plugins/([0-9]+)/ /$`)
)

func findRepoDockerfile(t *testing.T) []byte {
	t.Helper()
	for _, p := range []string{"Dockerfile", filepath.Join("..", "Dockerfile")} {
		if b, err := os.ReadFile(p); err == nil {
			return b
		}
	}
	t.Fatal("read Dockerfile: not found in . or ..")
	return nil
}

// TestPluginLayersAndTheirCopiesAgree enforces that the Dockerfile never packs
// plugins and host into a single monolithic layer and always places /cloud last
// with --link so per-commit host stamps never invalidate lower plugin layers.
func TestPluginLayersAndTheirCopiesAgree(t *testing.T) {
	image := findRepoDockerfile(t)
	text := string(image)

	// Legacy 64-bucket layout (if declared, every bucket 0..N-1 must be copied in order).
	if declared := layerCount.FindSubmatch(image); declared != nil {
		n, err := strconv.Atoi(string(declared[1]))
		if err != nil || n < 1 {
			t.Fatalf("layers=%q is not a count", declared[1])
		}
		copies := layerCopy.FindAllSubmatch(image, -1)
		if len(copies) != n {
			t.Fatalf("build divides apps into %d layers and final stage copies %d of them", n, len(copies))
		}
		for i, c := range copies {
			if got := string(c[1]); got != strconv.Itoa(i) {
				t.Fatalf("COPY %d names /plugins/%s/ — expected 0..%d in order", i, got, n-1)
			}
		}
		return
	}

	// Slim multi-call layout: separate --link layers for /core-layer, /links-layer, and /cloud LAST.
	for _, want := range []string{
		"COPY --link --from=build /core-layer/ /",
		"COPY --link --from=build /links-layer/ /",
		"COPY --link --from=build /cloud /cloud",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("Dockerfile missing required slim layer instruction %q", want)
		}
	}
	if strings.Contains(text, "COPY --from=build --chown=65532:65532 /out/ /") {
		t.Fatal("Dockerfile must not dump all binaries into a single monolithic /out/ layer")
	}
	if strings.Index(text, "COPY --link --from=build /core-layer/ /") >= strings.Index(text, "COPY --link --from=build /cloud /cloud") {
		t.Fatal("Dockerfile must place /cloud layer AFTER /core-layer so per-commit stamps stay on top")
	}
}
