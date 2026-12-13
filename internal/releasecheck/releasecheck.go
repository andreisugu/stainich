// Package releasecheck holds the checks that keep the public tree free of the
// identifiers of the machine Stainich was first deployed on. Nothing here is
// linked into the stainich binary; the checks run from `go test ./...`.
package releasecheck

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Finding is one forbidden identifier on one line of one file.
type Finding struct {
	Path  string // slash-separated, relative to the scanned root
	Line  int    // 1-based
	Token string
	Text  string
}

func (f Finding) String() string {
	return fmt.Sprintf("%s:%d: %q in %s", f.Path, f.Line, f.Token, f.Text)
}

// Report is the result of a scan.
type Report struct {
	Scanned  int // files whose contents were searched
	Findings []Finding
}

// identifiers are the deployment-specific tokens that must not appear in
// product files. Matching is case-insensitive and substring-based.
//
// The table below necessarily spells the identifiers out; Scan skips this
// file itself. Everywhere else in the tree they are forbidden.
var identifiers = []string{
	"mediaserverdata",
	"dutchfrankie",
	"cudy",
	"router-agent",
	"restless",
	"tailscale",
	"ts.net",
	"100.75.",
	"100.78.",
}

// lanLiteral is the one private-address form allowed in product files: the
// RFC1918 documentation CIDR. Any other "192.168." literal is a fleet address.
const (
	lanLiteral = "192.168."
	lanCIDR    = "192.168.0.0/16"
)

// textExtensions are the files whose contents are searched. Binaries and
// databases are skipped by extension.
var textExtensions = map[string]bool{
	".go":   true,
	".md":   true,
	".yml":  true,
	".yaml": true,
	".sh":   true,
	".lua":  true,
	".conf": true,
	".js":   true,
	".css":  true,
	".html": true,
	".json": true,
	".txt":  true,
	// Worker and deployment samples carry the same identifiers as the product,
	// and they were the one place a personal home path could sit unscanned: a
	// systemd unit is a .service, and the workers are .py. A pre-publish scan
	// that skips the files most likely to quote a real host is not a scan.
	".py":      true,
	".service": true,
	".example": true,
	".env":     true,
	".toml":    true,
}

// skipDirs are never walked.
var skipDirs = map[string]bool{
	".git":         true,
	"node_modules": true,
}

// skipPaths are files allowed to contain the identifiers:
//   - this package, whose source and tests define them as patterns/fixtures;
//   - migration notes, whose job is to quote the old defaults so a deployment
//     can restore them;
//   - the upstream Immich reference DTOs, vendored verbatim.
var skipPaths = []string{
	"internal/releasecheck/",
	"docs/migration-",
	"docs/immich-v3.4.2-ref/",
}

// Scan walks root and reports every forbidden identifier in a product file.
func Scan(root string) (Report, error) {
	var report Report
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return relErr
		}
		rel = filepath.ToSlash(rel)
		if rel == "." {
			return nil
		}
		if d.IsDir() {
			if skipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if !searchable(rel) {
			return nil
		}
		raw, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		report.Scanned++
		report.Findings = append(report.Findings, scanText(rel, string(raw))...)
		return nil
	})
	if err != nil {
		return report, err
	}
	sort.Slice(report.Findings, func(i, j int) bool {
		if report.Findings[i].Path != report.Findings[j].Path {
			return report.Findings[i].Path < report.Findings[j].Path
		}
		return report.Findings[i].Line < report.Findings[j].Line
	})
	return report, nil
}

func searchable(rel string) bool {
	name := filepath.Base(rel)
	if name == "Makefile" {
		return true
	}
	if !textExtensions[strings.ToLower(filepath.Ext(name))] {
		return false
	}
	for _, skip := range skipPaths {
		if rel == skip || strings.HasPrefix(rel, skip) {
			return false
		}
	}
	return true
}

func scanText(rel, text string) []Finding {
	var out []Finding
	for i, line := range strings.Split(text, "\n") {
		lower := strings.ToLower(line)
		for _, token := range identifiers {
			if strings.Contains(lower, token) {
				out = append(out, Finding{Path: rel, Line: i + 1, Token: token, Text: strings.TrimSpace(line)})
			}
		}
		for {
			at := strings.Index(lower, lanLiteral)
			if at < 0 {
				break
			}
			if strings.HasPrefix(lower[at:], lanCIDR) {
				lower = lower[at+len(lanCIDR):]
				continue
			}
			out = append(out, Finding{Path: rel, Line: i + 1, Token: lanLiteral, Text: strings.TrimSpace(line)})
			lower = lower[at+len(lanLiteral):]
		}
	}
	return out
}
