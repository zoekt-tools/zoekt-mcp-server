package tools

import (
	"strings"
	"testing"

	scippb "github.com/scip-code/scip/bindings/go/scip"

	scipstore "github.com/zoekt-tools/zoekt-mcp-server/internal/scip"
)

func TestSliceLineRange(t *testing.T) {
	t.Parallel()

	const (
		utf8Enc  = scippb.PositionEncoding_UTF8CodeUnitOffsetFromLineStart
		utf16Enc = scippb.PositionEncoding_UTF16CodeUnitOffsetFromLineStart
		utf32Enc = scippb.PositionEncoding_UTF32CodeUnitOffsetFromLineStart
	)

	tests := []struct {
		name     string
		line     string
		startCol int32
		endCol   int32
		enc      scippb.PositionEncoding
		want     string
		wantOK   bool
	}{
		{
			name:     "utf-8 ascii",
			line:     "func Hello()",
			startCol: 5,
			endCol:   10,
			enc:      utf8Enc,
			want:     "Hello",
			wantOK:   true,
		},
		{
			name:     "utf-8 out of bounds",
			line:     "abc",
			startCol: 0,
			endCol:   4,
			enc:      utf8Enc,
			wantOK:   false,
		},
		{
			name:     "utf-16 after surrogate pair",
			line:     `"😀" + localName`,
			startCol: 7,
			endCol:   16,
			enc:      utf16Enc,
			want:     "localName",
			wantOK:   true,
		},
		{
			name:     "utf-16 exact surrogate pair",
			line:     "😀a",
			startCol: 0,
			endCol:   2,
			enc:      utf16Enc,
			want:     "😀",
			wantOK:   true,
		},
		{
			name:     "utf-16 mid surrogate pair start rejected",
			line:     "😀a",
			startCol: 1,
			endCol:   3,
			enc:      utf16Enc,
			wantOK:   false,
		},
		{
			name:     "utf-16 mid surrogate pair end rejected",
			line:     "😀a",
			startCol: 0,
			endCol:   1,
			enc:      utf16Enc,
			wantOK:   false,
		},
		{
			name:     "utf-32 after non-bmp rune",
			line:     `"😀" + localName`,
			startCol: 6,
			endCol:   15,
			enc:      utf32Enc,
			want:     "localName",
			wantOK:   true,
		},
		{
			name:     "utf-32 end of line",
			line:     "😀a",
			startCol: 1,
			endCol:   2,
			enc:      utf32Enc,
			want:     "a",
			wantOK:   true,
		},
		{
			name:     "utf-32 out of bounds",
			line:     "😀a",
			startCol: 0,
			endCol:   3,
			enc:      utf32Enc,
			wantOK:   false,
		},
		{
			name:     "negative start col",
			line:     "hello",
			startCol: -1,
			endCol:   3,
			enc:      utf16Enc,
			wantOK:   false,
		},
		{
			name:     "inverted cols",
			line:     "hello",
			startCol: 4,
			endCol:   2,
			enc:      utf32Enc,
			wantOK:   false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, ok := sliceLineRange(tc.line, tc.startCol, tc.endCol, tc.enc)
			if ok != tc.wantOK || got != tc.want {
				t.Errorf("sliceLineRange(%q, %d, %d, %v) = (%q, %v), want (%q, %v)",
					tc.line, tc.startCol, tc.endCol, tc.enc, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

func TestDefSnippetWindow(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		def        scipstore.Definition
		totalLines int
		wantStart  int
		wantEnd    int
	}{
		{
			name:       "zero total lines guard",
			def:        scipstore.Definition{Range: scipstore.Range{StartLine: 0}, EnclosingStart: 0, EnclosingEnd: 5},
			totalLines: 0,
			wantStart:  0,
			wantEnd:    -1,
		},
		{
			name:       "negative total lines guard",
			def:        scipstore.Definition{Range: scipstore.Range{StartLine: 0}, EnclosingStart: -1, EnclosingEnd: -1},
			totalLines: -3,
			wantStart:  0,
			wantEnd:    -1,
		},
		{
			name:       "enclosing range capped at 20 lines",
			def:        scipstore.Definition{Range: scipstore.Range{StartLine: 5}, EnclosingStart: 5, EnclosingEnd: 50},
			totalLines: 100,
			wantStart:  5,
			wantEnd:    24,
		},
		{
			name:       "enclosing range not containing def line falls back",
			def:        scipstore.Definition{Range: scipstore.Range{StartLine: 30}, EnclosingStart: 2, EnclosingEnd: 10},
			totalLines: 50,
			wantStart:  29,
			wantEnd:    32,
		},
		{
			name:       "no enclosing range clamped to bounds",
			def:        scipstore.Definition{Range: scipstore.Range{StartLine: 0}, EnclosingStart: -1, EnclosingEnd: -1},
			totalLines: 2,
			wantStart:  0,
			wantEnd:    1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gotStart, gotEnd := defSnippetWindow(tc.def, tc.totalLines)
			if gotStart != tc.wantStart || gotEnd != tc.wantEnd {
				t.Errorf("defSnippetWindow(%+v, %d) = (%d, %d), want (%d, %d)",
					tc.def, tc.totalLines, gotStart, gotEnd, tc.wantStart, tc.wantEnd)
			}
		})
	}
}

func TestRenderNoDefinitionTruncated(t *testing.T) {
	t.Parallel()

	longDoc := strings.Repeat("documentation line for external symbol\n", 40)
	groups := []defGroup{{
		rawSymbol: "scip-go gomod stdlib go1.27 fmt/Println().",
		externalDoc: &scipstore.SymbolDoc{
			Signature:     "func Println(a ...any) (n int, err error)",
			Documentation: longDoc,
		},
	}}

	tight := defaultLimits
	tight.OutputBytes = headerFooterBytes + 128
	gotTrunc := renderNoDefinition("Println", groups, tight)
	if !gotTrunc.facts.Truncated {
		t.Errorf("expected Facts.Truncated=true when external docs exceed OutputBytes; text=%q", gotTrunc.text)
	}

	gotFull := renderNoDefinition("Println", groups, defaultLimits)
	if gotFull.facts.Truncated {
		t.Errorf("expected Facts.Truncated=false when external docs fit OutputBytes")
	}
}
