package importer

import (
	"bytes"
	"fmt"
	"strings"
)

// pg_dumpall compatibility.
//
// pg_dumpall writes a cluster dump: cluster-wide settings and roles, then one
// single-database pg_dump stream per database, each introduced by a psql
// "\connect <database>" directive, then a closing epilogue. A plain pg_dump
// file is a single such stream with no "\connect" boundaries.
//
// Stainich only imports Immich, so clusterSections tracks the section
// boundaries and decides which COPY blocks are in scope. Selection is
// explicit, never a guess: the database names declared in the preamble
// ("CREATE DATABASE ...") are recorded, and the first name in
// immichDatabasePreference that is declared becomes the target. When a dump
// does not declare its databases, the first section whose name is preferred is
// used. A cluster dump without a matching section fails with an error naming
// what was looked for and what the dump contains.

// immichDatabasePreference is the accepted database-section name list, in
// priority order. "immich" is the Immich default; "public" covers dumps taken
// from a database literally named public, which is also the schema Immich uses.
var immichDatabasePreference = []string{"immich", "public"}

const (
	maxDeclaredDatabases = 256
	maxSectionNames      = 64
)

type clusterSections struct {
	// override is an explicit database name from Options.Database; when set it
	// replaces the preference list.
	override string

	cluster bool

	declared []string
	overflow bool

	target    string
	resolved  bool
	inTarget  bool
	sectionOK bool

	sections []string
}

func newClusterSections(override string) *clusterSections {
	return &clusterSections{override: strings.TrimSpace(override)}
}

// observe classifies one line that is outside any COPY block. It returns an
// error only when a cluster dump provably lacks the requested section.
func (c *clusterSections) observe(line []byte) error {
	s := bytes.TrimLeft(line, " \t")
	if bytes.HasPrefix(s, []byte("--")) {
		if !c.cluster && bytes.Contains(s, []byte("PostgreSQL database cluster dump")) {
			c.cluster = true
		}
		return nil
	}
	if name, ok := createdDatabase(s); ok {
		c.declare(name)
		return nil
	}
	if name, ok := connectDatabase(s); ok {
		return c.enter(name)
	}
	return nil
}

// accepts reports whether COPY blocks read now belong to the imported
// database. Single-database dumps accept everything, as before.
func (c *clusterSections) accepts() bool {
	return !c.cluster || c.inTarget
}

// database names the cluster section that was imported, empty otherwise.
func (c *clusterSections) database() string {
	if c.cluster && c.sectionOK {
		return c.target
	}
	return ""
}

// finish validates the stream after it has been consumed. A single-database
// dump has one database and no sections, so Options.Database cannot select
// anything wrong there and is ignored.
func (c *clusterSections) finish() error {
	if !c.cluster {
		return nil
	}
	if !c.resolved {
		return c.noSectionError()
	}
	if !c.sectionOK {
		return fmt.Errorf("importer: cluster dump does not contain a dump section for database %q; sections seen: %s",
			c.target, joinQuoted(c.sections))
	}
	return nil
}

func (c *clusterSections) declare(name string) {
	if name == "" {
		return
	}
	for _, n := range c.declared {
		if strings.EqualFold(n, name) {
			return
		}
	}
	if len(c.declared) >= maxDeclaredDatabases {
		c.overflow = true
		return
	}
	c.declared = append(c.declared, name)
}

func (c *clusterSections) enter(name string) error {
	if len(c.sections) < maxSectionNames {
		c.sections = append(c.sections, name)
	}
	if !c.cluster {
		return nil
	}
	if c.resolved {
		c.inTarget = strings.EqualFold(name, c.target)
		if c.inTarget {
			c.sectionOK = true
		}
		return nil
	}
	if len(c.declared) > 0 && !c.overflow {
		target, ok := c.resolveDeclared()
		if !ok {
			return c.noSectionError()
		}
		c.resolve(target, name)
		return nil
	}
	if c.override != "" {
		if strings.EqualFold(name, c.override) {
			c.resolve(name, name)
		}
		return nil
	}
	if c.preferred(name) {
		c.resolve(name, name)
	}
	return nil
}

func (c *clusterSections) resolve(target, current string) {
	c.target = target
	c.resolved = true
	c.inTarget = strings.EqualFold(current, target)
	if c.inTarget {
		c.sectionOK = true
	}
}

func (c *clusterSections) resolveDeclared() (string, bool) {
	if c.override != "" {
		for _, n := range c.declared {
			if strings.EqualFold(n, c.override) {
				return n, true
			}
		}
		return "", false
	}
	for _, want := range immichDatabasePreference {
		for _, n := range c.declared {
			if strings.EqualFold(n, want) {
				return n, true
			}
		}
	}
	return "", false
}

func (c *clusterSections) preferred(name string) bool {
	for _, want := range immichDatabasePreference {
		if strings.EqualFold(name, want) {
			return true
		}
	}
	return false
}

func (c *clusterSections) noSectionError() error {
	if c.override != "" {
		return fmt.Errorf("importer: cluster dump has no database section named %q; databases declared: %s",
			c.override, c.describeDeclared())
	}
	return fmt.Errorf("importer: cluster dump has no Immich database section: looked for database %s; databases declared: %s",
		joinQuoted(immichDatabasePreference), c.describeDeclared())
}

func (c *clusterSections) describeDeclared() string {
	if len(c.declared) == 0 {
		return "none (no CREATE DATABASE lines before the first section)"
	}
	out := joinQuoted(c.declared)
	if c.overflow {
		out += fmt.Sprintf(" (truncated after %d names)", maxDeclaredDatabases)
	}
	return out
}

func joinQuoted(names []string) string {
	quoted := make([]string, len(names))
	for i, n := range names {
		quoted[i] = fmt.Sprintf("%q", n)
	}
	return strings.Join(quoted, ", ")
}

// createdDatabase extracts the name from "CREATE DATABASE <name> WITH ...".
func createdDatabase(line []byte) (string, bool) {
	const prefix = "CREATE DATABASE "
	if len(line) < len(prefix) || !strings.EqualFold(string(line[:len(prefix)]), prefix) {
		return "", false
	}
	tok, _ := takePSQLToken(string(line[len(prefix):]))
	name := unquotePSQLToken(tok)
	if name == "" {
		return "", false
	}
	return name, true
}

// connectDatabase extracts the target database from a psql "\connect" or "\c"
// directive. "\copy", "\conninfo" and bare reconnects are not section changes.
func connectDatabase(line []byte) (string, bool) {
	var rest string
	switch {
	case bytes.HasPrefix(line, []byte(`\connect`)):
		rest = string(line[len(`\connect`):])
	case bytes.HasPrefix(line, []byte(`\c`)):
		rest = string(line[len(`\c`):])
	default:
		return "", false
	}
	if rest != "" && rest[0] != ' ' && rest[0] != '\t' {
		return "", false
	}
	name := parseConnectTarget(rest)
	if name == "" {
		return "", false
	}
	return name, true
}

// parseConnectTarget accepts the forms psql and pg_dumpall emit:
//
//	\connect immich
//	\connect "my db"
//	\connect -reuse-previous=on "dbname='immich'"
func parseConnectTarget(rest string) string {
	for {
		tok, tail := takePSQLToken(rest)
		if tok == "" {
			return ""
		}
		if strings.HasPrefix(tok, "-") {
			rest = tail
			continue
		}
		if strings.Contains(tok, "=") {
			return connInfoValue(tok, "dbname")
		}
		return unquotePSQLToken(tok)
	}
}

// takePSQLToken splits the first whitespace-delimited token, keeping quotes so
// that quoted spaces and conninfo values stay intact.
func takePSQLToken(s string) (string, string) {
	s = strings.TrimLeft(s, " \t")
	if s == "" {
		return "", ""
	}
	var quote byte
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case quote != 0:
			if c == quote {
				if quote == '\'' && i+1 < len(s) && s[i+1] == '\'' {
					i++
					continue
				}
				quote = 0
			}
		case c == '\'' || c == '"':
			quote = c
		case c == ' ' || c == '\t':
			return s[:i], s[i:]
		}
	}
	return s, ""
}

func unquotePSQLToken(tok string) string {
	if len(tok) < 2 {
		return tok
	}
	switch {
	case tok[0] == '"' && tok[len(tok)-1] == '"':
		return strings.ReplaceAll(tok[1:len(tok)-1], `""`, `"`)
	case tok[0] == '\'' && tok[len(tok)-1] == '\'':
		return strings.ReplaceAll(tok[1:len(tok)-1], "''", "'")
	}
	return tok
}

// connInfoValue reads one keyword from a libpq connection string such as
// "dbname='immich' host=db". Values may be single-quoted.
func connInfoValue(connInfo, key string) string {
	s := unquotePSQLToken(connInfo)
	for i := 0; i < len(s); {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		start := i
		for i < len(s) && s[i] != '=' && s[i] != ' ' && s[i] != '\t' {
			i++
		}
		if i >= len(s) || s[i] != '=' {
			for i < len(s) && s[i] != ' ' && s[i] != '\t' {
				i++
			}
			continue
		}
		name := s[start:i]
		i++
		var value string
		if i < len(s) && s[i] == '\'' {
			var b strings.Builder
			i++
			for i < len(s) {
				if s[i] == '\'' {
					if i+1 < len(s) && s[i+1] == '\'' {
						b.WriteByte('\'')
						i += 2
						continue
					}
					i++
					break
				}
				b.WriteByte(s[i])
				i++
			}
			value = b.String()
		} else {
			valueStart := i
			for i < len(s) && s[i] != ' ' && s[i] != '\t' {
				i++
			}
			value = s[valueStart:i]
		}
		if strings.EqualFold(name, key) {
			return value
		}
	}
	return ""
}
