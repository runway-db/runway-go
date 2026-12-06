package csvload

import (
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
)

func readAll(t *testing.T, in string, delim, quote rune) [][]Field {
	t.Helper()
	r := NewReader(strings.NewReader(in), delim, quote)
	var out [][]Field
	for {
		rec, err := r.Read()
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatalf("Read: %v", err)
		}
		out = append(out, rec)
	}
}

func u(s string) Field { return Field{Value: s} }
func q(s string) Field { return Field{Value: s, Quoted: true} }

func TestRead(t *testing.T) {
	cases := []struct {
		name, in string
		want     [][]Field
	}{
		{"simple", "a,b\nc,d\n", [][]Field{{u("a"), u("b")}, {u("c"), u("d")}}},
		{"no trailing newline", "a,b", [][]Field{{u("a"), u("b")}}},
		{"crlf", "a,b\r\nc,d\r\n", [][]Field{{u("a"), u("b")}, {u("c"), u("d")}}},
		{"empty vs quoted empty", `,"",x` + "\n", [][]Field{{u(""), q(""), u("x")}}},
		{"trailing empty field", "a,\n", [][]Field{{u("a"), u("")}}},
		{"quoted delimiter and newline", "\"a,b\",\"line1\nline2\"\n", [][]Field{{q("a,b"), q("line1\nline2")}}},
		{"doubled quote", `"say ""hi"""` + "\n", [][]Field{{q(`say "hi"`)}}},
		{"quoted at eof", `"x"`, [][]Field{{q("x")}}},
		{"empty line is an empty record", "a\n\nb\n", [][]Field{{u("a")}, {u("")}, {u("b")}}},
		{"utf8", "é,ü\n", [][]Field{{u("é"), u("ü")}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := readAll(t, c.in, ',', '"'); !reflect.DeepEqual(got, c.want) {
				t.Errorf("got %#v\nwant %#v", got, c.want)
			}
		})
	}
}

func TestCustomDelimiterQuote(t *testing.T) {
	got := readAll(t, "'a|b'|c\n", '|', '\'')
	want := [][]Field{{q("a|b"), u("c")}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %#v want %#v", got, want)
	}
}

func TestErrors(t *testing.T) {
	for _, in := range []string{`"unterminated`, `"a"b`, `a"b`} {
		r := NewReader(strings.NewReader(in), ',', '"')
		if _, err := r.Read(); err == nil || errors.Is(err, io.EOF) {
			t.Errorf("%q: want error, got %v", in, err)
		}
	}
}

func TestValues(t *testing.T) {
	got := Values([]Field{u(""), q(""), u("NULL"), u("x")}, "")
	want := []any{nil, "", "NULL", "x"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %#v want %#v", got, want)
	}
	got = Values([]Field{u(""), u("NULL"), q("NULL")}, "NULL")
	want = []any{"", nil, "NULL"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %#v want %#v", got, want)
	}
}

func TestLines(t *testing.T) {
	r := NewReader(strings.NewReader("h1,h2\n\"a\nb\",c\nd,e\n"), ',', '"')
	var starts []int
	for {
		if _, err := r.Read(); err != nil {
			break
		}
		starts = append(starts, r.Line())
	}
	if !reflect.DeepEqual(starts, []int{1, 2, 4}) {
		t.Errorf("record start lines = %v, want [1 2 4]", starts)
	}
	r = NewReader(strings.NewReader("a,b\n\"x\ny\"z,1\n"), ',', '"')
	r.Read()
	_, err := r.Read()
	var perr *ParseError
	if !errors.As(err, &perr) || perr.Line != 3 {
		t.Errorf("got %v, want a ParseError on line 3", err)
	}
}
