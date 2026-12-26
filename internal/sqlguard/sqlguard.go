// Package sqlguard decides whether a client's SQL may reach tursodb.
//
// It is an allowlist: tenants share a tursodb process, and statements such as
// VACUUM INTO can write outside a tenant's own database. Anything it does not
// recognise is refused.
package sqlguard

import (
	"fmt"
	"strings"
)

// RefusedError explains why a statement was refused. Its text is safe to
// return to the client.
type RefusedError struct{ Reason string }

func (e *RefusedError) Error() string { return "SQL not allowed: " + e.Reason }

func refuse(format string, args ...any) error {
	return &RefusedError{Reason: fmt.Sprintf(format, args...)}
}

var statements = set("SELECT", "WITH", "VALUES", "INSERT", "REPLACE", "UPDATE", "DELETE",
	"DROP", "ALTER", "BEGIN", "COMMIT", "END", "ROLLBACK", "SAVEPOINT", "RELEASE",
	"ANALYZE", "REINDEX")

// TEMP objects are left out because every client of a tenant shares one
// connection, and VIRTUAL because modules may read files.
var creatable = set("TABLE", "INDEX", "UNIQUE", "VIEW", "MATERIALIZED", "TRIGGER",
	"TYPE", "DOMAIN", "SEQUENCE")

// PRAGMAs that only read. The value says whether an argument is allowed.
var pragmas = map[string]bool{
	"user_version":      true, // assigned by the sync engine
	"application_id":    true, // assigned by the sync engine
	"table_info":        true,
	"table_xinfo":       true,
	"table_list":        true,
	"index_list":        true,
	"index_info":        true,
	"index_xinfo":       true,
	"foreign_key_list":  true,
	"foreign_key_check": true,
	"integrity_check":   true,
	"quick_check":       true,
	"schema_version":    false,
	"page_size":         false,
	"page_count":        false,
	"freelist_count":    false,
	"encoding":          false,
	"journal_mode":      false,
	"collation_list":    false,
	"function_list":     false,
	"module_list":       false,
}

func set(items ...string) map[string]bool {
	m := make(map[string]bool, len(items))
	for _, s := range items {
		m[s] = true
	}
	return m
}

// Check returns a *RefusedError if any statement in sql is not allowed.
//
// It splits on every semicolon. Inside a trigger body that yields the body's own
// statements and a final END, all of which are allowed statements themselves.
func Check(sql string) error {
	tokens, err := tokenize(sql)
	if err != nil {
		return err
	}
	for len(tokens) > 0 {
		end := 0
		for end < len(tokens) && tokens[end].kind != semicolon {
			end++
		}
		if err := checkStatement(tokens[:end]); err != nil {
			return err
		}
		tokens = tokens[min(end+1, len(tokens)):]
	}
	return nil
}

func checkStatement(tokens []token) error {
	if len(tokens) == 0 {
		return nil
	}
	for _, t := range tokens {
		// The table-valued form of a PRAGMA that reveals server paths.
		if (t.kind == quoted || t.kind == word) && strings.EqualFold(t.text, "pragma_database_list") {
			return refuse("pragma_database_list")
		}
	}

	first := keyword(tokens, 0)
	if first == "EXPLAIN" {
		tokens = tokens[1:]
		if keyword(tokens, 0) == "QUERY" && keyword(tokens, 1) == "PLAN" {
			tokens = tokens[2:]
		}
		first = keyword(tokens, 0)
	}

	switch {
	case first == "PRAGMA":
		return checkPragma(tokens[1:])
	case first == "CREATE":
		if what := keyword(tokens, 1); !creatable[what] {
			return refuse("CREATE %s", orUnknown(what))
		}
		return nil
	case statements[first]:
		return nil
	default:
		return refuse("%s statement", orUnknown(first))
	}
}

func checkPragma(tokens []token) error {
	if len(tokens) >= 3 && tokens[1].text == "." && tokens[1].kind == symbol {
		tokens = tokens[2:]
	}
	name := strings.ToLower(keyword(tokens, 0))
	argAllowed, known := pragmas[name]
	if !known {
		return refuse("PRAGMA %s", orUnknown(name))
	}
	if len(tokens) > 1 && !argAllowed {
		return refuse("PRAGMA %s with a value", name)
	}
	return nil
}

// keyword returns token i upper-cased if it is an unquoted word, else "".
func keyword(tokens []token, i int) string {
	if i < len(tokens) && tokens[i].kind == word {
		return strings.ToUpper(tokens[i].text)
	}
	return ""
}

func orUnknown(s string) string {
	const longest = 32
	switch {
	case s == "":
		return "unrecognised"
	case len(s) > longest:
		return s[:longest] + "..."
	}
	return s
}

type kind int

const (
	word kind = iota
	quoted
	symbol
	semicolon
)

type token struct {
	kind kind
	text string
}

// tokenize follows tursodb's lexer (sqlite/parser/src/lexer.rs) closely enough
// that both agree on where strings, names, comments and statements end. Input
// on which they might disagree is refused.
func tokenize(s string) ([]token, error) {
	var out []token
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f':
			i++
		case strings.HasPrefix(s[i:], "--"):
			n := strings.IndexByte(s[i:], '\n')
			if n < 0 {
				return out, nil
			}
			i += n + 1
		case strings.HasPrefix(s[i:], "/*"):
			n := strings.Index(s[i+2:], "*/")
			if n < 0 {
				return out, nil
			}
			i += n + 4
		case c == ';':
			out = append(out, token{semicolon, ";"})
			i++
		case c == '\'' || c == '"' || c == '`':
			end := i + 1
			for {
				n := strings.IndexByte(s[end:], c)
				if n < 0 {
					return nil, refuse("unterminated quote")
				}
				end += n + 1
				if end >= len(s) || s[end] != c {
					break
				}
				end++ // a doubled quote is an escaped quote
			}
			out = append(out, token{quoted, s[i+1 : end-1]})
			i = end
		case c == '[':
			n := strings.IndexByte(s[i:], ']')
			if n < 0 {
				return nil, refuse("unterminated bracket")
			}
			out = append(out, token{quoted, s[i+1 : i+n]})
			i += n + 1
		case c == '$' || c == '@' || c == ':' || c == '#':
			end := i + 1
			for end < len(s) && (isWord(s[end]) || s[end] == ':') {
				end++
			}
			// $name(...) may hold quotes and semicolons as part of the name.
			if end < len(s) && s[end] == '(' {
				return nil, refuse("parameter name with parentheses")
			}
			out = append(out, token{symbol, s[i:end]})
			i = end
		case isWord(c):
			end := i + 1
			for end < len(s) && isWord(s[end]) {
				end++
			}
			out = append(out, token{word, s[i:end]})
			i = end
		case c < ' ' || c == 0x7f || c == '\\':
			return nil, refuse("unexpected character")
		default:
			out = append(out, token{symbol, s[i : i+1]})
			i++
		}
	}
	return out, nil
}

func isWord(c byte) bool {
	return c == '_' || c == '$' || c >= 0x80 ||
		'0' <= c && c <= '9' || 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z'
}
