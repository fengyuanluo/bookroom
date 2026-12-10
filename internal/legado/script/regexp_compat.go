package script

import (
	"container/list"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/dlclark/regexp2"
	"github.com/dop251/goja"
	gojaparser "github.com/dop251/goja/parser"
)

func init() {
	// regexp2 defaults clockPeriod to 100ms and makeDeadline adds +clockPeriod,
	// so a 50ms MatchTimeout otherwise takes 150-250ms before tripping.
	// Using 10ms keeps the 50ms budget at 5x clockPeriod (regexp2's recommended
	// granularity) while the background clock still auto-exits when idle.
	regexp2.SetTimeoutCheckPeriod(10 * time.Millisecond)
}

type re2CompatKey struct {
	pattern string
	dotAll  bool
	unicode bool
}

type re2CompatCache struct {
	mu      sync.Mutex
	cap     int
	order   *list.List
	entries map[re2CompatKey]*list.Element
}

type re2CompatEntry struct {
	key re2CompatKey
	ok  bool
}

var defaultRE2CompatCache = &re2CompatCache{
	cap:     1024,
	order:   list.New(),
	entries: make(map[re2CompatKey]*list.Element),
}

func isRE2Compatible(pattern string, dotAll, unicode bool) bool {
	if len(pattern) > maxJSRegexPatternLen {
		return false
	}
	key := re2CompatKey{pattern: pattern, dotAll: dotAll, unicode: unicode}
	defaultRE2CompatCache.mu.Lock()
	if elem, ok := defaultRE2CompatCache.entries[key]; ok {
		defaultRE2CompatCache.order.MoveToBack(elem)
		res := elem.Value.(*re2CompatEntry).ok
		defaultRE2CompatCache.mu.Unlock()
		return res
	}
	defaultRE2CompatCache.mu.Unlock()

	ok := false
	if transformed, err := gojaparser.TransformRegExp(pattern, dotAll, unicode); err == nil && len(transformed) <= maxJSRegexPatternLen*2 {
		if _, err := regexp.Compile(transformed); err == nil {
			ok = true
		}
	}

	defaultRE2CompatCache.mu.Lock()
	defer defaultRE2CompatCache.mu.Unlock()
	if elem, exists := defaultRE2CompatCache.entries[key]; exists {
		defaultRE2CompatCache.order.MoveToBack(elem)
		return elem.Value.(*re2CompatEntry).ok
	}
	defaultRE2CompatCache.entries[key] = defaultRE2CompatCache.order.PushBack(&re2CompatEntry{key: key, ok: ok})
	for defaultRE2CompatCache.order.Len() > defaultRE2CompatCache.cap {
		oldest := defaultRE2CompatCache.order.Front()
		delete(defaultRE2CompatCache.entries, oldest.Value.(*re2CompatEntry).key)
		defaultRE2CompatCache.order.Remove(oldest)
	}
	return ok
}

type nativeRE2Entry struct {
	key   regexp2CacheKey
	re    *regexp.Regexp
	named map[string]int
}

var defaultNativeRE2Cache = struct {
	mu      sync.Mutex
	cap     int
	order   *list.List
	entries map[regexp2CacheKey]*list.Element
}{
	cap:     jsRegexCacheCapacity,
	order:   list.New(),
	entries: make(map[regexp2CacheKey]*list.Element),
}

func compileNativeRE2(pattern, flags string) (*regexp.Regexp, map[string]int, bool) {
	if len(pattern) > maxJSRegexPatternLen {
		return nil, nil, false
	}
	normFlags := normalizeRegexp2Flags(flags)
	key := regexp2CacheKey{pattern: pattern, flags: normFlags}
	defaultNativeRE2Cache.mu.Lock()
	if elem, ok := defaultNativeRE2Cache.entries[key]; ok {
		defaultNativeRE2Cache.order.MoveToBack(elem)
		ent := elem.Value.(*nativeRE2Entry)
		defaultNativeRE2Cache.mu.Unlock()
		return ent.re, ent.named, ent.re != nil
	}
	defaultNativeRE2Cache.mu.Unlock()

	var re *regexp.Regexp
	var named map[string]int
	transformed, err := gojaparser.TransformRegExp(pattern, strings.ContainsRune(normFlags, 's'), strings.ContainsRune(normFlags, 'u'))
	if err == nil && len(transformed) <= maxJSRegexPatternLen*2 {
		reFlags := ""
		if strings.ContainsRune(normFlags, 'i') {
			reFlags += "i"
		}
		if strings.ContainsRune(normFlags, 'm') {
			reFlags += "m"
		}
		if reFlags != "" {
			transformed = "(?" + reFlags + ":" + transformed + ")"
		}
		if compiled, cerr := regexp.Compile(transformed); cerr == nil {
			re = compiled
			for idx, gname := range compiled.SubexpNames() {
				if idx == 0 || gname == "" {
					continue
				}
				if named == nil {
					named = make(map[string]int)
				}
				named[gname] = idx
			}
		}
	}

	defaultNativeRE2Cache.mu.Lock()
	defer defaultNativeRE2Cache.mu.Unlock()
	if elem, exists := defaultNativeRE2Cache.entries[key]; exists {
		defaultNativeRE2Cache.order.MoveToBack(elem)
		ent := elem.Value.(*nativeRE2Entry)
		return ent.re, ent.named, ent.re != nil
	}
	defaultNativeRE2Cache.entries[key] = defaultNativeRE2Cache.order.PushBack(&nativeRE2Entry{key: key, re: re, named: named})
	for defaultNativeRE2Cache.order.Len() > defaultNativeRE2Cache.cap {
		oldest := defaultNativeRE2Cache.order.Front()
		delete(defaultNativeRE2Cache.entries, oldest.Value.(*nativeRE2Entry).key)
		defaultNativeRE2Cache.order.Remove(oldest)
	}
	return re, named, re != nil
}

type regexp2CacheKey struct {
	pattern string
	flags   string
}

type regexp2CacheEntry struct {
	key regexp2CacheKey
	re  *regexp2.Regexp
}

type regexp2Cache struct {
	mu      sync.Mutex
	cap     int
	order   *list.List
	entries map[regexp2CacheKey]*list.Element
}

var defaultJSRegexp2Cache = &regexp2Cache{
	cap:     jsRegexCacheCapacity,
	order:   list.New(),
	entries: make(map[regexp2CacheKey]*list.Element),
}

func compileSafeJSRegexp2(pattern, flags string) (*regexp2.Regexp, error) {
	normFlags := normalizeRegexp2Flags(flags)
	key := regexp2CacheKey{pattern: pattern, flags: normFlags}
	defaultJSRegexp2Cache.mu.Lock()
	if elem, ok := defaultJSRegexp2Cache.entries[key]; ok {
		defaultJSRegexp2Cache.order.MoveToBack(elem)
		re := elem.Value.(*regexp2CacheEntry).re
		defaultJSRegexp2Cache.mu.Unlock()
		return re, nil
	}
	defaultJSRegexp2Cache.mu.Unlock()

	opts := regexp2.RegexOptions(regexp2.ECMAScript)
	if strings.ContainsRune(normFlags, 'i') {
		opts |= regexp2.IgnoreCase
	}
	if strings.ContainsRune(normFlags, 'm') {
		opts |= regexp2.Multiline
	}
	if strings.ContainsRune(normFlags, 's') {
		opts |= regexp2.Singleline
	}
	if strings.ContainsRune(normFlags, 'u') {
		opts |= regexp2.Unicode
	}
	re, err := regexp2.Compile(pattern, opts)
	if err != nil {
		return nil, err
	}
	re.MatchTimeout = maxJSRegexTimeout

	defaultJSRegexp2Cache.mu.Lock()
	defer defaultJSRegexp2Cache.mu.Unlock()
	if elem, ok := defaultJSRegexp2Cache.entries[key]; ok {
		defaultJSRegexp2Cache.order.MoveToBack(elem)
		return elem.Value.(*regexp2CacheEntry).re, nil
	}
	defaultJSRegexp2Cache.entries[key] = defaultJSRegexp2Cache.order.PushBack(&regexp2CacheEntry{key: key, re: re})
	for defaultJSRegexp2Cache.order.Len() > defaultJSRegexp2Cache.cap {
		oldest := defaultJSRegexp2Cache.order.Front()
		delete(defaultJSRegexp2Cache.entries, oldest.Value.(*regexp2CacheEntry).key)
		defaultJSRegexp2Cache.order.Remove(oldest)
	}
	return re, nil
}

func normalizeRegexp2Flags(flags string) string {
	var b [4]byte
	n := 0
	if strings.ContainsRune(flags, 'i') {
		b[n] = 'i'
		n++
	}
	if strings.ContainsRune(flags, 'm') {
		b[n] = 'm'
		n++
	}
	if strings.ContainsRune(flags, 's') {
		b[n] = 's'
		n++
	}
	if strings.ContainsRune(flags, 'u') {
		b[n] = 'u'
		n++
	}
	return string(b[:n])
}

func isASCIIString(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

func canUseNativeRE2(pattern, flags, input string, lastIndex int64) bool {
	if lastIndex != 0 || strings.ContainsRune(flags, 'y') || !isASCIIString(input) {
		return false
	}
	if len(pattern) > maxJSRegexPatternLen {
		return false
	}
	return isRE2Compatible(pattern, strings.ContainsRune(flags, 's'), strings.ContainsRune(flags, 'u'))
}

type runeUTF16Text struct {
	runes       []rune
	runeToUTF16 []int
	ascii       bool
}

func prepareRuneUTF16Text(s string) runeUTF16Text {
	runes := make([]rune, len(s))
	for i := 0; i < len(s); i++ {
		b := s[i]
		if b >= 0x80 {
			offsets := make([]int, i+1, len(s)+1)
			for j := 0; j <= i; j++ {
				offsets[j] = j
			}
			runes = runes[:i]
			u16 := i
			for _, r := range s[i:] {
				runes = append(runes, r)
				if r > 0xFFFF {
					u16 += 2
				} else {
					u16++
				}
				offsets = append(offsets, u16)
			}
			return runeUTF16Text{runes: runes, runeToUTF16: offsets}
		}
		runes[i] = rune(b)
	}
	return runeUTF16Text{runes: runes, ascii: true}
}

func (t runeUTF16Text) utf16Len() int {
	if t.ascii {
		return len(t.runes)
	}
	return t.runeToUTF16[len(t.runes)]
}

func (t runeUTF16Text) toUTF16(runeIdx int) int {
	if t.ascii {
		return runeIdx
	}
	if runeIdx < 0 {
		return 0
	}
	if runeIdx >= len(t.runeToUTF16) {
		return t.utf16Len()
	}
	return t.runeToUTF16[runeIdx]
}

func (t runeUTF16Text) toRune(utf16Idx int) int {
	if utf16Idx <= 0 {
		return 0
	}
	if t.ascii {
		if utf16Idx > len(t.runes) {
			return len(t.runes)
		}
		return utf16Idx
	}
	if utf16Idx >= t.utf16Len() {
		return len(t.runes)
	}
	idx := sort.Search(len(t.runeToUTF16), func(i int) bool {
		return t.runeToUTF16[i] >= utf16Idx
	})
	return idx
}

func (t runeUTF16Text) sliceUTF16(start, end int) string {
	if start < 0 {
		start = 0
	}
	if end < start {
		end = start
	}
	if t.ascii {
		if start > len(t.runes) {
			start = len(t.runes)
		}
		if end > len(t.runes) {
			end = len(t.runes)
		}
		return string(t.runes[start:end])
	}
	rs, re := t.toRune(start), t.toRune(end)
	return string(t.runes[rs:re])
}

func (t runeUTF16Text) advanceUTF16(pos int, unicode bool) int {
	next := pos + 1
	if !unicode || t.ascii {
		return next
	}
	ri := t.toRune(pos)
	if ri < len(t.runes) && t.runes[ri] > 0xFFFF && pos == t.runeToUTF16[ri] {
		return pos + 2
	}
	return next
}

type safeMatchData struct {
	matched    bool
	startUTF16 int
	endUTF16   int
	captures   []string
	hasCapture []bool
	named      map[string]int
}

func prepareRegexp2Match(vm *goja.Runtime, pattern, flags string) (*regexp2.Regexp, map[string]int) {
	if len(pattern) > maxJSRegexPatternLen {
		panic(vm.NewGoError(fmt.Errorf("%w: RegExp pattern exceeds size limit", ErrScriptFailed)))
	}
	re, err := compileSafeJSRegexp2(pattern, flags)
	if err != nil {
		panic(vm.NewGoError(fmt.Errorf("%w: invalid RegExp: %v", ErrScriptFailed, err)))
	}
	var named map[string]int
	for _, gname := range re.GetGroupNames() {
		if gname == "" || isDigitsOnly(gname) {
			continue
		}
		if idx := re.GroupNumberFromName(gname); idx > 0 {
			if named == nil {
				named = make(map[string]int)
			}
			named[gname] = idx
		}
	}
	return re, named
}

func execPreparedRegexp2Match(vm *goja.Runtime, re *regexp2.Regexp, named map[string]int, txt runeUTF16Text, startUTF16 int, sticky bool) safeMatchData {
	checkVMGuard(vm)
	if startUTF16 < 0 {
		startUTF16 = 0
	}
	if startUTF16 > txt.utf16Len() {
		return safeMatchData{}
	}
	startRune := txt.toRune(startUTF16)
	m, err := re.FindRunesMatchStartingAt(txt.runes, startRune)
	if err != nil {
		// Classify regexp2 match timeout/errors as ErrScriptFailed before checking
		// the outer VM deadline, and bound the message immediately since regexp2
		// embeds the entire input text in timeout errors.
		wrapped := fmt.Errorf("%w: %s", ErrScriptFailed, formatBoundedScriptErr(err))
		if vm != nil {
			vm.Interrupt(wrapped)
		}
		panic(wrapped)
	}
	checkVMGuard(vm)
	if m == nil || (sticky && m.Index != startRune) {
		return safeMatchData{}
	}
	groups := m.Groups()
	captures := make([]string, len(groups))
	hasCapture := make([]bool, len(groups))
	for i, g := range groups {
		if len(g.Captures) > 0 {
			hasCapture[i] = true
			captures[i] = string(txt.runes[g.Index : g.Index+g.Length])
		}
	}
	return safeMatchData{
		matched:    true,
		startUTF16: txt.toUTF16(m.Index),
		endUTF16:   txt.toUTF16(m.Index + m.Length),
		captures:   captures,
		hasCapture: hasCapture,
		named:      named,
	}
}

func runRegexp2Match(vm *goja.Runtime, pattern, flags string, txt runeUTF16Text, startUTF16 int, sticky bool) safeMatchData {
	re, named := prepareRegexp2Match(vm, pattern, flags)
	return execPreparedRegexp2Match(vm, re, named, txt, startUTF16, sticky)
}

func isDigitsOnly(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func matchDataToJSArray(vm *goja.Runtime, input string, md safeMatchData) *goja.Object {
	items := make([]any, len(md.captures))
	for i := range md.captures {
		if md.hasCapture[i] {
			items[i] = md.captures[i]
		} else {
			items[i] = goja.Undefined()
		}
	}
	arr := vm.NewArray(items...)
	_ = arr.Set("index", md.startUTF16)
	_ = arr.Set("input", input)
	if len(md.named) > 0 {
		groups := vm.NewObject()
		for name, idx := range md.named {
			if idx >= 0 && idx < len(md.captures) && md.hasCapture[idx] {
				_ = groups.Set(name, md.captures[idx])
			} else {
				_ = groups.Set(name, goja.Undefined())
			}
		}
		_ = arr.Set("groups", groups)
	} else {
		_ = arr.Set("groups", goja.Undefined())
	}
	return arr
}

func extractStdRegExpMeta(vm *goja.Runtime, val goja.Value) (obj *goja.Object, pattern, flags string, lastIndex int64, ok bool) {
	o, isObj := val.(*goja.Object)
	if !isObj || o == nil {
		return nil, "", "", 0, false
	}
	if o.ClassName() != "RegExp" {
		return nil, "", "", 0, false
	}
	srcVal := o.Get("source")
	flagsVal := o.Get("flags")
	if srcVal == nil || goja.IsUndefined(srcVal) || flagsVal == nil || goja.IsUndefined(flagsVal) {
		return nil, "", "", 0, false
	}
	liVal := o.Get("lastIndex")
	var li int64
	if liVal != nil && !goja.IsUndefined(liVal) && !goja.IsNull(liVal) {
		li = liVal.ToInteger()
	}
	return o, srcVal.String(), flagsVal.String(), li, true
}
