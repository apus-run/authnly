package release_test

import (
	"go/version"
	"os"
	"testing"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/semver"
)

// Keep the v0.2.1 minimums even when a newer local toolchain or workspace
// would hide a downgrade in one of the two independently shipped modules.
func TestModuleMinimums(t *testing.T) {
	for file, specific := range map[string][2]string{
		"../../go.mod":              {"github.com/quic-go/quic-go", "v0.59.1"},
		"../../plugins/grpc/go.mod": {"google.golang.org/grpc", "v1.83.2"},
	} {
		data, err := os.ReadFile(file)
		// The published root module excludes nested modules.
		if os.IsNotExist(err) && file == "../../plugins/grpc/go.mod" {
			if _, statErr := os.Stat("../../plugins/grpc"); os.IsNotExist(statErr) {
				continue
			}
		}
		if err != nil {
			t.Fatal(err)
		}
		mod, err := modfile.Parse(file, data, nil)
		if err != nil {
			t.Fatal(err)
		}
		if mod.Go == nil || version.Compare("go"+mod.Go.Version, "go1.27.5") < 0 {
			t.Errorf("%s: require Go >= 1.27.5", file)
		}
		for path, min := range map[string]string{"golang.org/x/net": "v0.64.0", specific[0]: specific[1]} {
			var got string
			for _, dep := range mod.Require {
				if dep.Mod.Path == path {
					got = dep.Mod.Version
				}
			}
			if semver.Compare(got, min) < 0 {
				t.Errorf("%s: require %s >= %s, got %q", file, path, min, got)
			}
		}
	}
}
