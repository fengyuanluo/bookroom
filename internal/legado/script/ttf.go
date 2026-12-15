package script

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/dop251/goja"
)

var errInvalidTTF = errors.New("invalid ttf font")

type ttfFont struct {
	unicodeToGlyphID map[int]int
	unicodeToGlyph   map[int]string
	glyphToUnicode   map[string]int
	glyphs           []string
}

type ttfReader struct {
	data []byte
	err  error
}

func (r *ttfReader) u16(offset int) int {
	if r.err != nil || offset < 0 || offset+2 > len(r.data) {
		r.err = errInvalidTTF
		return 0
	}
	return int(binary.BigEndian.Uint16(r.data[offset:]))
}

func (r *ttfReader) i16(offset int) int { return int(int16(r.u16(offset))) }

func (r *ttfReader) u32(offset int) int {
	if r.err != nil || offset < 0 || offset+4 > len(r.data) {
		r.err = errInvalidTTF
		return 0
	}
	return int(binary.BigEndian.Uint32(r.data[offset:]))
}

const (
	maxTTFTables              = 128
	maxTTFGlyphs              = 65536
	maxTTFMapEntries          = 131072
	maxTTFPointsPerGlyph      = 65536
	maxTTFCompositeDepth      = 8
	maxTTFCompositeComponents = 64
	maxTTFTotalGlyphBytes     = 8 << 20
	maxTTFFingerprintBytes    = 4 << 20
)

func parseTTF(ctx context.Context, data []byte) (*ttfFont, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	r := &ttfReader{data: data}
	numTables := r.u16(4)
	if r.err != nil {
		return nil, r.err
	}
	if numTables <= 0 || numTables > maxTTFTables || 12+numTables*16 > len(data) {
		return nil, errInvalidTTF
	}
	tables := map[string][2]int{}
	for i := 0; i < numTables && r.err == nil; i++ {
		base := 12 + i*16
		if base+16 > len(data) {
			return nil, errInvalidTTF
		}
		off, length := r.u32(base+8), r.u32(base+12)
		if off < 0 || length < 0 || off > len(data) || length > len(data)-off {
			return nil, errInvalidTTF
		}
		tables[string(data[base:base+4])] = [2]int{off, length}
	}
	if r.err != nil {
		return nil, r.err
	}
	for _, tag := range []string{"head", "maxp", "cmap", "loca", "glyf"} {
		table, ok := tables[tag]
		if !ok || table[0] < 0 || table[1] < 0 || table[0] > len(data) || table[1] > len(data)-table[0] {
			return nil, fmt.Errorf("%w: missing %s table", errInvalidTTF, tag)
		}
	}
	font := &ttfFont{unicodeToGlyphID: map[int]int{}, unicodeToGlyph: map[int]string{}, glyphToUnicode: map[string]int{}}
	font.readCmap(ctx, r, tables["cmap"][0], tables["cmap"][1])
	if r.err != nil {
		return nil, r.err
	}
	numGlyphs := r.u16(tables["maxp"][0] + 4)
	if r.err != nil || numGlyphs > maxTTFGlyphs {
		return nil, errInvalidTTF
	}
	longLoca := r.i16(tables["head"][0]+50) != 0
	locaBase, locaLen, glyfBase, glyfLen := tables["loca"][0], tables["loca"][1], tables["glyf"][0], tables["glyf"][1]
	needLocaBytes := (numGlyphs + 1) * 2
	if longLoca {
		needLocaBytes = (numGlyphs + 1) * 4
	}
	if needLocaBytes > locaLen {
		return nil, errInvalidTTF
	}
	offsets := make([]int, numGlyphs+1)
	for i := range offsets {
		if longLoca {
			offsets[i] = r.u32(locaBase + i*4)
		} else {
			offsets[i] = r.u16(locaBase+i*2) * 2
		}
	}
	if r.err != nil {
		return nil, r.err
	}
	budget := memoryBudgetFromContext(ctx)
	var budgetCharged, totalGlyphBytes int64
	chargeGlyph := func(n int64) error {
		if n <= 0 {
			return nil
		}
		if totalGlyphBytes+n > maxTTFTotalGlyphBytes {
			return fmt.Errorf("%w: ttf glyph data exceeds %d bytes", errInvalidTTF, maxTTFTotalGlyphBytes)
		}
		totalGlyphBytes += n
		if budget != nil {
			if err := budget.Acquire(n); err != nil {
				return err
			}
			budgetCharged += n
		}
		return nil
	}
	defer func() {
		if budget != nil && budgetCharged > 0 {
			budget.Release(budgetCharged)
		}
	}()
	font.glyphs = make([]string, numGlyphs)
	for i := 0; i < numGlyphs; i++ {
		if i&255 == 0 && ctx != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		glyph, err := glyphFingerprintAt(ctx, data, glyfBase, glyfLen, offsets, i, nil, 0, chargeGlyph)
		if err != nil {
			return nil, err
		}
		font.glyphs[i] = glyph
	}
	unicodes := make([]int, 0, len(font.unicodeToGlyphID))
	for unicode := range font.unicodeToGlyphID {
		unicodes = append(unicodes, unicode)
	}
	sort.Ints(unicodes)
	for _, unicode := range unicodes {
		id := font.unicodeToGlyphID[unicode]
		if id >= numGlyphs {
			continue
		}
		glyph := font.glyphs[id]
		font.unicodeToGlyph[unicode] = glyph
		if glyph != "" {
			font.glyphToUnicode[glyph] = unicode
		}
	}
	return font, nil
}

func (f *ttfFont) readCmap(ctx context.Context, r *ttfReader, base, cmapLen int) {
	if cmapLen < 4 || base < 0 || base+cmapLen > len(r.data) {
		r.err = errInvalidTTF
		return
	}
	cmapEnd := base + cmapLen
	numTables := r.u16(base + 2)
	if r.err != nil || base+4+numTables*8 > cmapEnd {
		r.err = errInvalidTTF
		return
	}
	seen := map[int]bool{}
	mappedTotal := 0
	for i := 0; i < numTables && r.err == nil; i++ {
		if ctx != nil && ctx.Err() != nil {
			r.err = ctx.Err()
			return
		}
		subOff := r.u32(base + 4 + i*8 + 4)
		if subOff < 0 || subOff > cmapLen {
			r.err = errInvalidTTF
			return
		}
		offset := base + subOff
		if offset+4 > cmapEnd {
			r.err = errInvalidTTF
			return
		}
		if seen[offset] {
			continue
		}
		seen[offset] = true
		switch r.u16(offset) {
		case 0:
			length := r.u16(offset + 2)
			if r.err != nil || length < 6 || offset+length > cmapEnd {
				r.err = errInvalidTTF
				return
			}
			for code := 0; code < length-6 && offset+6+code < cmapEnd; code++ {
				mappedTotal++
				if mappedTotal > maxTTFMapEntries {
					r.err = errInvalidTTF
					return
				}
				if id := int(r.data[offset+6+code]); id != 0 {
					f.unicodeToGlyphID[code] = id
				}
			}
		case 4:
			length := r.u16(offset + 2)
			segCountX2 := r.u16(offset + 6)
			if r.err != nil || length < 16 || offset+length > cmapEnd || segCountX2 == 0 || segCountX2%2 != 0 {
				r.err = errInvalidTTF
				return
			}
			segCount := segCountX2 / 2
			if 16+segCount*8 > length {
				r.err = errInvalidTTF
				return
			}
			endBase := offset + 14
			startBase := endBase + segCount*2 + 2
			deltaBase := startBase + segCount*2
			rangeBase := deltaBase + segCount*2
			glyphBase := rangeBase + segCount*2
			glyphCount := (length - 16 - segCount*8) / 2
			for seg := 0; seg < segCount && r.err == nil; seg++ {
				if ctx != nil && ctx.Err() != nil {
					r.err = ctx.Err()
					return
				}
				start, end := r.u16(startBase+seg*2), r.u16(endBase+seg*2)
				delta, rangeOffset := r.i16(deltaBase+seg*2), r.u16(rangeBase+seg*2)
				if start > end {
					continue
				}
				span := end - start + 1
				if mappedTotal+span > maxTTFMapEntries {
					r.err = errInvalidTTF
					return
				}
				mappedTotal += span
				for code := start; code <= end && r.err == nil; code++ {
					if (code&1023) == 0 && ctx != nil && ctx.Err() != nil {
						r.err = ctx.Err()
						return
					}
					id := 0
					if rangeOffset == 0 {
						id = (code + delta) & 0xFFFF
					} else if index := rangeOffset/2 + code - start + seg - segCount; index >= 0 && index < glyphCount {
						id = r.u16(glyphBase+index*2) + delta
					}
					if id != 0 {
						f.unicodeToGlyphID[code] = id
					}
				}
			}
		case 6:
			if offset+10 > cmapEnd {
				r.err = errInvalidTTF
				return
			}
			first, count := r.u16(offset+6), r.u16(offset+8)
			if r.err != nil || offset+10+count*2 > cmapEnd {
				r.err = errInvalidTTF
				return
			}
			if mappedTotal+count > maxTTFMapEntries {
				r.err = errInvalidTTF
				return
			}
			mappedTotal += count
			for i := 0; i < count && r.err == nil; i++ {
				if (i&1023) == 0 && ctx != nil && ctx.Err() != nil {
					r.err = ctx.Err()
					return
				}
				f.unicodeToGlyphID[first+i] = r.u16(offset + 10 + i*2)
			}
		}
	}
}

func glyphFingerprintAt(
	ctx context.Context,
	data []byte,
	glyfBase, glyfLen int,
	offsets []int,
	index int,
	active map[int]bool,
	depth int,
	charge func(int64) error,
) (string, error) {
	if ctx != nil && ctx.Err() != nil {
		return "", ctx.Err()
	}
	if index < 0 || index+1 >= len(offsets) {
		return "", errInvalidTTF
	}
	start, end := offsets[index], offsets[index+1]
	if start < 0 || start >= end {
		return "", nil
	}
	if start > glyfLen || end > glyfLen {
		return "", fmt.Errorf("%w: glyph %d out of range", errInvalidTTF, index)
	}
	glyfStart := glyfBase + start
	glyfEnd := glyfBase + end
	if glyfStart < 0 || glyfEnd > len(data) || glyfStart > glyfEnd {
		return "", errInvalidTTF
	}
	glyph := data[glyfStart:glyfEnd]
	if len(glyph) < 2 {
		return "", errInvalidTTF
	}
	contours := int(int16(binary.BigEndian.Uint16(glyph[0:2])))
	if contours >= 0 {
		fp, err := glyphFingerprint(glyph)
		if err != nil {
			return "", err
		}
		if charge != nil {
			if err := charge(int64(len(fp))); err != nil {
				return "", err
			}
		}
		return fp, nil
	}
	if len(glyph) < 10 {
		return "", errInvalidTTF
	}
	if depth >= maxTTFCompositeDepth {
		return "", fmt.Errorf("%w: composite glyph depth exceeded", errInvalidTTF)
	}
	if active == nil {
		active = map[int]bool{}
	}
	if active[index] {
		return "", fmt.Errorf("%w: composite glyph cycle", errInvalidTTF)
	}
	active[index] = true
	defer delete(active, index)

	var b strings.Builder
	b.WriteString("c:")
	pos := 10
	components := 0
	for {
		if pos+4 > len(glyph) {
			return "", errInvalidTTF
		}
		flags := binary.BigEndian.Uint16(glyph[pos : pos+2])
		childIdx := int(binary.BigEndian.Uint16(glyph[pos+2 : pos+4]))
		recordStart := pos
		pos += 4
		argLen := 2
		if flags&0x0001 != 0 {
			argLen = 4
		}
		if pos+argLen > len(glyph) {
			return "", errInvalidTTF
		}
		pos += argLen
		transformLen := 0
		switch {
		case flags&0x0008 != 0:
			transformLen = 2
		case flags&0x0040 != 0:
			transformLen = 4
		case flags&0x0080 != 0:
			transformLen = 8
		}
		if pos+transformLen > len(glyph) {
			return "", errInvalidTTF
		}
		pos += transformLen
		childFP, err := glyphFingerprintAt(ctx, data, glyfBase, glyfLen, offsets, childIdx, active, depth+1, charge)
		if err != nil {
			return "", err
		}
		if components > 0 {
			b.WriteByte(';')
		}
		b.WriteString(hex.EncodeToString(glyph[recordStart:pos]))
		b.WriteByte('=')
		b.WriteString(childFP)
		if b.Len() > maxTTFFingerprintBytes {
			return "", fmt.Errorf("%w: composite glyph expansion exceeds %d bytes", errInvalidTTF, maxTTFFingerprintBytes)
		}
		components++
		if components > maxTTFCompositeComponents {
			return "", fmt.Errorf("%w: too many composite glyph components", errInvalidTTF)
		}
		if flags&0x0020 == 0 {
			break
		}
	}
	fp := b.String()
	if charge != nil {
		if err := charge(int64(len(fp))); err != nil {
			return "", err
		}
	}
	return fp, nil
}

func glyphFingerprint(glyph []byte) (string, error) {
	r := &ttfReader{data: glyph}
	contours := r.i16(0)
	if r.err != nil {
		return "", r.err
	}
	if contours < 0 {
		return "", errInvalidTTF
	}
	points := 0
	if contours > 0 {
		points = r.u16(10+(contours-1)*2) + 1
	}
	if r.err != nil || points < 0 || points > maxTTFPointsPerGlyph {
		return "", errInvalidTTF
	}
	pos := 10 + contours*2
	pos += 2 + r.u16(pos)
	flags := make([]byte, 0, points)
	for len(flags) < points {
		if pos >= len(glyph) {
			return "", errInvalidTTF
		}
		flag := glyph[pos]
		pos++
		flags = append(flags, flag)
		if flag&0x08 != 0 {
			if pos >= len(glyph) {
				return "", errInvalidTTF
			}
			for repeat := int(glyph[pos]); repeat > 0 && len(flags) < points; repeat-- {
				flags = append(flags, flag)
			}
			pos++
		}
	}
	readAxis := func(shortBit, sameBit byte) ([]int, error) {
		values := make([]int, points)
		for i, flag := range flags {
			switch {
			case flag&shortBit != 0:
				if pos >= len(glyph) {
					return nil, errInvalidTTF
				}
				value := int(glyph[pos])
				pos++
				if flag&sameBit == 0 {
					value = -value
				}
				values[i] = value
			case flag&sameBit != 0:
				values[i] = 0
			default:
				values[i] = r.i16(pos)
				pos += 2
			}
		}
		return values, r.err
	}
	xs, err := readAxis(0x02, 0x10)
	if err != nil {
		return "", err
	}
	ys, err := readAxis(0x04, 0x20)
	if err != nil {
		return "", err
	}
	parts := make([]string, points)
	for i := range parts {
		parts[i] = strconv.Itoa(xs[i]) + "," + strconv.Itoa(ys[i])
	}
	return strings.Join(parts, "|"), nil
}

func (f *ttfFont) GlyfIDByUnicode(unicode int) int { return f.unicodeToGlyphID[unicode] }
func (f *ttfFont) GlyfByUnicode(unicode int) (string, bool) {
	glyph, ok := f.unicodeToGlyph[unicode]
	return glyph, ok && glyph != ""
}
func (f *ttfFont) UnicodeByGlyf(glyph string) int { return f.glyphToUnicode[glyph] }

func isBlankUnicode(unicode int) bool {
	switch unicode {
	case 0x0009, 0x0020, 0x00A0, 0x2002, 0x2003, 0x2007, 0x200A, 0x200B, 0x200C, 0x200D, 0x202F, 0x205F:
		return true
	}
	return false
}

func replaceFont(text string, errorFont, correctFont *ttfFont, filter bool) string {
	if errorFont == nil || correctFont == nil {
		return text
	}
	var b strings.Builder
	b.Grow(len(text))
	for _, char := range text {
		code := int(char)
		if isBlankUnicode(code) {
			b.WriteRune(char)
			continue
		}
		glyph, ok := errorFont.GlyfByUnicode(code)
		if errorFont.GlyfIDByUnicode(code) == 0 {
			ok = false
		}
		if filter && !ok {
			continue
		}
		if ok {
			if mapped := correctFont.UnicodeByGlyf(glyph); mapped != 0 {
				b.WriteRune(rune(mapped))
				continue
			}
		}
		b.WriteRune(char)
	}
	return b.String()
}

const (
	ttfHandleProperty   = "__ttf"
	defaultTTFCacheSize = 32
)

type ttfCache struct {
	mu       sync.Mutex
	capacity int
	order    [][sha256.Size]byte
	entries  map[[sha256.Size]byte]*ttfFont
}

func newTTFCache(capacity int) *ttfCache {
	return &ttfCache{capacity: capacity, entries: make(map[[sha256.Size]byte]*ttfFont)}
}

func (c *ttfCache) get(data []byte) (*ttfFont, bool) {
	key := sha256.Sum256(data)
	c.mu.Lock()
	defer c.mu.Unlock()
	font, ok := c.entries[key]
	return font, ok
}

func (c *ttfCache) put(data []byte, font *ttfFont) {
	key := sha256.Sum256(data)
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.entries[key]; ok {
		return
	}
	if len(c.order) >= c.capacity {
		oldest := c.order[0]
		c.order = c.order[1:]
		delete(c.entries, oldest)
	}
	c.entries[key] = font
	c.order = append(c.order, key)
}

func (r *Runtime) parseTTFCached(ctx context.Context, data []byte, useCache bool) (*ttfFont, error) {
	if useCache {
		if font, ok := r.ttfCache.get(data); ok {
			return font, nil
		}
	}
	font, err := parseTTF(ctx, data)
	if err != nil {
		return nil, err
	}
	if useCache {
		r.ttfCache.put(data, font)
	}
	return font, nil
}

// queryTTFValue supports queryTTF(data, useCache=true).
func (r *Runtime) queryTTFValue(runCtx evalContext, vm *goja.Runtime, call goja.FunctionCall) goja.Value {
	if len(call.Arguments) == 0 {
		return goja.Null()
	}
	value := call.Argument(0)
	if goja.IsUndefined(value) || goja.IsNull(value) {
		return goja.Null()
	}
	useCache := true
	if len(call.Arguments) > 1 && !goja.IsUndefined(call.Argument(1)) && !goja.IsNull(call.Argument(1)) {
		useCache = call.Argument(1).ToBoolean()
	}
	var data []byte
	if text, ok := value.Export().(string); ok {
		if isAbsURL(text) {
			body, _, err := r.fetchBytes(runCtx, vm, text)
			if err != nil {
				throwJS(vm, err)
			}
			data = body
		} else {
			data = base64DecodeLenient(text)
		}
	} else {
		data = bytesFromJSVMCtx(runCtx.ctx, vm, value)
	}
	if len(data) == 0 {
		return goja.Null()
	}
	font, err := r.parseTTFCached(runCtx.ctx, data, useCache)
	if err != nil {
		throwJS(vm, err)
	}
	obj := vm.NewObject()
	_ = obj.DefineDataProperty(ttfHandleProperty, vm.ToValue(font), goja.FLAG_FALSE, goja.FLAG_FALSE, goja.FLAG_FALSE)
	_ = obj.Set("getGlyfIdByUnicode", font.GlyfIDByUnicode)
	_ = obj.Set("getGlyfByUnicode", func(unicode int) goja.Value {
		if glyph, ok := font.GlyfByUnicode(unicode); ok {
			return vm.ToValue(glyph)
		}
		return goja.Null()
	})
	_ = obj.Set("getUnicodeByGlyf", font.UnicodeByGlyf)
	_ = obj.Set("getGlyfById", func(id int) goja.Value {
		if id < 0 || id >= len(font.glyphs) || font.glyphs[id] == "" {
			return goja.Null()
		}
		return vm.ToValue(font.glyphs[id])
	})
	_ = obj.Set("isBlankUnicode", isBlankUnicode)
	return obj
}

func exportedTTF(value goja.Value) *ttfFont {
	obj, ok := value.(*goja.Object)
	if !ok {
		return nil
	}
	handle := obj.Get(ttfHandleProperty)
	if handle == nil {
		return nil
	}
	font, _ := handle.Export().(*ttfFont)
	return font
}
