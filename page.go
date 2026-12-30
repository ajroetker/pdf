// Copyright 2014 The Go Authors.  All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pdf

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/simplifiedchinese"
)

// The structures a PDF uses to describe pages and outlines are graphs of
// object references, not trees, so a file can point them back at themselves.
// The traversals below are bounded to stop a cycle from looping forever, or
// from recursing until the goroutine stack is exhausted, which is a fatal
// error that a caller cannot recover from.
const (
	// maxPageTreeDepth bounds a descent through /Kids. Real page trees are
	// broad and shallow.
	maxPageTreeDepth = 1024

	// maxInheritDepth bounds a walk up a chain of /Parent links, counting the
	// page itself. A page at the bottom of the deepest tree Page accepts has
	// maxPageTreeDepth ancestors, all of which may carry inherited entries.
	maxInheritDepth = maxPageTreeDepth + 1

	// maxOutlineDepth and maxOutlineNodes bound an outline of distinct
	// items, deep or wide.
	maxOutlineDepth = 128
	maxOutlineNodes = 1 << 16
)

// A Page represent a single page in a PDF file.
// The methods interpret a Page dictionary stored in V.
type Page struct {
	V Value
}

// Page returns the page for the given page number.
// Page numbers are indexed starting at 1, not 0.
// If the page is not found, Page returns a Page with p.V.IsNull().
func (r *Reader) Page(num int) Page {
	num-- // now 0-indexed
	page := r.Trailer().Key("Root").Key("Pages")
	depth := 0
Search:
	for page.Key("Type").Name() == "Pages" {
		// Each continue Search below descends one level, so a /Kids link back
		// up the tree would otherwise loop forever.
		if depth++; depth > maxPageTreeDepth {
			return Page{}
		}
		count := int(page.Key("Count").Int64())
		if count < num {
			return Page{}
		}
		kids := page.Key("Kids")
		for i := 0; i < kids.Len(); i++ {
			kid := kids.Index(i)
			if kid.Key("Type").Name() == "Pages" {
				c := int(kid.Key("Count").Int64())
				if num < c {
					page = kid
					continue Search
				}
				num -= c
				continue
			}
			if kid.Key("Type").Name() == "Page" {
				if num == 0 {
					return Page{kid}
				}
				num--
			}
		}
		break
	}
	return Page{}
}

// NumPage returns the number of pages in the PDF file.
func (r *Reader) NumPage() int {
	return int(r.Trailer().Key("Root").Key("Pages").Key("Count").Int64())
}

// GetPlainText returns all the text in the PDF file
func (r *Reader) GetPlainText() (reader io.Reader, err error) {
	// Resolving objects panics on malformed input, and that happens here in
	// NumPage, Page and Fonts as well as inside Page.GetPlainText.
	defer func() {
		if e := recover(); e != nil {
			reader, err = nil, fmt.Errorf("malformed PDF: %v", e)
		}
	}()

	pages := r.NumPage()
	var buf bytes.Buffer
	shared := make(map[objptr]*Font)
	for i := 1; i <= pages; i++ {
		p := r.Page(i)
		text, err := p.GetPlainText(p.fontCache(shared))
		if err != nil {
			return nil, err
		}
		buf.WriteString(text)
	}
	return &buf, nil
}

// GetStyledTexts returns list all sentences in an array, that are included styles
func (r *Reader) GetStyledTexts() (sentences []Text, err error) {
	// Page.Content has no way to report a malformed content stream, so catch
	// its panics here rather than letting them reach the caller.
	defer func() {
		if e := recover(); e != nil {
			sentences, err = nil, fmt.Errorf("malformed PDF: %v", e)
		}
	}()

	totalPage := r.NumPage()
	for pageIndex := 1; pageIndex <= totalPage; pageIndex++ {
		p := r.Page(pageIndex)

		if p.V.IsNull() || p.V.Key("Contents").Kind() == Null {
			continue
		}
		texts := p.Content().Text
		for len(texts) > 0 {
			sentence := texts[0]
			n, size := 1, len(sentence.S)
			for n < len(texts) && IsSameSentence(sentence, texts[n]) {
				size += len(texts[n].S)
				n++
			}
			if n > 1 {
				// Copy each glyph once, even on long lines.
				var line strings.Builder
				line.Grow(size)
				for _, glyph := range texts[:n] {
					line.WriteString(glyph.S)
				}
				sentence.S = line.String()
			}
			sentences = append(sentences, sentence)
			texts = texts[n:]
		}
	}

	return sentences, err
}

func (p Page) findInherited(key string) Value {
	v := p.V
	for depth := 0; !v.IsNull() && depth < maxInheritDepth; depth++ {
		if r := v.Key(key); !r.IsNull() {
			return r
		}
		v = v.Key("Parent")
	}
	return Value{}
}

/*
func (p Page) MediaBox() Value {
	return p.findInherited("MediaBox")
}

func (p Page) CropBox() Value {
	return p.findInherited("CropBox")
}
*/

// Resources returns the resources dictionary associated with the page.
func (p Page) Resources() Value {
	return p.findInherited("Resources")
}

// Fonts returns a list of the fonts associated with the page.
func (p Page) Fonts() []string {
	return p.Resources().Key("Font").Keys()
}

// Font returns the font with the given name associated with the page.
func (p Page) Font(name string) Font {
	return Font{p.Resources().Key("Font").Key(name), nil}
}

// Font names are local to the page's resources. Only an indirect font
// object can safely share its parsed encoder across pages and aliases.
func (p Page) fontCache(shared map[objptr]*Font) map[string]*Font {
	resources := p.Resources().Key("Font")
	entries, _ := resources.data.(dict)
	fonts := make(map[string]*Font, len(entries))
	for key, value := range entries {
		ref, indirect := value.(objptr)
		if indirect && shared[ref] != nil {
			fonts[string(key)] = shared[ref]
			continue
		}
		f := &Font{V: resources.Key(string(key))}
		fonts[string(key)] = f
		if indirect && shared != nil {
			shared[ref] = f
		}
	}
	return fonts
}

// A Font represent a font in a PDF file.
// The methods interpret a Font dictionary stored in V.
type Font struct {
	V   Value
	enc TextEncoding
}

// BaseFont returns the font's name (BaseFont property).
func (f Font) BaseFont() string {
	return f.V.Key("BaseFont").Name()
}

// FirstChar returns the code point of the first character in the font.
func (f Font) FirstChar() int {
	return int(f.V.Key("FirstChar").Int64())
}

// LastChar returns the code point of the last character in the font.
func (f Font) LastChar() int {
	return int(f.V.Key("LastChar").Int64())
}

// Widths returns the widths of the glyphs in the font.
// In a well-formed PDF, len(f.Widths()) == f.LastChar()+1 - f.FirstChar().
func (f Font) Widths() []float64 {
	x := f.V.Key("Widths")
	var out []float64
	for i := 0; i < x.Len(); i++ {
		out = append(out, x.Index(i).Float64())
	}
	return out
}

// Width returns the width of the given code point.
func (f Font) Width(code int) float64 {
	table := f.widthTable()
	return table.width(code)
}

// Resolve an indirect /Widths array only on the first in-range glyph.
// Each page's content extractor owns its own cache.
type widthTable struct {
	first, last  int
	font, values Value
}

func (f Font) widthTable() widthTable {
	return widthTable{first: f.FirstChar(), last: f.LastChar(), font: f.V}
}

func (w *widthTable) width(code int) float64 {
	if code < w.first || code > w.last {
		return 0
	}
	if !w.font.IsNull() {
		w.values = w.font.Key("Widths")
		w.font = Value{}
	}
	return w.values.Index(code - w.first).Float64()
}

// Encoder returns the encoding between font code point sequences and UTF-8.
//
// The receiver is a pointer so the parsed encoding is cached on the Font;
// with a value receiver the assignment to f.enc would be discarded with the
// copy, defeating the caching entirely.
func (f *Font) Encoder() TextEncoding {
	if f.enc == nil { // caching the Encoder so we don't have to continually parse charmap
		f.enc = f.getEncoder()
	}
	return f.enc
}

func (f Font) getEncoder() TextEncoding {
	if m := f.unicodeMap(); m != nil {
		return m
	}
	return f.encoding()
}

// A bad indirect reference can panic in Key before readCmap can handle it.
// Keep whichever mapping we could read: a broken ToUnicode reference leaves
// m nil, while a broken Encoding leaves the valid CMap intact.
func (f Font) unicodeMap() (m *cmap) {
	defer func() {
		if err := recover(); err != nil && DebugOn {
			println("font mapping:", fmt.Sprint(err))
		}
	}()
	if toUnicode := f.V.Key("ToUnicode"); toUnicode.Kind() == Stream {
		m = readCmap(toUnicode)
		if m != nil {
			// Some fonts supply just the ligatures. Cache the normal
			// decoder alongside the CMap for codes it leaves unmapped.
			m.fallback = f.encoding()
		}
	}
	return m
}

func (f Font) encoding() TextEncoding {
	enc := f.V.Key("Encoding")
	switch enc.Kind() {
	case Name:
		switch enc.Name() {
		case "WinAnsiEncoding":
			return &byteEncoder{&winAnsiEncoding}
		case "MacRomanEncoding":
			return &byteEncoder{&macRomanEncoding}
		case "StandardEncoding":
			return &byteEncoder{&standardEncoding}
		case "Identity-H":
			return &identityHEncoder{}
		case "UniGB-UCS2-H":
			return &ucs2Encoder{}
		case "GBK-EUC-H", "GBK-EUC-V":
			return newGBKEncoder()
		default:
			// Unknown named encoding (Symbol, ZapfDingbats, Identity-V, ...).
			// None of these match PDFDocEncoding, so guessing a Latin table
			// would produce wrong but plausible-looking text; pass through.
			if DebugOn {
				println("unknown encoding", enc.Name())
			}
			return &nopEncoder{}
		}
	case Dict:
		return newDictEncoder(enc, f)
	case Null:
		return &byteEncoder{&pdfDocEncoding}
	default:
		if DebugOn {
			println("unexpected encoding", enc.String())
		}
		return &nopEncoder{}
	}
}

// isSymbolic reports whether the font uses a symbolic character set
// (PDF 32000-1:2008, section 9.8.2): the FontDescriptor's Symbolic flag
// (bit 3) is set and its Nonsymbolic flag (bit 6) is not. Fonts without
// a FontDescriptor are symbolic only if they are the standard Symbol or
// ZapfDingbats fonts.
func (f Font) isSymbolic() bool {
	const symbolic, nonsymbolic = 1 << 2, 1 << 5
	flags := f.V.Key("FontDescriptor").Key("Flags")
	switch flags.Kind() {
	case Integer:
		return flags.Int64()&(symbolic|nonsymbolic) == symbolic
	case Real:
		// Some producers write an integer bitmask as a real, e.g. 4.0.
		if v := int64(flags.Float64()); float64(v) == flags.Float64() {
			return v&(symbolic|nonsymbolic) == symbolic
		}
	}
	baseFont := f.BaseFont()
	if i := strings.IndexByte(baseFont, '+'); i == 6 { // subset tag, e.g. ABCDEF+Symbol
		baseFont = baseFont[i+1:]
	}
	return baseFont == "Symbol" || baseFont == "ZapfDingbats"
}

// newDictEncoder overlays Differences on the base table once per font.
// For Type3 and symbolic fonts we cannot infer the built-in encoding,
// so preserve the byte values unless the font provides an explicit base.
func newDictEncoder(enc Value, font Font) *byteEncoder {
	baseEnc := enc.Key("BaseEncoding")
	var baseTable *[256]rune
	switch baseEnc.Name() {
	case "WinAnsiEncoding":
		baseTable = &winAnsiEncoding
	case "MacRomanEncoding":
		baseTable = &macRomanEncoding
	case "StandardEncoding":
		// Not one of the BaseEncoding values the spec allows (Table 114),
		// but some producers write it; honor it rather than treating it
		// as absent, which would give symbolic fonts the raw-byte base.
		baseTable = &standardEncoding
	case "MacExpertEncoding":
		// No MacExpertEncoding table yet; its glyphs (small caps,
		// fractions, ornaments) have no Latin equivalents, so any
		// substitute is inaccurate. Fall back to StandardEncoding.
		if DebugOn {
			println("MacExpertEncoding not supported, falling back to StandardEncoding")
		}
		baseTable = &standardEncoding
	default:
		// Only an implicit base needs the font descriptor. Its absence or
		// a broken reference must not invalidate an explicit base.
		if font.V.Key("Subtype").Name() == "Type3" || font.isSymbolic() {
			baseTable = &identityEncoding
		} else {
			baseTable = &standardEncoding
		}
	}
	// Differences has the form [firstCode /name1 /name2 ... nextCode /nameN ...].
	diff := enc.Key("Differences")
	if diff.Len() == 0 {
		return &byteEncoder{baseTable}
	}
	table := *baseTable
	code := int64(-1)
	for j := 0; j < diff.Len(); j++ {
		x := diff.Index(j)
		if x.Kind() == Integer {
			code = x.Int64()
			continue
		}
		if x.Kind() == Name {
			if code >= 0 && code < 256 {
				if glyphName := x.Name(); glyphName == ".notdef" {
					table[code] = noRune
				} else if r := nameToRune[glyphName]; r != 0 {
					table[code] = r
				}
			}
			// Advance even when code is out of range so that a bad
			// start code doesn't shift or drop later entries.
			code++
		}
	}

	return &byteEncoder{&table}
}

// A TextEncoding represents a mapping between
// font code points and UTF-8 text.
type TextEncoding interface {
	// Decode returns the UTF-8 text corresponding to
	// the sequence of code points in raw.
	Decode(raw string) (text string)
}

type nopEncoder struct {
}

func (e *nopEncoder) Decode(raw string) (text string) {
	return raw
}

// Identity-H identifies glyphs by two-byte CID. Without a Unicode
// mapping each CID (including a truncated final one) is unresolved.
type identityHEncoder struct{}

func (*identityHEncoder) Decode(raw string) string {
	return strings.Repeat(string(noRune), len(raw)/2+len(raw)%2)
}

type ucs2Encoder struct{}

func (e *ucs2Encoder) Decode(raw string) string {
	text := utf16Decode(raw)
	if len(raw)%2 != 0 {
		return text + string(noRune)
	}
	return text
}

func newGBKEncoder() TextEncoding {
	return &xTextEncoder{enc: simplifiedchinese.GBK}
}

type xTextEncoder struct {
	enc encoding.Encoding
}

func (e *xTextEncoder) Decode(raw string) (text string) {
	// Official decoders generally do not return errors
	// when they encounter bad bytes, so the fallback is rarely triggered.
	var err error
	text, err = e.enc.NewDecoder().String(raw)
	if err != nil {
		if DebugOn {
			fmt.Println("xText decode error:", err)
		}
		return raw
	}
	return text
}

type byteEncoder struct {
	table *[256]rune
}

func (e *byteEncoder) Decode(raw string) string {
	var out strings.Builder
	out.Grow(len(raw))
	for i := 0; i < len(raw); i++ {
		out.WriteRune(e.table[raw[i]])
	}
	return out.String()
}

type byteRange struct {
	low  string
	high string
}

type bfrange struct {
	lo  string
	hi  string
	dst Value
}

type cmap struct {
	space    [4][]byteRange
	bfchar   map[string]string // source bytes to UTF-8, including explicit empty mappings
	bfrange  []bfrange
	fallback TextEncoding

	// Computed once when parsing the CMap.
	width      int   // nonzero for a single full-width codespace
	rangeOrder []int // ranges in source-code order, nil for overlapping ranges
}

// A CMap destination must be a complete UTF-16BE string. An explicit
// empty string maps to nothing, while an incomplete one maps to U+FFFD.
func cmapDestination(s string) string {
	if len(s)%2 != 0 {
		return string(noRune)
	}
	if len(s) == 2 {
		return string(rune(beUint(s)))
	}
	return utf16Decode(s)
}

func (r *bfrange) writeTo(out *strings.Builder, code string) {
	offset := beUint(code) - beUint(r.lo)
	switch r.dst.Kind() {
	case String:
		s := r.dst.RawString()
		switch {
		case len(s) == 0 || len(s)%2 != 0:
			out.WriteRune(noRune)
		case len(s) == 2:
			// The common case is one code unit. Add with the same
			// fixed-width wraparound as addOffset, without allocating.
			out.WriteRune(rune(uint16(beUint(s) + offset)))
		default:
			out.WriteString(cmapDestination(addOffset(s, offset)))
		}
	case Array:
		if v := r.dst.Index(int(offset)); v.Kind() == String {
			out.WriteString(cmapDestination(v.RawString()))
		} else {
			out.WriteRune(noRune)
		}
	default:
		out.WriteRune(noRune)
	}
}

func (m *cmap) codeLen(raw string) int {
	if m.width != 0 {
		if len(raw) < m.width {
			return 0
		}
		return m.width
	}
	for n := 1; n <= len(m.space) && n <= len(raw); n++ {
		for _, space := range m.space[n-1] {
			if space.low <= raw[:n] && raw[:n] <= space.high {
				return n
			}
		}
	}
	return 0
}

// Order disjoint ranges for binary search without expanding them into
// individual codes. Keep the original first-match order for overlaps.
func (m *cmap) indexRanges() {
	if len(m.bfrange) < 2 {
		return
	}
	order := make([]int, len(m.bfrange))
	for i := range order {
		order[i] = i
	}
	sort.Slice(order, func(i, j int) bool {
		a, b := m.bfrange[order[i]].lo, m.bfrange[order[j]].lo
		return len(a) < len(b) || len(a) == len(b) && a < b
	})
	for i := 1; i < len(order); i++ {
		prev, next := m.bfrange[order[i-1]].hi, m.bfrange[order[i]].lo
		if len(prev) == len(next) && prev >= next {
			return
		}
	}
	m.rangeOrder = order
}

func (m *cmap) findRange(code string) *bfrange {
	if order := m.rangeOrder; order != nil {
		i := sort.Search(len(order), func(i int) bool {
			hi := m.bfrange[order[i]].hi
			return len(hi) > len(code) || len(hi) == len(code) && hi >= code
		})
		if i < len(order) {
			r := &m.bfrange[order[i]]
			if len(r.lo) == len(code) && r.lo <= code {
				return r
			}
		}
		return nil
	}
	for i := range m.bfrange {
		r := &m.bfrange[i]
		if len(r.lo) == len(code) && r.lo <= code && code <= r.hi {
			return r
		}
	}
	return nil
}

// When ToUnicode has no mapping, use the underlying encoding's character
// boundaries. A partial codespace can be wider or narrower than the code.
func fallbackLen(encoding TextEncoding, raw string) int {
	switch enc := encoding.(type) {
	case *identityHEncoder, *ucs2Encoder:
		return min(2, len(raw))
	case *xTextEncoder:
		if enc.enc == simplifiedchinese.GBK && len(raw) >= 2 &&
			0x81 <= raw[0] && raw[0] <= 0xfe &&
			0x40 <= raw[1] && raw[1] <= 0xfe && raw[1] != 0x7f {
			return 2
		}
	}
	return 1
}

func (m *cmap) Decode(raw string) string {
	var out strings.Builder
	m.decode(&out, raw, nil)
	return out.String()
}

// A glyph can map to several Unicode characters or to none. Content needs
// its original code for the width and advances the cursor once either way.
type glyphFunc func(code, text string)

// showGlyphs handles encodings without a ToUnicode map, including runs
// that a partial CMap delegates to the underlying encoding.
func showGlyphs(enc TextEncoding, raw string, show glyphFunc) {
	for _, ch := range enc.Decode(raw) {
		n := fallbackLen(enc, raw)
		switch enc.(type) {
		case *ucs2Encoder:
			if ch > 0xffff {
				n = 4
			}
		case *nopEncoder:
			_, n = utf8.DecodeRuneInString(raw)
		}
		n = min(n, len(raw))
		show(raw[:n], string(ch))
		raw = raw[n:]
	}
}

// decode writes the decoded text to out, or emits source glyphs when
// show is supplied. In the latter case out buffers the glyph strings.
func (m *cmap) decode(out *strings.Builder, raw string, show glyphFunc) {
	out.Grow(len(raw))
	// Decode contiguous gaps together so multibyte decoders can consume
	// whole sequences without constructing a decoder per character.
	gap := func(s string) {
		if show != nil {
			showGlyphs(m.fallback, s, show)
		} else {
			out.WriteString(m.fallback.Decode(s))
		}
	}
	start := 0
	for i := 0; i < len(raw); {
		before := out.Len()
		n := m.codeLen(raw[i:])
		var dst string
		var mapped bool
		var r *bfrange
		if n != 0 {
			code := raw[i : i+n]
			dst, mapped = m.bfchar[code]
			if !mapped && len(m.bfrange) != 0 {
				r = m.findRange(code)
			}
		}

		if !mapped && r == nil {
			n = max(1, n)
			switch enc := m.fallback.(type) {
			case *byteEncoder:
				if n == 1 {
					out.WriteRune(enc.table[raw[i]])
				} else {
					// A single-byte table cannot resolve a multibyte code.
					out.WriteRune(noRune)
				}
			case *identityHEncoder:
				n = fallbackLen(enc, raw[i:])
				out.WriteRune(noRune)
			case nil, *nopEncoder:
				out.WriteRune(noRune)
			default:
				i += fallbackLen(enc, raw[i:])
				continue
			}
		} else {
			if start < i {
				gap(raw[start:i])
			}
			if r != nil {
				r.writeTo(out, raw[i:i+n])
			} else {
				out.WriteString(dst)
			}
		}
		if show != nil {
			show(raw[i:i+n], out.String()[before:])
		}
		i += n
		start = i
	}
	if start < len(raw) {
		gap(raw[start:])
	}
}

func readCmap(toUnicode Value) (cm *cmap) {
	defer func() {
		if e := recover(); e != nil {
			// Interpret panics on malformed PostScript (unmatched end,
			// begin on a non-dict, currentdict with no dictionary, ...).
			// Treat that as a parse failure so the caller falls back to
			// /Encoding instead of crashing text extraction.
			if DebugOn {
				println("readCmap:", fmt.Sprint(e))
			}
			cm = nil
		}
	}()
	var m cmap
	var section string
	var n int64
	var base int
	ok := true
	// Bound the count by complete entries in this section alone. Discard
	// any incomplete tail before popping so it cannot shift the good pairs
	// or triples. Only convert to int after bounding by the stack size.
	endSection := func(stk *Stack, want string, operands int) bool {
		if section != want || n < 0 || stk.Len() < base {
			if DebugOn {
				println("bad", want, "section")
			}
			ok = false
			return false
		}
		n = min(n, int64((stk.Len()-base)/operands))
		for stk.Len() > base+int(n)*operands {
			stk.Pop()
		}
		section = ""
		return true
	}
	Interpret(toUnicode, func(stk *Stack, op string) {
		if !ok {
			return
		}
		switch op {
		case "findresource":
			stk.Pop() // category
			stk.Pop() // key
			stk.Push(newDict())
		case "begincmap":
			stk.Push(newDict())
		case "endcmap":
			stk.Pop()
		case "begincodespacerange", "beginbfchar", "beginbfrange":
			count := stk.Pop()
			if section != "" || count.Kind() != Integer {
				ok = false
				return
			}
			section = strings.TrimPrefix(op, "begin")
			n, base = count.Int64(), stk.Len()
		case "endcodespacerange":
			if !endSection(stk, "codespacerange", 2) {
				return
			}
			for range n {
				hi, lo := stk.Pop().RawString(), stk.Pop().RawString()
				if len(lo) == 0 || len(lo) > len(m.space) || len(lo) != len(hi) {
					if DebugOn {
						println("bad codespace range")
					}
					ok = false
					return
				}
				m.space[len(lo)-1] = append(m.space[len(lo)-1], byteRange{lo, hi})
			}
		case "endbfchar":
			if !endSection(stk, "bfchar", 2) {
				return
			}
			if m.bfchar == nil {
				m.bfchar = make(map[string]string, int(n))
			}
			for range n {
				repl, orig := stk.Pop(), stk.Pop().RawString()
				if _, exists := m.bfchar[orig]; exists || len(orig) == 0 || len(orig) > len(m.space) {
					continue
				}
				if repl.Kind() == String {
					m.bfchar[orig] = cmapDestination(repl.RawString())
				} else {
					m.bfchar[orig] = string(noRune)
				}
			}
		case "endbfrange":
			if !endSection(stk, "bfrange", 3) {
				return
			}
			for range n {
				dst, srcHi, srcLo := stk.Pop(), stk.Pop().RawString(), stk.Pop().RawString()
				if len(srcLo) == 0 || len(srcLo) > len(m.space) || len(srcLo) != len(srcHi) || srcLo > srcHi {
					continue
				}
				m.bfrange = append(m.bfrange, bfrange{srcLo, srcHi, dst})
			}
		case "defineresource":
			stk.Pop().Name() // category
			value := stk.Pop()
			stk.Pop().Name() // key
			stk.Push(value)
		default:
			if DebugOn {
				println("interp\t", op)
			}
		}
	})
	if !ok || section != "" {
		// A non-empty section means the stream ended inside an
		// unterminated begincodespacerange/beginbfchar/beginbfrange
		// section, so the CMap is truncated and can't be trusted.
		return nil
	}
	if len(m.bfchar) == 0 && len(m.bfrange) == 0 {
		return nil
	}
	for i, space := range m.space {
		if len(space) == 0 {
			continue
		}
		// A full range at the shortest width always matches first.
		width := i + 1
		if len(space) == 1 && space[0].low == "\x00\x00\x00\x00"[:width] && space[0].high == "\xff\xff\xff\xff"[:width] {
			m.width = width
		}
		m.indexRanges()
		return &m
	}
	// Mappings without a codespace range can never match.
	return nil
}

type matrix [3][3]float64

var ident = matrix{{1, 0, 0}, {0, 1, 0}, {0, 0, 1}}

func (x matrix) mul(y matrix) matrix {
	var z matrix
	for i := 0; i < 3; i++ {
		for j := 0; j < 3; j++ {
			for k := 0; k < 3; k++ {
				z[i][j] += x[i][k] * y[k][j]
			}
		}
	}
	return z
}

// A Text represents a single piece of text drawn on a page.
type Text struct {
	Font     string  // the font used
	FontSize float64 // the font size, in points (1/72 of an inch)
	X        float64 // the X coordinate, in points, increasing left to right
	Y        float64 // the Y coordinate, in points, increasing bottom to top
	W        float64 // the width of the text, in points
	S        string  // the actual UTF-8 text
}

// A Rect represents a rectangle.
type Rect struct {
	Min, Max Point
}

// A Point represents an X, Y pair.
type Point struct {
	X float64
	Y float64
}

// Content describes the basic content on a page: the text and any drawn rectangles.
type Content struct {
	Text []Text
	Rect []Rect
}

type contentFont struct {
	enc    TextEncoding
	name   string
	widths widthTable
}

func (f Font) contentFont() *contentFont {
	name := f.BaseFont()
	if i := strings.IndexByte(name, '+'); i >= 0 {
		name = name[i+1:]
	}
	return &contentFont{enc: f.Encoder(), name: name, widths: f.widthTable()}
}

type gstate struct {
	Tc    float64
	Tw    float64
	Th    float64
	Tl    float64
	Tf    *contentFont
	Tfs   float64
	Tmode int
	Trise float64
	Tm    matrix
	Tlm   matrix
	Trm   matrix
	CTM   matrix
}

// popArgs pops every value currently on the stack and returns them with the
// bottom of the stack at args[0], matching the operand order expected by PDF
// content-stream operators.
func popArgs(stk *Stack) []Value {
	n := stk.Len()
	args := make([]Value, n)
	for i := n - 1; i >= 0; i-- {
		args[i] = stk.Pop()
	}
	return args
}

// recoverTo recovers from a panic raised while parsing PDF content and stores
// it in err, after calling reset to discard any partially built result. It is
// meant to be deferred by methods that use panic-based parse error handling.
func recoverTo(err *error, reset func()) {
	if r := recover(); r != nil {
		reset()
		*err = errors.New(fmt.Sprint(r))
	}
}

// decodeText decodes raw font code points with enc and returns UTF-8 text.
func decodeText(enc TextEncoding, raw string) string {
	text := enc.Decode(raw)
	if utf8.ValidString(text) {
		return text
	}
	// Pass-through encodings can return invalid bytes. Keep one
	// replacement character per invalid byte, as in a range loop.
	return string([]rune(text))
}

// The selected font is part of the graphics state saved by q and restored
// by Q. The plain-text and row/column extractors only need its decoder.
type textFontState struct {
	enc   TextEncoding
	saved []TextEncoding
}

func (s *textFontState) apply(op string, args []Value, fonts map[string]*Font) {
	switch op {
	case "q":
		s.saved = append(s.saved, s.enc)
	case "Q":
		if n := len(s.saved); n > 0 {
			s.enc = s.saved[n-1]
			s.saved = s.saved[:n-1]
		}
	case "Tf":
		if len(args) != 2 {
			panic("bad Tf")
		}
		if font := fonts[args[0].Name()]; font != nil {
			s.enc = font.Encoder()
		} else {
			s.enc = &nopEncoder{}
		}
	}
}

// GetPlainText returns the page's all text without format.
// fonts can be passed in (to improve parsing performance) or left nil
func (p Page) GetPlainText(fonts map[string]*Font) (result string, err error) {
	defer recoverTo(&err, func() { result = "" })

	// Handle in case the content page is empty
	if p.V.IsNull() || p.V.Key("Contents").Kind() == Null {
		return "", nil
	}
	strm := p.V.Key("Contents")
	state := textFontState{enc: &nopEncoder{}}

	if fonts == nil {
		fonts = p.fontCache(nil)
	}

	var textBuilder strings.Builder
	showEncodedText := func(s string) {
		textBuilder.WriteString(decodeText(state.enc, s))
	}

	Interpret(strm, func(stk *Stack, op string) {
		args := popArgs(stk)

		switch op {
		default:
			// Easier debug
			// fmt.Println("<DEBUG><op>", op, "</op><args>", args, "</args>")
			return
		case "BT", "T*": // a layout break is not an encoded glyph
			textBuilder.WriteByte('\n')
		case "Tf", "q", "Q":
			state.apply(op, args, fonts)
		case "\"": // set spacing, move to next line, and show text
			if len(args) != 3 {
				panic("bad \" operator")
			}
			args = args[2:]
			fallthrough
		case "'": // move to next line and show text
			if len(args) != 1 {
				panic("bad ' operator")
			}
			fallthrough
		case "Tj": // show text
			if len(args) != 1 {
				panic("bad Tj operator")
			}
			showEncodedText(args[0].RawString())
		case "TJ": // show text, allowing individual glyph positioning
			v := args[0]
			for i := 0; i < v.Len(); i++ {
				x := v.Index(i)
				if x.Kind() == String {
					showEncodedText(x.RawString())
				}
			}
		}
	})
	return textBuilder.String(), nil
}

// Column represents the contents of a column
type Column struct {
	Position int64
	Content  TextVertical
}

// Columns is a list of column
type Columns []*Column

// GetTextByColumn returns the page's all text grouped by column
func (p Page) GetTextByColumn() (result Columns, err error) {
	defer recoverTo(&err, func() { result = Columns{} })

	showText := func(enc TextEncoding, currentX, currentY float64, s string) {
		text := Text{
			S: decodeText(enc, s),
			X: currentX,
			Y: currentY,
		}

		var currentColumn *Column
		columnFound := false
		for _, column := range result {
			if int64(currentX) == column.Position {
				currentColumn = column
				columnFound = true
				break
			}
		}

		if !columnFound {
			currentColumn = &Column{
				Position: int64(currentX),
				Content:  TextVertical{},
			}
			result = append(result, currentColumn)
		}

		currentColumn.Content = append(currentColumn.Content, text)
	}

	p.walkTextBlocks(showText)

	for _, column := range result {
		sort.Sort(column.Content)
	}

	sort.Slice(result, func(i, j int) bool {
		return result[i].Position < result[j].Position
	})

	return result, err
}

// Row represents the contents of a row
type Row struct {
	Position int64
	Content  TextHorizontal
}

// Rows is a list of rows
type Rows []*Row

// GetTextByRow returns the page's all text grouped by rows
func (p Page) GetTextByRow() (result Rows, err error) {
	defer recoverTo(&err, func() { result = Rows{} })

	showText := func(enc TextEncoding, currentX, currentY float64, s string) {
		text := Text{
			S: decodeText(enc, s),
			X: currentX,
			Y: currentY,
		}

		var currentRow *Row
		rowFound := false
		for _, row := range result {
			if int64(currentY) == row.Position {
				currentRow = row
				rowFound = true
				break
			}
		}

		if !rowFound {
			currentRow = &Row{
				Position: int64(currentY),
				Content:  TextHorizontal{},
			}
			result = append(result, currentRow)
		}

		currentRow.Content = append(currentRow.Content, text)
	}

	p.walkTextBlocks(showText)

	for _, row := range result {
		sort.Sort(row.Content)
	}

	sort.Slice(result, func(i, j int) bool {
		return result[i].Position > result[j].Position
	})

	return result, err
}

func (p Page) walkTextBlocks(walker func(enc TextEncoding, x, y float64, s string)) {
	// Handle in case the content page is empty
	if p.V.IsNull() || p.V.Key("Contents").Kind() == Null {
		return
	}

	strm := p.V.Key("Contents")

	fonts := p.fontCache(nil)

	state := textFontState{enc: &nopEncoder{}}
	var currentX, currentY float64
	Interpret(strm, func(stk *Stack, op string) {
		args := popArgs(stk)

		// if DebugOn {
		// 	fmt.Println(op, "->", args)
		// }

		switch op {
		default:
			return
		case "T*": // move to start of next line
		case "Tf", "q", "Q":
			state.apply(op, args, fonts)
		case "\"": // set spacing, move to next line, and show text
			if len(args) != 3 {
				panic("bad \" operator")
			}
			args = args[2:]
			fallthrough
		case "'": // move to next line and show text
			if len(args) != 1 {
				panic("bad ' operator")
			}
			fallthrough
		case "Tj": // show text
			if len(args) != 1 {
				panic("bad Tj operator")
			}

			walker(state.enc, currentX, currentY, args[0].RawString())
		case "TJ": // show text, allowing individual glyph positioning
			v := args[0]
			for i := 0; i < v.Len(); i++ {
				x := v.Index(i)
				if x.Kind() == String {
					walker(state.enc, currentX, currentY, x.RawString())
				}
			}
		case "Td":
			walker(state.enc, currentX, currentY, "")
		case "Tm":
			// Only a lower bound, so that a stream leaving extra operands on
			// the stack keeps behaving as before instead of becoming an error.
			if len(args) < 6 {
				panic("bad Tm")
			}
			currentX = args[4].Float64()
			currentY = args[5].Float64()
		}
	})
}

// Content returns the page's content.
//
// Content has no way to report a malformed content stream, so it panics on one.
// Callers handling untrusted files should either recover, or use GetPlainText,
// GetStyledTexts, GetTextByRow or GetTextByColumn, which return an error
// instead.
func (p Page) Content() Content {
	// Handle in case the content page is empty
	if p.V.IsNull() || p.V.Key("Contents").Kind() == Null {
		return Content{}
	}
	strm := p.V.Key("Contents")
	fonts := make(map[string]*contentFont)

	var g = gstate{
		Tf:  &contentFont{enc: &nopEncoder{}},
		Th:  1,
		CTM: ident,
	}

	var text []Text
	placeText := func(decoded string, width float64) {
		Trm := matrix{{g.Tfs * g.Th, 0, 0}, {0, g.Tfs, 0}, {0, g.Trise, 1}}.mul(g.Tm).mul(g.CTM)
		text = append(text, Text{g.Tf.name, Trm[0][0], Trm[2][0], Trm[2][1], width / 1000 * Trm[0][0], decoded})
	}
	showGlyph := func(code, decoded string) {
		width := g.Tf.widths.width(int(beUint(code)))
		if decoded != "" {
			placeText(decoded, width)
		}
		tx := width/1000*g.Tfs + g.Tc
		// Word spacing applies to the single-byte source code 0x20,
		// independent of its Unicode mapping.
		if code == " " {
			tx += g.Tw
		}
		tx *= g.Th
		g.Tm = matrix{{1, 0, 0}, {0, 1, 0}, {tx, 0, 1}}.mul(g.Tm)
	}

	showEncodedText := func(s string) {
		if m, ok := g.Tf.enc.(*cmap); ok {
			var buf strings.Builder
			m.decode(&buf, s, showGlyph)
		} else {
			showGlyphs(g.Tf.enc, s, showGlyph)
		}
	}

	var rect []Rect
	var gstack []gstate
	Interpret(strm, func(stk *Stack, op string) {
		args := popArgs(stk)
		switch op {
		default:
			// if DebugOn {
			// 	fmt.Println(op, args)
			// }
			return

		case "cm": // update g.CTM
			if len(args) != 6 {
				panic("bad g.Tm")
			}
			var m matrix
			for i := 0; i < 6; i++ {
				m[i/2][i%2] = args[i].Float64()
			}
			m[2][2] = 1
			g.CTM = m.mul(g.CTM)

		case "gs": // set parameters from graphics state resource
			//gs := p.Resources().Key("ExtGState").Key(args[0].Name())
			//font := gs.Key("Font")
			//if font.Kind() == Array && font.Len() == 2 {
			// if DebugOn {
			// 	fmt.Println("FONT", font)
			// }
			//}

		case "f": // fill
		case "g": // setgray
		case "l": // lineto
		case "m": // moveto

		case "cs": // set colorspace non-stroking
		case "scn": // set color non-stroking

		case "re": // append rectangle to path
			if len(args) != 4 {
				panic("bad re")
			}
			x, y, w, h := args[0].Float64(), args[1].Float64(), args[2].Float64(), args[3].Float64()
			rect = append(rect, Rect{Point{x, y}, Point{x + w, y + h}})

		case "q": // save graphics state
			gstack = append(gstack, g)

		case "Q": // restore graphics state
			n := len(gstack) - 1
			// A content stream may hold more Q than q, in which case there is
			// no saved state to pop.
			if n < 0 {
				break
			}
			g = gstack[n]
			gstack = gstack[:n]

		case "BT": // begin text (reset text matrix and line matrix)
			g.Tm = ident
			g.Tlm = g.Tm

		case "ET": // end text

		case "T*": // move to start of next line
			x := matrix{{1, 0, 0}, {0, 1, 0}, {0, -g.Tl, 1}}
			g.Tlm = x.mul(g.Tlm)
			g.Tm = g.Tlm

		case "Tc": // set character spacing
			if len(args) != 1 {
				panic("bad g.Tc")
			}
			g.Tc = args[0].Float64()

		case "TD": // move text position and set leading
			if len(args) != 2 {
				panic("bad Td")
			}
			g.Tl = -args[1].Float64()
			fallthrough
		case "Td": // move text position
			if len(args) != 2 {
				panic("bad Td")
			}
			tx := args[0].Float64()
			ty := args[1].Float64()
			x := matrix{{1, 0, 0}, {0, 1, 0}, {tx, ty, 1}}
			g.Tlm = x.mul(g.Tlm)
			g.Tm = g.Tlm

		case "Tf": // set text font and size
			if len(args) != 2 {
				panic("bad Tf")
			}
			name := args[0].Name()
			font, ok := fonts[name]
			if !ok {
				font = p.Font(name).contentFont()
				fonts[name] = font
			}
			g.Tf = font
			g.Tfs = args[1].Float64()

		case "\"": // set spacing, move to next line, and show text
			if len(args) != 3 {
				panic("bad \" operator")
			}
			g.Tw = args[0].Float64()
			g.Tc = args[1].Float64()
			args = args[2:]
			fallthrough
		case "'": // move to next line and show text
			if len(args) != 1 {
				panic("bad ' operator")
			}
			x := matrix{{1, 0, 0}, {0, 1, 0}, {0, -g.Tl, 1}}
			g.Tlm = x.mul(g.Tlm)
			g.Tm = g.Tlm
			fallthrough
		case "Tj": // show text
			if len(args) != 1 {
				panic("bad Tj operator")
			}
			showEncodedText(args[0].RawString())

		case "TJ": // show text, allowing individual glyph positioning
			v := args[0]
			for i := 0; i < v.Len(); i++ {
				x := v.Index(i)
				if x.Kind() == String {
					showEncodedText(x.RawString())
				} else {
					tx := -x.Float64() / 1000 * g.Tfs * g.Th
					g.Tm = matrix{{1, 0, 0}, {0, 1, 0}, {tx, 0, 1}}.mul(g.Tm)
				}
			}
			placeText("\n", 0)

		case "TL": // set text leading
			if len(args) != 1 {
				panic("bad TL")
			}
			g.Tl = args[0].Float64()

		case "Tm": // set text matrix and line matrix
			if len(args) != 6 {
				panic("bad g.Tm")
			}
			var m matrix
			for i := 0; i < 6; i++ {
				m[i/2][i%2] = args[i].Float64()
			}
			m[2][2] = 1
			g.Tm = m
			g.Tlm = m

		case "Tr": // set text rendering mode
			if len(args) != 1 {
				panic("bad Tr")
			}
			g.Tmode = int(args[0].Int64())

		case "Ts": // set text rise
			if len(args) != 1 {
				panic("bad Ts")
			}
			g.Trise = args[0].Float64()

		case "Tw": // set word spacing
			if len(args) != 1 {
				panic("bad g.Tw")
			}
			g.Tw = args[0].Float64()

		case "Tz": // set horizontal text scaling
			if len(args) != 1 {
				panic("bad Tz")
			}
			g.Th = args[0].Float64() / 100
		}
	})
	return Content{text, rect}
}

// TextVertical implements sort.Interface for sorting
// a slice of Text values in vertical order, top to bottom,
// and then left to right within a line.
type TextVertical []Text

func (x TextVertical) Len() int      { return len(x) }
func (x TextVertical) Swap(i, j int) { x[i], x[j] = x[j], x[i] }
func (x TextVertical) Less(i, j int) bool {
	if x[i].Y != x[j].Y {
		return x[i].Y > x[j].Y
	}
	return x[i].X < x[j].X
}

// TextHorizontal implements sort.Interface for sorting
// a slice of Text values in horizontal order, left to right,
// and then top to bottom within a column.
type TextHorizontal []Text

func (x TextHorizontal) Len() int      { return len(x) }
func (x TextHorizontal) Swap(i, j int) { x[i], x[j] = x[j], x[i] }
func (x TextHorizontal) Less(i, j int) bool {
	if x[i].X != x[j].X {
		return x[i].X < x[j].X
	}
	return x[i].Y > x[j].Y
}

// An Outline is a tree describing the outline (also known as the table of contents)
// of a document.
type Outline struct {
	Title string    // title for this element
	Child []Outline // child elements
}

// Outline returns the document outline.
// The Outline returned is the root of the outline tree and typically has no Title itself.
// That is, the children of the returned root are the top-level entries in the outline.
// A malformed reference somewhere in the tree yields the empty outline, as a
// missing /Outlines does.
func (r *Reader) Outline() (x Outline) {
	var err error
	defer recoverTo(&err, func() { x = Outline{} })
	// The root is not an item, so it takes no part of maxOutlineNodes.
	w := outlineWalk{budget: maxOutlineNodes + 1, seen: make(map[objptr]bool)}
	return w.build(r.Trailer().Key("Root").Key("Outlines"), 0)
}

// An outlineWalk builds an Outline from a tree whose /First and /Next links
// can both be made cyclic.
type outlineWalk struct {
	// budget is the number of nodes still allowed for the whole tree.
	budget int
	// seen holds the references followed so far. Outline items are indirect
	// objects, so a reference met again is a cycle, and the item it names is
	// already built.
	seen map[objptr]bool
}

func (w *outlineWalk) build(entry Value, depth int) Outline {
	var x Outline
	if w.budget <= 0 {
		return x
	}
	w.budget--
	if depth > maxOutlineDepth {
		return x
	}
	x.Title = entry.Key("Title").Text()
	child, ok := w.follow(entry, "First")
	for ok && child.Kind() == Dict {
		if w.budget <= 0 {
			break
		}
		x.Child = append(x.Child, w.build(child, depth+1))
		child, ok = w.follow(child, "Next")
	}
	return x
}

// follow resolves entry's key, reporting false for a reference already
// followed.
func (w *outlineWalk) follow(entry Value, key string) (Value, bool) {
	if d, ok := entry.data.(dict); ok {
		if ref, ok := d[name(key)].(objptr); ok {
			if w.seen[ref] {
				return Value{}, false
			}
			w.seen[ref] = true
		}
	}
	return entry.Key(key), true
}

// beUint reads a big-endian code of up to 4 bytes.
func beUint(s string) uint32 {
	var v uint32
	for i := 0; i < len(s); i++ {
		v = v<<8 | uint32(s[i])
	}
	return v
}

// addOffset adds off to the big-endian value in s, keeping its width and carrying across bytes.
func addOffset(s string, off uint32) string {
	b := []byte(s)
	carry := off
	for i := len(b) - 1; i >= 0 && carry > 0; i-- {
		sum := uint32(b[i]) + carry&0xff
		b[i] = byte(sum)
		carry = carry>>8 + sum>>8
	}
	return string(b)
}
