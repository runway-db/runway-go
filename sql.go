package runway

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// Quote says how a variable's value is quoted into a statement.
type Quote string

const (
	QuoteIdentifier Quote = "identifier" // psql :"name"
	QuoteLiteral    Quote = "literal"    // psql :'name'
)

// SQLPart is one part of a step's statement: literal text, or a variable.
type SQLPart struct {
	Text  string
	Var   string // set for a variable part
	Quote Quote  // set for a variable part
}

// SQL is a step's statement. In package files it's a string, or an array of
// parts (strings and {"var", "quote"} objects) when it uses run-time
// variables.
type SQL []SQLPart

// UnmarshalJSON accepts both forms.
func (s *SQL) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) > 0 && b[0] == '"' {
		var text string
		if err := json.Unmarshal(b, &text); err != nil {
			return err
		}
		*s = SQL{{Text: text}}
		return nil
	}
	var raw []json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return fmt.Errorf("sql must be a string or an array of parts: %w", err)
	}
	out := make(SQL, 0, len(raw))
	for i, r := range raw {
		var text string
		if err := json.Unmarshal(r, &text); err == nil {
			out = append(out, SQLPart{Text: text})
			continue
		}
		var v struct {
			Var   string `json:"var"`
			Quote Quote  `json:"quote"`
		}
		if err := json.Unmarshal(r, &v); err != nil {
			return fmt.Errorf("sql part %d: %w", i, err)
		}
		if v.Var == "" || (v.Quote != QuoteIdentifier && v.Quote != QuoteLiteral) {
			return fmt.Errorf("sql part %d: want a string or {\"var\", \"quote\": \"identifier\"|\"literal\"}, got %s", i, r)
		}
		out = append(out, SQLPart{Var: v.Var, Quote: v.Quote})
	}
	*s = out
	return nil
}

// MarshalJSON writes a plain string when there are no variables.
func (s SQL) MarshalJSON() ([]byte, error) {
	if len(s) == 1 && s[0].Var == "" {
		return json.Marshal(s[0].Text)
	}
	parts := make([]any, len(s))
	for i, p := range s {
		if p.Var == "" {
			parts[i] = p.Text
		} else {
			parts[i] = map[string]string{"var": p.Var, "quote": string(p.Quote)}
		}
	}
	return json.Marshal(parts)
}

// Vars lists the variables the statement uses.
func (s SQL) Vars() []string {
	var out []string
	for _, p := range s {
		if p.Var != "" {
			out = append(out, p.Var)
		}
	}
	return out
}

// Quoter quotes variable values for one engine.
type Quoter interface {
	QuoteIdentifier(s string) string
	QuoteLiteral(s string) string
}

// Render builds the statement, quoting each variable's value with q.
func (s SQL) Render(values map[string]string, q Quoter) (string, error) {
	if len(s) == 1 && s[0].Var == "" {
		return s[0].Text, nil
	}
	var b strings.Builder
	for _, p := range s {
		if p.Var == "" {
			b.WriteString(p.Text)
			continue
		}
		v, ok := values[p.Var]
		if !ok {
			return "", fmt.Errorf("no value for variable %q", p.Var)
		}
		if p.Quote == QuoteIdentifier {
			b.WriteString(q.QuoteIdentifier(v))
		} else {
			b.WriteString(q.QuoteLiteral(v))
		}
	}
	return b.String(), nil
}

// ANSIQuoter quotes the standard way: "identifier" and 'literal', with the
// quote character doubled. It's right for Postgres and SQLite.
type ANSIQuoter struct{}

func (ANSIQuoter) QuoteIdentifier(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

func (ANSIQuoter) QuoteLiteral(s string) string {
	return `'` + strings.ReplaceAll(s, `'`, `''`) + `'`
}

// Var is a run-time variable declared in package.json.
type Var struct {
	Name    string  `json:"name"`
	Default *string `json:"default"`
}

// resolveVars picks each declared variable's value: from values, else the
// default, else MissingVariable.
func (p *Package) resolveVars(values map[string]string) (map[string]string, error) {
	out := make(map[string]string, len(p.Vars))
	for _, v := range p.Vars {
		if val, ok := values[v.Name]; ok {
			out[v.Name] = val
		} else if v.Default != nil {
			out[v.Name] = *v.Default
		} else {
			return nil, &MissingVariableError{Package: p.Name, Variable: v.Name}
		}
	}
	return out, nil
}
