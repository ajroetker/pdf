package pdf

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"testing"
)

func TestNewDictEncoderBaseAndDifferences(t *testing.T) {
	// BaseEncoding is applied first, then Differences overlaid on top.
	e := newDictEncoder(testValue(dict{
		name("BaseEncoding"): name("WinAnsiEncoding"),
		name("Differences"):  array{int64(65), name("Alpha"), name("Beta")},
	}), Font{})

	// Codes covered by Differences: 65 -> /Alpha, 66 -> /Beta (consecutive names).
	if got := e.Decode("AB"); got != "ΑΒ" {
		t.Fatalf("Decode(AB) = %q, want %q", got, "ΑΒ")
	}
	// Codes not in Differences keep the base encoding: 0x80 is the euro
	// sign in WinAnsiEncoding (and undefined in StandardEncoding).
	if got := e.Decode("\x80"); got != "€" {
		t.Fatalf("Decode(0x80) = %q, want %q (euro from WinAnsi base)", got, "€")
	}
}

func TestNewDictEncoderDifferencesGap(t *testing.T) {
	// A second integer restarts the code counter, leaving a gap untouched.
	e := newDictEncoder(testValue(dict{
		name("BaseEncoding"): name("WinAnsiEncoding"),
		name("Differences"):  array{int64(65), name("Alpha"), int64(67), name("Beta")},
	}), Font{})
	if got := e.Decode("ABC"); got != "ΑBΒ" {
		t.Fatalf("Decode(ABC) = %q, want %q (66 keeps base value)", got, "ΑBΒ")
	}
}

func TestNewDictEncoderOutOfRangeCode(t *testing.T) {
	// Codes outside 0-255 must be ignored without panicking.
	e := newDictEncoder(testValue(dict{
		name("BaseEncoding"): name("WinAnsiEncoding"),
		name("Differences"):  array{int64(300), name("Alpha"), int64(-1), name("Beta"), int64(65), name("Gamma"), int64(1<<32 + 65), name("Alpha")},
	}), Font{})
	if got := e.Decode("A"); got != "Γ" {
		t.Fatalf("Decode(A) = %q, want %q (valid entry after out-of-range ones)", got, "Γ")
	}

	// The code counter must keep advancing past out-of-range codes, so a
	// bad start code doesn't drop later entries that land back in range.
	e2 := newDictEncoder(testValue(dict{
		name("BaseEncoding"): name("WinAnsiEncoding"),
		name("Differences"):  array{int64(-1), name("Alpha"), name("Beta")},
	}), Font{})
	if got := e2.Decode("\x00"); got != "Β" {
		t.Fatalf("Decode(0x00) = %q, want %q (resynced after out-of-range start)", got, "Β")
	}
}

func TestNewDictEncoderNotdef(t *testing.T) {
	// /.notdef must map to noRune, not silently keep the base value.
	e := newDictEncoder(testValue(dict{
		name("BaseEncoding"): name("WinAnsiEncoding"),
		name("Differences"):  array{int64(65), name(".notdef")},
	}), Font{})
	if got := e.Decode("A"); got != string(noRune) {
		t.Fatalf("Decode(A) = %q, want %q (noRune for /.notdef)", got, string(noRune))
	}
}

func TestNewDictEncoderDefaultBaseIsStandard(t *testing.T) {
	// Without BaseEncoding the default is StandardEncoding, where 0x27 is
	// quoteright (U+2019), not the apostrophe of PDFDocEncoding/WinAnsi.
	e := newDictEncoder(testValue(dict{}), Font{})
	if got := e.Decode("'"); got != "’" {
		t.Fatalf("Decode(0x27) = %q, want %q (quoteright in StandardEncoding)", got, "’")
	}
	if got := e.Decode("A"); got != "A" {
		t.Fatalf("Decode(A) = %q, want %q", got, "A")
	}
}

// TestSymbolicFontDifferencesWithoutBaseEncoding covers a symbolic font
// whose Encoding dictionary has Differences but no BaseEncoding. Per PDF
// 32000-1:2008, 9.6.6.1, the implicit base is the font's built-in encoding,
// not StandardEncoding, so codes outside Differences (including 0x80-0x9F,
// which StandardEncoding leaves undefined) keep their raw byte value
// instead of becoming U+FFFD.
func TestSymbolicFontDifferencesWithoutBaseEncoding(t *testing.T) {
	font := func(flags int64) *Font {
		return &Font{V: testValue(dict{
			name("Type"):           name("Font"),
			name("Subtype"):        name("TrueType"),
			name("BaseFont"):       name("ABCDEF+Wingdings"),
			name("FontDescriptor"): dict{name("Flags"): flags},
			name("Encoding"): dict{
				name("Differences"): array{int64(65), name("Alpha")},
			},
		})}
	}

	if got, want := font(4).Encoder().Decode("A'\x80\x92\x9f"), "Α'\u0080\u0092\u009f"; got != want {
		t.Fatalf("symbolic Decode = %q, want %q (Differences, then raw bytes)", got, want)
	}

	// The same font flagged nonsymbolic uses StandardEncoding as its base.
	if got, want := font(32).Encoder().Decode("A'\x80"), "Α’"+string(noRune); got != want {
		t.Fatalf("nonsymbolic Decode = %q, want %q (StandardEncoding base)", got, want)
	}

	// An explicit BaseEncoding is honored even for symbolic fonts.
	symbolic := font(4)
	e := newDictEncoder(testValue(dict{
		name("BaseEncoding"): name("WinAnsiEncoding"),
	}), *symbolic)
	if got := e.Decode("\x80"); got != "€" {
		t.Fatalf("Decode(0x80) = %q, want %q (explicit WinAnsi base)", got, "€")
	}

	// An explicit /StandardEncoding base (written by some producers though
	// not a spec-allowed BaseEncoding value) is honored too, rather than
	// treated as absent.
	e = newDictEncoder(testValue(dict{
		name("BaseEncoding"): name("StandardEncoding"),
	}), *symbolic)
	if got := e.Decode("'"); got != "’" {
		t.Fatalf("Decode(0x27) = %q, want %q (explicit StandardEncoding base)", got, "’")
	}
}

func TestFontIsSymbolic(t *testing.T) {
	tests := []struct {
		name string
		font dict
		want bool
	}{
		{"symbolic flag", dict{name("FontDescriptor"): dict{name("Flags"): int64(4)}}, true},
		{"real symbolic flag", dict{name("FontDescriptor"): dict{name("Flags"): 4.0}}, true},
		{"real flags override name", dict{name("BaseFont"): name("Symbol"), name("FontDescriptor"): dict{name("Flags"): 32.0}}, false},
		{"fractional flags", dict{name("FontDescriptor"): dict{name("Flags"): 4.5}}, false},
		{"nonsymbolic flag", dict{name("FontDescriptor"): dict{name("Flags"): int64(32)}}, false},
		{"both flags", dict{name("FontDescriptor"): dict{name("Flags"): int64(36)}}, false},
		{"no flags", dict{name("FontDescriptor"): dict{name("Flags"): int64(0)}}, false},
		{"flags win over name", dict{name("BaseFont"): name("Symbol"), name("FontDescriptor"): dict{name("Flags"): int64(32)}}, false},
		{"standard Symbol", dict{name("BaseFont"): name("Symbol")}, true},
		{"subset ZapfDingbats", dict{name("BaseFont"): name("ABCDEF+ZapfDingbats")}, true},
		{"Helvetica", dict{name("BaseFont"): name("Helvetica")}, false},
	}
	for _, tt := range tests {
		if got := (Font{V: testValue(tt.font)}).isSymbolic(); got != tt.want {
			t.Errorf("%s: isSymbolic() = %v, want %v", tt.name, got, tt.want)
		}
	}
}

// TestEncoderFallbacksWithoutToUnicode pins down how fonts without a
// ToUnicode CMap are decoded, for font kinds the BaseEncoding/symbolic
// changes could affect.
func TestEncoderFallbacksWithoutToUnicode(t *testing.T) {
	tests := []struct {
		name string
		font dict
		raw  string
		want string
	}{
		{
			name: "Type0 Identity-H with a trailing half CID",
			font: dict{
				name("Subtype"):  name("Type0"),
				name("Encoding"): name("Identity-H"),
			},
			raw:  "\x00\x24\x00\x83\xff",
			want: "\ufffd\ufffd\ufffd",
		},
		{
			name: "Type3 Differences only",
			font: dict{
				name("Subtype"): name("Type3"),
				name("Encoding"): dict{
					name("Differences"): array{int64(1), name("zero"), name("one"), int64(128), name("custom")},
				},
			},
			raw:  "\x01\x02'\x60\x80\x92",
			want: "01'\x60\u0080\u0092",
		},
		{
			name: "Type3 explicit base",
			font: dict{
				name("Subtype"): name("Type3"),
				name("Encoding"): dict{
					name("BaseEncoding"): name("WinAnsiEncoding"),
					name("Differences"):  array{int64(65), name("Alpha")},
				},
			},
			raw:  "A\x80",
			want: "Α€",
		},
		{
			// A TrueType font with no Encoding entry uses its built-in
			// (cmap) encoding, which we can't read; it decodes as
			// PDFDocEncoding, as before this change. isSymbolic is not
			// consulted on this path, so the font's flags don't matter.
			name: "TrueType without Encoding",
			font: dict{
				name("Subtype"):  name("TrueType"),
				name("BaseFont"): name("Wingdings-Regular"),
			},
			raw:  "Ab",
			want: "Ab",
		},
	}
	for _, tt := range tests {
		f := &Font{V: testValue(tt.font)}
		if got := f.Encoder().Decode(tt.raw); got != tt.want {
			t.Errorf("%s: Decode(%q) = %q, want %q", tt.name, tt.raw, got, tt.want)
		}
	}
}

func TestPartialToUnicode(t *testing.T) {
	const (
		winAnsi  = "/Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding"
		identity = "/Subtype /Type0 /Encoding /Identity-H"
		single   = "1 begincodespacerange <00> <FF> endcodespacerange\n"
		double   = "1 begincodespacerange <0000> <FFFF> endcodespacerange\n"
		ligature = "1 beginbfchar <01> <00660069> endbfchar"
	)
	for _, tt := range []struct {
		name, font, cmap, raw, want string
	}{
		{"ligature", winAnsi, single + ligature, "\x01nd", "find"},
		{"narrow codespace", winAnsi, "1 begincodespacerange <01> <01> endcodespacerange\n" + ligature, "a\x01nd\x80", "afind€"},
		{"dictionary", "/Subtype /Type1 /Encoding << /BaseEncoding /WinAnsiEncoding /Differences [65 /Alpha /Beta] >>",
			single + "1 beginbfrange <42> <43> <0058> endbfrange", "ABC\x92", "ΑXY’"},
		{"Type3", "/Subtype /Type3 /Encoding << /Differences [65 /custom /Beta] >>",
			single + "1 beginbfchar <41> <D55C> endbfchar", "AB'", "한Β'"},
		{"real flags", "/Subtype /TrueType /FontDescriptor << /Flags 4.0 >> /Encoding << /Differences [65 /Alpha] >>",
			single + ligature, "A\x01\x80", "Αfi\u0080"},
		{"MacRoman", "/Encoding /MacRomanEncoding", single + ligature, "\x80\x01", "Äfi"},
		{"explicit StandardEncoding", "/Encoding /StandardEncoding", single + ligature, "'\x01", "’fi"},
		{"PDFDoc default", "/Subtype /TrueType", single + ligature, "\x01\xa0", "fi€"},
		{"explicit replacement", winAnsi, single + "2 beginbfchar <41> <fffd> <42> null endbfchar", "ABC", "\ufffd\ufffdC"},
		{"empty and malformed mappings still win", winAnsi,
			single + "2 beginbfchar <41> <> <42> <004100> endbfchar\n2 beginbfrange <43> <44> <004100> <45> <46> [<005A00>] endbfrange",
			"ABCDEFG", "\ufffd\ufffd\ufffd\ufffd\ufffdG"},
		{"Identity-H", identity, double + "1 beginbfchar <0001> <0041> endbfchar", "\x00\x83\x00\x01\x00\x24\x00", "\ufffdA\ufffd\ufffd"},
		{"Identity-H narrow codespace", identity, "1 begincodespacerange <0001> <0001> endcodespacerange\n1 beginbfchar <0001> <0041> endbfchar",
			"\x00\x00\x01\x20\x00\x01", "\ufffd\ufffdA"},
		{"UCS2 narrow codespace", "/Encoding /UniGB-UCS2-H", "1 begincodespacerange <4100> <4100> endcodespacerange\n1 beginbfchar <4100> <0058> endbfchar",
			"\x00A\x00BA\x00", "ABX"},
		{"GBK narrow codespace", "/Encoding /GBK-EUC-V", "1 begincodespacerange <a8d3> <a8d3> endcodespacerange\n1 beginbfchar <a8d3> <0058> endbfchar",
			"\xcd\xa8\xd3\xc3\xa8\xd3", "通用X"},
		{"GBK mixed ASCII and double-byte", "/Encoding /GBK-EUC-H",
			double + "1 beginbfchar <cda8> <0058> endbfchar", "a\xcd\xa8\xd3\xc3", "aX用"},
		{"GBK trail byte is not a code", "/Encoding /GBK-EUC-H",
			single + "1 beginbfchar <a8> <0058> endbfchar", "\xcd\xa8", "通"},
		{"UCS2 trailing byte", "/Encoding /UniGB-UCS2-H",
			double + "1 beginbfchar <0001> <0041> endbfchar", "\x00\x01\x6c\x5f\x00", "A江\ufffd"},
		{"unmapped multibyte", winAnsi, double + "1 beginbfchar <0001> <0041> endbfchar", "\x00\x01\x41\x42", "A\ufffd"},
		{"malformed Identity-H", identity, double + "endbfchar", "\x00\x24\x00\x92", "\ufffd\ufffd"},
		{"UCS2", "/Encoding /UniGB-UCS2-H", double + "1 beginbfchar <0001> <0041> endbfchar", "\x00\x01\x6c\x5f", "A江"},
		{"GBK", "/Encoding /GBK-EUC-H", double + "1 beginbfchar <0001> <0041> endbfchar", "\x00\x01\xcd\xa8\xd3\xc3", "A通用"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			data := fontPDF(tt.font, fmt.Sprintf("<%X>", tt.raw), "begincmap\n"+tt.cmap+"\nendcmap")
			page := openPDF(t, data).Page(1)
			font := page.Font("F1")
			if got := font.Encoder().Decode(tt.raw); got != tt.want {
				t.Errorf("Decode(%x) = %q, want %q", tt.raw, got, tt.want)
			}
			text, err := page.GetPlainText(nil)
			if err != nil {
				t.Fatal(err)
			}
			if text != "\n"+tt.want {
				t.Errorf("GetPlainText() = %q, want %q", text, "\n"+tt.want)
			}
			var styled strings.Builder
			for _, item := range page.Content().Text {
				styled.WriteString(item.S)
			}
			if styled.String() != tt.want {
				t.Errorf("Content() text = %q, want %q", styled.String(), tt.want)
			}
		})
	}
}

func TestCmapRanges(t *testing.T) {
	const single = "1 begincodespacerange <00> <ff> endcodespacerange\n"
	for _, tc := range []struct{ name, cmap, raw, want string }{
		{"mixed widths and gaps", "2 begincodespacerange <00> <7f> <8000> <ffff> endcodespacerange\n" +
			"3 beginbfrange <8000> <8001> [<0041> <0042>] <30> <31> <0058> <40> <41> <005a> endbfrange\n" +
			"1 beginbfchar <40> <00660069> endbfchar", "01@\x80\x00\x80\x01\x80\x02!", "XYfiAB\ufffd\ufffd"},
		{"overlap keeps first match", single + "2 beginbfrange <41> <45> <0061> <42> <43> <0058> endbfrange", "ABCDE", "aXYde"},
		{"array offset exceeds one byte", "1 begincodespacerange <0000> <ffff> endcodespacerange\n" +
			"1 beginbfrange <0100> <0200> [<0041>] endbfrange", "\x01\x00\x02\x00", "A\ufffd"},
		{"four byte range", "1 begincodespacerange <00000000> <ffffffff> endcodespacerange\n" +
			"1 beginbfrange <00000000> <ffffffff> <0041> endbfrange", "\xff\xff\xff\xff", "@"},
		{"surrogate pair", single + "1 beginbfrange <41> <42> <d83dde00> endbfrange", "AB", "😀😁"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := readCmap(rawStream(tc.cmap))
			if m == nil {
				t.Fatal("failed to parse CMap")
			}
			if got := m.Decode(tc.raw); got != tc.want {
				t.Errorf("Decode(%x) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestIdentityHLineBreaks(t *testing.T) {
	// Line breaks synthesized by the extractor are already Unicode.
	data := fontPDF("/Subtype /Type0 /Encoding /Identity-H", "[<0083>] TJ T* <0084>", "")
	page := openPDF(t, data).Page(1)
	if text, err := page.GetPlainText(nil); err != nil || text != "\n\ufffd\n\ufffd" {
		t.Errorf("GetPlainText() = %q, %v", text, err)
	}
	var text strings.Builder
	for _, item := range page.Content().Text {
		text.WriteString(item.S)
	}
	if got := text.String(); got != "\ufffd\n\ufffd" {
		t.Errorf("Content text = %q", got)
	}
}

func TestCmapSectionCounts(t *testing.T) {
	const space = "1 begincodespacerange <00> <ff> endcodespacerange\n"
	for _, tc := range []struct {
		name, content, want string
	}{
		{"overstated counts", "begincmap\n2 begincodespacerange <00> <ff> endcodespacerange\n" +
			"100 beginbfchar <41> <0058> <42> <0059> endbfchar\n" +
			"9223372036854775807 beginbfrange <43> <44> <005a> endbfrange\nendcmap", "XYZ["},
		{"incomplete trailing entry", space + "3 beginbfchar <41> <0058> <42> <0059> <43> endbfchar", "XY\ufffd\ufffd"},
		{"negative", space + "-1 beginbfchar <41> <0058> endbfchar", ""},
		{"stack below base", "begincmap\n" + space + "1 beginbfchar pop endbfchar\n1 beginbfchar <41> <0058> endbfchar", ""},
		{"nested", space + "2 beginbfchar 1 beginbfchar <41> <0058> endbfchar", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := readCmap(rawStream(tc.content))
			if tc.want == "" {
				if m != nil {
					t.Fatal("accepted a broken section")
				}
				return
			}
			if m == nil {
				t.Fatal("lost complete entries")
			}
			if got := m.Decode("ABCD"); got != tc.want {
				t.Errorf("Decode = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestToUnicodePrecedence verifies that a font's /ToUnicode CMap takes
// precedence over its /Encoding entry (PDF 32000-1:2008, section 9.10.2):
// the CMap remaps 'A' to 'Z' while /Encoding is WinAnsiEncoding, so
// extraction must yield "Z".
func TestToUnicodePrecedence(t *testing.T) {
	toUnicode := "/CIDInit /ProcSet findresource begin\n" +
		"12 dict begin\n" +
		"begincmap\n" +
		"/CMapName /Test-UCS def\n" +
		"1 begincodespacerange\n<00> <FF>\nendcodespacerange\n" +
		"1 beginbfchar\n<41> <005A>\nendbfchar\n" +
		"endcmap\n" +
		"CMapName currentdict /CMap defineresource pop\n" +
		"end end"

	pdfData := simpleFontPDF(toUnicode)
	reader, err := NewReader(bytes.NewReader(pdfData), int64(len(pdfData)))
	if err != nil {
		t.Fatal(err)
	}
	text, err := reader.Page(1).GetPlainText(nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(text); got != "Z" {
		t.Fatalf("text = %q, want %q (ToUnicode must win over /Encoding)", got, "Z")
	}
}

// TestMalformedToUnicodeFallsBackToEncoding verifies that a ToUnicode CMap
// with a structural error (endbfchar without beginbfchar) does not panic and
// extraction falls back to the font's /Encoding.
func TestMalformedToUnicodeFallsBackToEncoding(t *testing.T) {
	toUnicode := "begincmap\n" +
		"1 begincodespacerange\n<00> <FF>\nendcodespacerange\n" +
		"endbfchar\n" +
		"endcmap"

	pdfData := simpleFontPDF(toUnicode)
	reader, err := NewReader(bytes.NewReader(pdfData), int64(len(pdfData)))
	if err != nil {
		t.Fatal(err)
	}
	text, err := reader.Page(1).GetPlainText(nil)
	if err != nil {
		t.Fatalf("GetPlainText returned an error (want fallback to /Encoding): %v", err)
	}
	if got := strings.TrimSpace(text); got != "A" {
		t.Fatalf("text = %q, want %q (WinAnsi fallback)", got, "A")
	}
}

// TestOversizedCodespaceRangeDoesNotPanic verifies that a ToUnicode CMap
// declaring a codespace range wider than 4 bytes (the maximum the cmap
// decoder supports) is rejected cleanly instead of panicking with an
// index-out-of-range on the space table.
func TestOversizedCodespaceRangeDoesNotPanic(t *testing.T) {
	toUnicode := "begincmap\n" +
		"1 begincodespacerange\n<0000000000> <FFFFFFFFFF>\nendcodespacerange\n" +
		"1 beginbfchar\n<41> <005A>\nendbfchar\n" +
		"endcmap"

	pdfData := simpleFontPDF(toUnicode)
	reader, err := NewReader(bytes.NewReader(pdfData), int64(len(pdfData)))
	if err != nil {
		t.Fatal(err)
	}
	text, err := reader.Page(1).GetPlainText(nil)
	if err != nil {
		t.Fatalf("GetPlainText returned an error (want fallback to /Encoding): %v", err)
	}
	if got := strings.TrimSpace(text); got != "A" {
		t.Fatalf("text = %q, want %q (WinAnsi fallback)", got, "A")
	}
}

// TestTruncatedToUnicodeFallsBackToEncoding verifies that a ToUnicode CMap
// cut off inside a beginbfchar section is treated as unparseable, so
// extraction falls back to /Encoding instead of decoding every code to the
// replacement character.
func TestTruncatedToUnicodeFallsBackToEncoding(t *testing.T) {
	toUnicode := "begincmap\n" +
		"1 begincodespacerange\n<00> <FF>\nendcodespacerange\n" +
		"1 beginbfchar\n<41> <005A>"

	pdfData := simpleFontPDF(toUnicode)
	reader, err := NewReader(bytes.NewReader(pdfData), int64(len(pdfData)))
	if err != nil {
		t.Fatal(err)
	}
	text, err := reader.Page(1).GetPlainText(nil)
	if err != nil {
		t.Fatalf("GetPlainText returned an error (want fallback to /Encoding): %v", err)
	}
	if got := strings.TrimSpace(text); got != "A" {
		t.Fatalf("text = %q, want %q (WinAnsi fallback)", got, "A")
	}
}

// A large count with no operands must leave the CMap empty.
func TestHugeCMapCountWithoutEntries(t *testing.T) {
	toUnicode := "begincmap\n" +
		"1 begincodespacerange\n<00> <FF>\nendcodespacerange\n" +
		"9223372036854775807 beginbfchar\nendbfchar\n" +
		"endcmap"

	pdfData := simpleFontPDF(toUnicode)
	reader, err := NewReader(bytes.NewReader(pdfData), int64(len(pdfData)))
	if err != nil {
		t.Fatal(err)
	}
	text, err := reader.Page(1).GetPlainText(nil)
	if err != nil {
		t.Fatalf("GetPlainText returned an error (want fallback to /Encoding): %v", err)
	}
	if got := strings.TrimSpace(text); got != "A" {
		t.Fatalf("text = %q, want %q (WinAnsi fallback)", got, "A")
	}
}

// TestMismatchedCMapSectionsRejected verifies that an end operator of the
// wrong kind (beginbfchar closed by endbfrange) is treated as a parse
// failure rather than a matched section.
func TestMismatchedCMapSectionsRejected(t *testing.T) {
	toUnicode := "begincmap\n" +
		"1 begincodespacerange\n<00> <FF>\nendcodespacerange\n" +
		"1 beginbfchar\n<41> <005A>\nendbfrange\n" +
		"endcmap"

	pdfData := simpleFontPDF(toUnicode)
	reader, err := NewReader(bytes.NewReader(pdfData), int64(len(pdfData)))
	if err != nil {
		t.Fatal(err)
	}
	text, err := reader.Page(1).GetPlainText(nil)
	if err != nil {
		t.Fatalf("GetPlainText returned an error (want fallback to /Encoding): %v", err)
	}
	if got := strings.TrimSpace(text); got != "A" {
		t.Fatalf("text = %q, want %q (WinAnsi fallback)", got, "A")
	}
}

// TestNoCodespaceFallsBackToEncoding verifies that a CMap with mappings but
// no codespace range is rejected: without a codespace no code can ever
// match, so everything would decode to the replacement character.
func TestNoCodespaceFallsBackToEncoding(t *testing.T) {
	toUnicode := "begincmap\n" +
		"1 beginbfchar\n<41> <005A>\nendbfchar\n" +
		"endcmap"

	pdfData := simpleFontPDF(toUnicode)
	reader, err := NewReader(bytes.NewReader(pdfData), int64(len(pdfData)))
	if err != nil {
		t.Fatal(err)
	}
	text, err := reader.Page(1).GetPlainText(nil)
	if err != nil {
		t.Fatalf("GetPlainText returned an error (want fallback to /Encoding): %v", err)
	}
	if got := strings.TrimSpace(text); got != "A" {
		t.Fatalf("text = %q, want %q (WinAnsi fallback)", got, "A")
	}
}

// TestInterpreterPanicFallsBackToEncoding verifies that PostScript-level
// panics inside Interpret (here an unmatched "end") are contained at the
// readCmap boundary so extraction falls back to /Encoding.
func TestInterpreterPanicFallsBackToEncoding(t *testing.T) {
	toUnicode := "begincmap\n" +
		"1 begincodespacerange\n<00> <FF>\nendcodespacerange\n" +
		"1 beginbfchar\n<41> <005A>\nendbfchar\n" +
		"endcmap\nend"

	pdfData := simpleFontPDF(toUnicode)
	reader, err := NewReader(bytes.NewReader(pdfData), int64(len(pdfData)))
	if err != nil {
		t.Fatal(err)
	}
	text, err := reader.Page(1).GetPlainText(nil)
	if err != nil {
		t.Fatalf("GetPlainText returned an error (want fallback to /Encoding): %v", err)
	}
	if got := strings.TrimSpace(text); got != "A" {
		t.Fatalf("text = %q, want %q (WinAnsi fallback)", got, "A")
	}
}

// TestMissingSectionOperandRejected verifies that the entry-count check
// only counts operands pushed since the section began: a bfchar entry
// missing its source operand must not pass validation by borrowing
// unrelated values (like the dict begincmap pushes) from the stack.
func TestMissingSectionOperandRejected(t *testing.T) {
	toUnicode := "begincmap\n" +
		"1 begincodespacerange\n<00> <FF>\nendcodespacerange\n" +
		"1 beginbfchar\n<005A>\nendbfchar\n" +
		"endcmap"

	pdfData := simpleFontPDF(toUnicode)
	reader, err := NewReader(bytes.NewReader(pdfData), int64(len(pdfData)))
	if err != nil {
		t.Fatal(err)
	}
	text, err := reader.Page(1).GetPlainText(nil)
	if err != nil {
		t.Fatalf("GetPlainText returned an error (want fallback to /Encoding): %v", err)
	}
	if got := strings.TrimSpace(text); got != "A" {
		t.Fatalf("text = %q, want %q (WinAnsi fallback)", got, "A")
	}
}

func TestCmapDestination(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{"", ""},
		{"Z", "\ufffd"},
		{"\x00AZ", "\ufffd"},
		{"\x00f\x00i", "fi"},
		{"\xd8\x3d\xde\x00", "😀"},
		{"\xd8\x3d", "\ufffd"},
	} {
		if got := cmapDestination(tc.raw); got != tc.want {
			t.Errorf("cmapDestination(%x) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func TestCmapDecodeEmptyBFRangeDst(t *testing.T) {
	// An empty bfrange destination string has no last byte to scale; it
	// must decode to noRune instead of panicking on b[len(b)-1].
	m := &cmap{
		bfrange: []bfrange{{lo: "\x00", hi: "\xff", dst: testValue("")}},
	}
	m.space[0] = []byteRange{{low: "\x00", high: "\xff"}}
	if got := m.Decode("\x01"); got != string(noRune) {
		t.Fatalf("Decode(0x01) = %q, want %q", got, string(noRune))
	}
}

// simpleFontPDF builds a one-page PDF with a single Type1 font using
// /Encoding /WinAnsiEncoding and the given /ToUnicode stream, whose page
// draws the single character "A".
func simpleFontPDF(toUnicode string) []byte {
	return fontPDF("/Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding", "(A)", toUnicode)
}

// fontPDF builds a one-page PDF whose page shows the string operand text
// in a single font with the given dictionary entries and /ToUnicode stream.
func fontPDF(fontEntries, text, toUnicode string) []byte {
	return fontTestPDF(
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 200] /Resources << /Font << /F1 6 0 R >> >> /Contents 4 0 R >>",
		fontTestStream("BT /F1 12 Tf "+text+" Tj ET"),
		fontTestStream(toUnicode),
		"<< /Type /Font "+fontEntries+" /ToUnicode 5 0 R >>",
	)
}

func fontTestStream(content string) string {
	return fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(content), content)
}

func fontTestPDF(objects ...string) []byte {
	var pdf bytes.Buffer
	pdf.WriteString("%PDF-1.4\n")
	offsets := make([]int, len(objects))
	for i, body := range objects {
		offsets[i] = pdf.Len()
		fmt.Fprintf(&pdf, "%d 0 obj\n%s\nendobj\n", i+1, body)
	}
	xrefOffset := pdf.Len()
	fmt.Fprintf(&pdf, "xref\n0 %d\n0000000000 65535 f \n", len(objects)+1)
	for _, offset := range offsets {
		fmt.Fprintf(&pdf, "%010d 00000 n \n", offset)
	}
	fmt.Fprintf(&pdf, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, xrefOffset)
	return pdf.Bytes()
}

func TestFontResourceScope(t *testing.T) {
	data := fontTestPDF(
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R 4 0 R] /Count 2 >>",
		"<< /Type /Page /Parent 2 0 R /Resources << /Font << /F1 5 0 R /F2 6 0 R >> >> /Contents 7 0 R >>",
		"<< /Type /Page /Parent 2 0 R /Resources << /Font << /F1 6 0 R /F2 5 0 R >> >> /Contents 7 0 R >>",
		"<< /Type /Font /Subtype /Type1 /Encoding /WinAnsiEncoding /ToUnicode 8 0 R >>",
		"<< /Type /Font /Subtype /Type1 /Encoding /MacRomanEncoding >>",
		fontTestStream("BT /F1 12 Tf (A) Tj ET q BT /F2 12 Tf (A) Tj ET Q BT (A) Tj ET"),
		fontTestStream("1 begincodespacerange <00> <ff> endcodespacerange 1 beginbfchar <41> <005A> endbfchar"),
	)
	r := openPDF(t, data)
	rd, err := r.GetPlainText()
	if err != nil {
		t.Fatal(err)
	}
	if text, err := io.ReadAll(rd); err != nil || string(text) != "\nZ\nA\nZ\nA\nZ\nA" {
		t.Errorf("GetPlainText() = %q, %v", text, err)
	}
	for i, want := range []string{"ZAZ", "AZA"} {
		p := r.Page(i + 1)
		var text strings.Builder
		for _, item := range p.Content().Text {
			text.WriteString(item.S)
		}
		if got := text.String(); got != want {
			t.Errorf("page %d Content = %q, want %q", i+1, got, want)
		}
		rows, err := p.GetTextByRow()
		if err != nil || len(rows) != 1 || len(rows[0].Content) != 3 || rows[0].Content[2].S != want[2:] {
			t.Errorf("page %d row has the wrong restored font: %v, %v", i+1, rows, err)
		}
	}
}

func TestCmapDoubleQuoteOperator(t *testing.T) {
	data := fontPDF("/Encoding /WinAnsiEncoding", "0 0 <016e64> \" (.)",
		"1 begincodespacerange <00> <ff> endcodespacerange 1 beginbfchar <01> <00660069> endbfchar")
	p := openPDF(t, data).Page(1)
	if text, err := p.GetPlainText(nil); err != nil || text != "\nfind." {
		t.Errorf("GetPlainText = %q, %v", text, err)
	}
	if rows, err := p.GetTextByRow(); err != nil || len(rows) != 1 || len(rows[0].Content) != 2 || rows[0].Content[0].S != "find" {
		t.Errorf("GetTextByRow = %v, %v", rows, err)
	}
}

func TestCmapGlyphPositions(t *testing.T) {
	data := fontPDF("/Subtype /Type1 /Encoding /WinAnsiEncoding /FirstChar 65 /LastChar 68 /Widths [500 250 750 500]",
		"(ABCD)", "1 begincodespacerange <00> <ff> endcodespacerange 2 beginbfchar <41> <00660069> <42> <> endbfchar")
	// The ligature and the empty mapping both advance by one source glyph.
	text := openPDF(t, data).Page(1).Content().Text
	if len(text) != 3 || text[0].S != "fi" || text[0].W != 6 ||
		text[1].S != "C" || text[1].X != 9 || text[1].W != 9 || text[2].S != "D" || text[2].X != 18 {
		t.Fatalf("Content = %+v", text)
	}
}

func TestWordSpacingUsesSourceCode(t *testing.T) {
	// A one-byte 0x20 gets word spacing even when it maps to "X". A
	// different code mapped to a space, including 0x0020, does not.
	const cmap = "2 begincodespacerange <20> <7f> <0000> <00ff> endcodespacerange\n" +
		"3 beginbfchar <20> <0058> <41> <0020> <0020> <0020> endbfchar"
	data := fontPDF("/Encoding /WinAnsiEncoding", "4 Tw 50 Tz <2041002042>", cmap)
	text := openPDF(t, data).Page(1).Content().Text
	if len(text) != 4 || text[0].S != "X" || text[1].X != 2 || text[2].X != 2 || text[3].X != 2 {
		t.Errorf("Content = %+v", text)
	}
}

func TestDamagedFontReference(t *testing.T) {
	const cmap = "1 begincodespacerange <00> <ff> endcodespacerange 1 beginbfchar <41> <005a> endbfchar"
	for _, tc := range []struct{ key, font, want string }{
		{"ToUnicode", "/Encoding /WinAnsiEncoding /ToUnicode 6 0 R", "A"},
		{"Encoding", "/Encoding 6 0 R /ToUnicode 5 0 R", "Z"},
		{"unused widths", "/Encoding /WinAnsiEncoding /FirstChar 66 /LastChar 67 /Widths 6 0 R", "A"},
		{"unneeded descriptor", "/FontDescriptor 6 0 R /Encoding << /BaseEncoding /WinAnsiEncoding /Differences [65 /Alpha] >>", "Α"},
	} {
		t.Run(tc.key, func(t *testing.T) {
			data := fontTestPDF(
				"<< /Type /Catalog /Pages 2 0 R >>",
				"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
				"<< /Type /Page /Parent 2 0 R /Resources << /Font << /F1 << /Type /Font "+tc.font+" >> >> >> /Contents 4 0 R >>",
				fontTestStream("BT /F1 12 Tf (A) Tj ET"), fontTestStream(cmap), "<< >>",
			)
			// The xref still points to object 6, whose object number is wrong.
			data = bytes.Replace(data, []byte("6 0 obj"), []byte("9 0 obj"), 1)
			p := openPDF(t, data).Page(1)
			if text, err := p.GetPlainText(nil); err != nil || text != "\n"+tc.want {
				t.Fatalf("GetPlainText = %q, %v", text, err)
			}
			if text := p.Content().Text; len(text) != 1 || text[0].S != tc.want {
				t.Errorf("Content = %+v", text)
			}
		})
	}
}

func BenchmarkCmapDecode(b *testing.B) {
	const space = "1 begincodespacerange <00> <ff> endcodespacerange\n"
	var chars strings.Builder
	for i := 0; i < 1024; i++ {
		fmt.Fprintf(&chars, "1 beginbfchar <%04x> <0041> endbfchar\n", i)
	}
	for _, tc := range []struct {
		name, encoding, cmap, raw string
	}{
		{"Partial", "WinAnsiEncoding", space + "1 beginbfchar <01> <00660069> endbfchar", "\x01nd the text "},
		{"Ranges", "WinAnsiEncoding", space + "1 beginbfrange <61> <7a> <0041> endbfrange", "the quick brown fox "},
		{"CID", "Identity-H", "1 begincodespacerange <0000> <ffff> endcodespacerange\n" + chars.String(), "\x00\x00\x02\x00\x03\xff"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			data := fontPDF("/Encoding /"+tc.encoding, "()", tc.cmap)
			r, err := NewReader(bytes.NewReader(data), int64(len(data)))
			if err != nil {
				b.Fatal(err)
			}
			f := r.Page(1).Font("F1")
			enc := f.Encoder()
			raw := strings.Repeat(tc.raw, 128)
			b.SetBytes(int64(len(raw)))
			b.ReportAllocs()
			for b.Loop() {
				enc.Decode(raw)
			}
		})
	}
}

// Model a subset font with an indirect widths array and a partial CMap.
func styledFontPDF() []byte {
	return fontTestPDF(
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /Resources << /Font << /F1 4 0 R >> >> /Contents 5 0 R >>",
		"<< /Type /Font /Subtype /TrueType /BaseFont /ABCDEF+Test /Encoding /WinAnsiEncoding /ToUnicode 6 0 R /FirstChar 0 /LastChar 255 /Widths 7 0 R >>",
		fontTestStream("BT /F1 12 Tf ("+strings.Repeat("Find the text. ", 64)+") Tj ET"),
		fontTestStream("1 begincodespacerange <00> <ff> endcodespacerange 1 beginbfchar <46> <0066> endbfchar"),
		"["+strings.Repeat("500 ", 256)+"]",
	)
}

func TestStyledIndirectWidths(t *testing.T) {
	r := openPDF(t, styledFontPDF())
	text := r.Page(1).Content().Text
	if len(text) != 960 || text[0].S != "f" || text[0].W != 6 || text[959].X != 959*6 {
		t.Fatalf("wrong glyph count or position for indirect widths (%d glyphs)", len(text))
	}
	lines, err := r.GetStyledTexts()
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != 1 || lines[0].Font != "Test" || lines[0].S != strings.Repeat("find the text. ", 64) {
		t.Errorf("GetStyledTexts() = %+v", lines)
	}
}

func BenchmarkStyledText(b *testing.B) {
	data := styledFontPDF()
	r, err := NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := r.GetStyledTexts(); err != nil {
			b.Fatal(err)
		}
	}
}
