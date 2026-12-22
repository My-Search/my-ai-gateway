package db

import (
	"regexp"
	"strings"
)

// Dialect identifies the SQL backend in use. All application SQL is authored in
// the SQLite dialect (the original and default backend); when DialectMySQL is
// selected the store layer translates each statement through RewriteForMySQL
// before execution, and the few queries that cannot be translated generically
// pick a MySQL variant in their own package.
type Dialect string

const (
	DialectSQLite Dialect = "sqlite"
	DialectMySQL  Dialect = "mysql"
)

// String returns the canonical dialect name.
func (d Dialect) String() string {
	if d == "" {
		return string(DialectSQLite)
	}
	return string(d)
}

// IsMySQL reports whether d selects MySQL.
func (d Dialect) IsMySQL() bool { return d == DialectMySQL }

var (
	reInsertOrIgnore  = regexp.MustCompile(`(?i)\bINSERT\s+OR\s+IGNORE\b`)
	reInsertOrReplace = regexp.MustCompile(`(?i)\bINSERT\s+OR\s+REPLACE\b`)
	reExcludedCol     = regexp.MustCompile(`(?i)\bexcluded\.([a-zA-Z_][a-zA-Z0-9_]*)`)
	reDatetimeNow     = regexp.MustCompile(`(?i)\bdatetime\s*\(\s*'now'\s*\)`)
	reDatetimeCol     = regexp.MustCompile(`(?i)\bdatetime\s*\(\s*([a-zA-Z_][a-zA-Z0-9_.]*)\s*\)`)
	reDatetimeParam   = regexp.MustCompile(`(?i)\bdatetime\s*\(\s*\?\s*\)`)
)

// RewriteForMySQL translates a statement written in the SQLite dialect into a
// MySQL-compatible statement. It is intentionally conservative: only the
// constructs actually used by this codebase are rewritten, everything else is
// passed through untouched.
//
// Handled constructs:
//   - INSERT OR IGNORE  -> INSERT IGNORE
//   - INSERT OR REPLACE -> REPLACE (the statement keeps its own INTO keyword)
//   - INSERT ... ON CONFLICT(cols) DO UPDATE SET ... -> INSERT ... ON DUPLICATE KEY UPDATE ...
//     (excluded.col -> VALUES(col))
//   - scalar two-argument MAX(a,b) / MIN(a,b) -> GREATEST / LEAST
//     (MySQL MAX/MIN are aggregates only; SQLite's scalar forms return NULL if any arg is NULL,
//     which matches GREATEST/LEAST semantics in MySQL)
//   - datetime('now') -> UTC_TIMESTAMP(3), datetime(col) -> col, datetime(?) -> ?
//     (the MySQL schema stores these columns as DATETIME(3), so no wrapper is needed and
//     comparisons against app-formatted UTC strings work natively)
func RewriteForMySQL(q string) string {
	if q == "" {
		return q
	}
	q = replaceUnquoted(q, reInsertOrIgnore, "INSERT IGNORE")
	q = replaceUnquoted(q, reInsertOrReplace, "REPLACE")
	q = rewriteOnConflict(q)
	q = replaceUnquoted(q, reDatetimeNow, "UTC_TIMESTAMP(3)")
	q = replaceUnquoted(q, reDatetimeCol, "$1")
	q = replaceUnquoted(q, reDatetimeParam, "?")
	q = rewriteScalarMaxMin(q)
	return q
}

// replaceUnquoted applies a regexp replacement only to matches that start
// outside string literals / quoted identifiers, so literals such as
// 'INSERT OR IGNORE' pass through untouched.
func replaceUnquoted(q string, re *regexp.Regexp, repl string) string {
	matches := re.FindAllStringSubmatchIndex(q, -1)
	if len(matches) == 0 {
		return q
	}
	mask := sqlQuotedMask(q)
	var b strings.Builder
	last := 0
	replaced := false
	for _, m := range matches {
		if mask[m[0]] {
			continue
		}
		b.WriteString(q[last:m[0]])
		b.Write(re.ExpandString(nil, repl, q, m))
		last = m[1]
		replaced = true
	}
	if !replaced {
		return q
	}
	b.WriteString(q[last:])
	return b.String()
}

// sqlQuotedMask marks every byte that belongs to a quoted literal or quoted
// identifier (including the quote characters themselves).
func sqlQuotedMask(q string) []bool {
	mask := make([]bool, len(q))
	for i := 0; i < len(q); {
		c := q[i]
		if c == '\'' || c == '"' || c == '`' {
			end := skipSQLQuoted(q, i)
			for j := i; j < end; j++ {
				mask[j] = true
			}
			i = end
			continue
		}
		i++
	}
	return mask
}

// rewriteOnConflict converts a single SQLite UPSERT clause to MySQL's
// ON DUPLICATE KEY UPDATE form and rewrites the SET list.
func rewriteOnConflict(q string) string {
	upper := strings.ToUpper(q)
	idx := strings.Index(upper, "ON CONFLICT")
	if idx < 0 {
		return q
	}
	i := idx + len("ON CONFLICT")
	for i < len(q) && isSQLSpace(q[i]) {
		i++
	}
	if i >= len(q) || q[i] != '(' {
		return q
	}
	depth := 0
	closeIdx := -1
	for j := i; j < len(q); j++ {
		switch q[j] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				closeIdx = j
			}
		}
		if closeIdx >= 0 {
			break
		}
	}
	if closeIdx < 0 {
		return q
	}
	k := closeIdx + 1
	for k < len(q) && isSQLSpace(q[k]) {
		k++
	}
	const doUpdate = "DO UPDATE SET"
	if !strings.HasPrefix(strings.ToUpper(q[k:]), doUpdate) {
		return q
	}
	setStart := k + len(doUpdate)
	prefix := q[:idx]
	setClause := q[setStart:]
	setClause = replaceUnquoted(setClause, reExcludedCol, "VALUES($1)")
	return prefix + "ON DUPLICATE KEY UPDATE" + setClause
}

// rewriteScalarMaxMin replaces two-or-more-argument MAX(...)/MIN(...) calls
// with GREATEST(...)/LEAST(...). Single-argument aggregate calls are untouched.
func rewriteScalarMaxMin(q string) string {
	var b strings.Builder
	b.Grow(len(q) + 16)
	i := 0
	for i < len(q) {
		c := q[i]
		// Copy quoted literals / identifiers verbatim.
		if c == '\'' || c == '"' || c == '`' {
			end := skipSQLQuoted(q, i)
			b.WriteString(q[i:end])
			i = end
			continue
		}
		if isSQLIdentStart(c) {
			j := i + 1
			for j < len(q) && isSQLIdentPart(q[j]) {
				j++
			}
			word := q[i:j]
			upper := strings.ToUpper(word)
			if upper == "MAX" || upper == "MIN" {
				k := j
				for k < len(q) && isSQLSpace(q[k]) {
					k++
				}
				if k < len(q) && q[k] == '(' {
					end, commas := scanSQLCall(q, k)
					if end > 0 && commas > 0 {
						fn := "GREATEST"
						if upper == "MIN" {
							fn = "LEAST"
						}
						b.WriteString(fn)
						b.WriteByte('(')
						b.WriteString(rewriteScalarMaxMin(q[k+1 : end]))
						b.WriteByte(')')
						i = end + 1
						continue
					}
				}
			}
			b.WriteString(word)
			i = j
			continue
		}
		b.WriteByte(c)
		i++
	}
	return b.String()
}

// skipSQLQuoted returns the index just past the quoted span starting at i.
func skipSQLQuoted(q string, i int) int {
	quote := q[i]
	j := i + 1
	for j < len(q) {
		if q[j] == quote {
			// doubled quote is an escaped quote inside the literal
			if j+1 < len(q) && q[j+1] == quote {
				j += 2
				continue
			}
			return j + 1
		}
		if q[j] == '\\' && quote != '`' && j+1 < len(q) {
			j += 2
			continue
		}
		j++
	}
	return len(q)
}

// scanSQLCall scans a call whose '(' is at openIdx. It returns the index of the
// matching ')' and the number of top-level commas between the parentheses.
func scanSQLCall(q string, openIdx int) (int, int) {
	depth := 0
	commas := 0
	for i := openIdx; i < len(q); i++ {
		c := q[i]
		if c == '\'' || c == '"' || c == '`' {
			i = skipSQLQuoted(q, i) - 1
			continue
		}
		switch c {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i, commas
			}
		case ',':
			if depth == 1 {
				commas++
			}
		}
	}
	return -1, 0
}

func isSQLSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }

func isSQLIdentStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}

func isSQLIdentPart(c byte) bool {
	return isSQLIdentStart(c) || (c >= '0' && c <= '9') || c == '$'
}
