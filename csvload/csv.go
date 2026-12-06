// Package csvload reads RFC 4180 CSV for copy steps, keeping track of which
// fields were quoted, so a quoted empty field ("" = empty string) can be told
// apart from an unquoted one (the null value = SQL NULL). encoding/csv can't.
//
// It is used by the sqlite driver and is exported for third-party drivers of
// engines without a native CSV bulk path.
package csvload

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strings"
)

// Field is one CSV field.
type Field struct {
	Value  string
	Quoted bool
}

// Reader reads records one at a time.
type Reader struct {
	r     *bufio.Reader
	delim rune
	quote rune
	line  int // current physical line, from 1
	start int // line the last record started on
}

// ParseError is malformed CSV, at the physical line where parsing failed.
type ParseError struct {
	Line int
	Err  error
}

func (e *ParseError) Error() string { return fmt.Sprintf("line %d: %v", e.Line, e.Err) }
func (e *ParseError) Unwrap() error { return e.Err }

// Line returns the physical line (from 1, the header included) that the
// record last returned by Read started on.
func (c *Reader) Line() int { return c.start }

// NewReader returns a Reader using delim and quote.
func NewReader(r io.Reader, delim, quote rune) *Reader {
	return &Reader{r: bufio.NewReader(r), delim: delim, quote: quote, line: 1}
}

// Read returns the next record, or io.EOF when there are no more. A final
// line without a trailing newline is a record; an empty final line is not.
func (c *Reader) Read() ([]Field, error) {
	if _, err := c.r.Peek(1); err != nil {
		return nil, err // io.EOF at a record boundary
	}
	c.start = c.line
	var rec []Field
	for {
		f, end, err := c.field()
		if err != nil {
			return nil, &ParseError{Line: c.line, Err: err}
		}
		rec = append(rec, f)
		if end {
			return rec, nil
		}
	}
}

// field reads one field and reports whether it ended the record.
func (c *Reader) field() (Field, bool, error) {
	var b strings.Builder
	r, _, err := c.r.ReadRune()
	if errors.Is(err, io.EOF) {
		return Field{}, true, nil
	}
	if err != nil {
		return Field{}, false, err
	}
	if r == c.quote {
		for {
			r, _, err := c.r.ReadRune()
			if errors.Is(err, io.EOF) {
				return Field{}, false, errors.New("unterminated quoted field")
			}
			if err != nil {
				return Field{}, false, err
			}
			if r == '\n' {
				c.line++
			}
			if r != c.quote {
				b.WriteRune(r)
				continue
			}
			next, _, err := c.r.ReadRune()
			if errors.Is(err, io.EOF) {
				return Field{Value: b.String(), Quoted: true}, true, nil
			}
			if err != nil {
				return Field{}, false, err
			}
			switch next {
			case c.quote:
				b.WriteRune(c.quote)
			case c.delim:
				return Field{Value: b.String(), Quoted: true}, false, nil
			case '\n':
				c.line++
				return Field{Value: b.String(), Quoted: true}, true, nil
			case '\r':
				if err := c.eatLF(); err != nil {
					return Field{}, false, err
				}
				return Field{Value: b.String(), Quoted: true}, true, nil
			default:
				return Field{}, false, fmt.Errorf("unexpected %q after closing quote", next)
			}
		}
	}
	for {
		switch r {
		case c.delim:
			return Field{Value: b.String()}, false, nil
		case '\n':
			c.line++
			return Field{Value: b.String()}, true, nil
		case '\r':
			if err := c.eatLF(); err != nil {
				return Field{}, false, err
			}
			return Field{Value: b.String()}, true, nil
		case c.quote:
			return Field{}, false, errors.New("quote in unquoted field")
		}
		b.WriteRune(r)
		r, _, err = c.r.ReadRune()
		if errors.Is(err, io.EOF) {
			return Field{Value: b.String()}, true, nil
		}
		if err != nil {
			return Field{}, false, err
		}
	}
}

// eatLF consumes the '\n' of a "\r\n" line ending (a lone '\r' also ends a line).
func (c *Reader) eatLF() error {
	c.line++
	r, _, err := c.r.ReadRune()
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err != nil {
		return err
	}
	if r != '\n' {
		return c.r.UnreadRune()
	}
	return nil
}

// Values converts a record to driver values: nil for an unquoted field equal
// to null, the string otherwise.
func Values(rec []Field, null string) []any {
	out := make([]any, len(rec))
	for i, f := range rec {
		if !f.Quoted && f.Value == null {
			out[i] = nil
		} else {
			out[i] = f.Value
		}
	}
	return out
}
