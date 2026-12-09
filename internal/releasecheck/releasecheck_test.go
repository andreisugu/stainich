package releasecheck

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestFindIdentifiersDetects plants identifiers in a temp tree so the guard
// cannot pass by scanning nothing.
func TestFindIdentifiersDetects(t *testing.T) {
	root := t.TempDir()
	write := func(rel, body string) {
		t.Helper()
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("internal/example/brand.go", "// uploads go to Cudy\nconst x = \"ok\"\n")
	write("docs/notes.md", "prefix MediaServerData/Immich/library\n")
	write("internal/example/clean.go", "// uploads go to the WebDAV host\n")
	write("internal/example/ip.txt", "host 192.168.1.10\n")
	write("internal/example/cidr.txt", "private range 192.168.0.0/16\n")

	report, err := Scan(root)
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if report.Scanned != 5 {
		t.Fatalf("Scanned = %d, want 5", report.Scanned)
	}
	got := map[string]bool{}
	for _, f := range report.Findings {
		got[f.Path+"|"+f.Token] = true
	}
	for _, want := range []string{
		"internal/example/brand.go|cudy",
		"docs/notes.md|mediaserverdata",
		"internal/example/ip.txt|192.168.",
	} {
		if !got[want] {
			t.Errorf("finding %q missing; got %v", want, got)
		}
	}
	if len(report.Findings) != 3 {
		t.Errorf("Findings = %v, want 3", report.Findings)
	}
}

// TestNoDeploymentIdentifiers is the guard: it fails when a fleet identifier
// reappears in a product file, an example config or a doc.
func TestNoDeploymentIdentifiers(t *testing.T) {
	root := filepath.Join("..", "..")
	report, err := Scan(root)
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if report.Scanned < 20 {
		t.Fatalf("Scanned only %d files under %s; the walk is not reaching the tree", report.Scanned, root)
	}
	t.Logf("scanned %d product files", report.Scanned)
	if len(report.Findings) == 0 {
		return
	}
	var lines []string
	for _, f := range report.Findings {
		lines = append(lines, f.String())
	}
	t.Fatalf("deployment-specific identifiers found in product files:\n%s",
		strings.Join(lines, "\n"))
}
