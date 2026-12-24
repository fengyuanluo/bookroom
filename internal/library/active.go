package library

import (
	"bytes"
	"html"
	"strconv"
	"strings"
)

// Active-content scanner (F-18/B-11).
//
// The previous defence was three regexes over a whole in-memory document,
// which missed `<svg/onload=>` ('/' separator), onbegin, SMIL
// <animate attributeName="href" values="javascript:...">, <object data=
// "data:text/html">, entity/control-char encoded schemes, and anything past
// byte 4096 in FB2. This is a small streaming tag/attribute parser instead:
// it tokenises markup the way a reader's HTML/XML parser would (quoted and
// unquoted attributes, '/' separators, namespaces, comments, CDATA, raw-text
// elements), entity-decodes attribute values, and rejects banned elements,
// known event-handler attributes and unsafe URL schemes. Memory is bounded
// (one tag's names + a normalised value prefix), so EPUB entries and whole
// FB2 files are scanned as streams with ctx checks by the caller.
//
// It is a reject-list at ingest, not a sanitiser: interactive EPUB content
// (script/form/object/iframe/SMIL animation) is refused outright, matching
// the pre-existing script rejection.

var bannedActiveTags = map[string]bool{
	"script": true, "iframe": true, "object": true, "embed": true,
	"form": true, "base": true, "applet": true, "frame": true,
	"frameset": true, "animate": true, "animatemotion": true,
	"animatetransform": true, "set": true, "handler": true,
	"listener": true, "isindex": true, "keygen": true,
}

// Known HTML/SVG/SMIL event-handler attribute names. A prefix rule would
// false-positive on benign attributes such as ongoing=, and browsers only
// fire handlers they know, so the set is explicit and comprehensive.
var eventHandlerAttrs = map[string]bool{}

func init() {
	for _, n := range strings.Fields(`
		abort activate afterprint animationcancel animationend animationiteration
		animationstart auxclick begin beforecopy beforecut beforeinput beforematch
		beforepaste beforeprint beforetoggle beforeunload blur canplay
		canplaythrough change click close contextmenu copy cuechange cut dblclick
		drag dragend dragenter dragleave dragover dragstart drop durationchange
		emptied end ended error focus focusin focusout formdata gotpointercapture
		hashchange input invalid keydown keypress keyup languagechange load
		loadeddata loadedmetadata loadstart lostpointercapture message
		messageerror mousedown mouseenter mouseleave mousemove mouseout mouseover
		mouseup mousewheel offline online pagehide pageshow paste pause play
		playing pointercancel pointerdown pointerenter pointerleave pointermove
		pointerout pointerover pointerup popstate progress ratechange repeat reset
		resize scroll scrollend search seeked seeking select slotchange stalled
		storage submit suspend timeupdate toggle touchcancel touchend touchmove
		touchstart transitioncancel transitionend transitionrun transitionstart
		unload volumechange waiting wheel zoom`) {
		eventHandlerAttrs["on"+n] = true
	}
}

var urlAttrs = map[string]bool{
	"href": true, "src": true, "action": true, "formaction": true,
	"data": true, "poster": true, "background": true, "cite": true,
	"longdesc": true, "manifest": true, "code": true, "codebase": true,
	"classid": true, "usemap": true, "profile": true, "dynsrc": true,
	"lowsrc": true, "xlink:href": true,
}

func unsafeURLScheme(normalised string) bool {
	// normalised: entity-decoded, lower-cased, controls/tab/newline removed,
	// leading spaces trimmed (see valueNormaliser).
	for _, p := range []string{
		"javascript:", "vbscript:", "livescript:", "mhtml:", "file:",
		"data:text/html", "data:image/svg+xml", "data:application/xhtml+xml",
	} {
		if strings.HasPrefix(normalised, p) {
			return true
		}
	}
	return false
}

func unsafeCSS(normalised string) bool {
	// normalised: lower-cased, whitespace/controls removed, CSS escapes decoded,
	// comments stripped, and quotes removed from url(...) values.
	for _, p := range []string{
		"expression(", "javascript:", "vbscript:", "-moz-binding",
		"behavior:", "url(data:text/html", "url(data:image/svg+xml",
	} {
		if strings.Contains(normalised, p) {
			return true
		}
	}
	return false
}

const (
	scanText    = iota
	scanMarkup  // just saw '<'
	scanDecl    // <! ... > (doctype etc.)
	scanComment // <!-- ... -->
	scanCDATA   // <![CDATA[ ... ]]>
	scanPI      // <? ... ?>
	scanEndTag  // </name ... >
	scanTag     // <name attrs...>
	scanRawText // inside style/title/textarea/... until matching end tag
)

const (
	tagNamePhase = iota
	tagBeforeAttr
	tagAttrName
	tagAfterAttrName
	tagBeforeValue
	tagValueQuoted
	tagValueUnquoted
)

type declKeyword struct {
	word         string
	roll         int
	leftBoundary bool
}

var declKeywords = [2]declKeyword{{word: "system"}, {word: "public"}}

type activeContentScanner struct {
	found bool
	state int

	declPrefix      []byte // bytes after "<!" while deciding comment/cdata/decl
	declQuote       byte
	declDepth       int            // '[' depth inside doctype subset
	declPrevWasName bool           // previous declaration byte was a name byte (word boundary)
	entityRoll      int            // rolling match progress for "<!entity" inside decl
	sawEntity       bool           // inner ENTITY decl seen; external (SYSTEM/PUBLIC) ones are unsafe
	declIsEntity    bool           // declaration began with <!ENTITY (top-level external entity)
	declHead        []byte         // lower-case leading keyword bytes of the declaration
	declKeywords    [2]declKeyword // rolling matchers for "system" and "public" inside decl
	commentPos      int            // bytes seen in current comment (abrupt-close detection)
	tagPrev         byte           // previous byte inside current tag (self-closing detect)

	termPos int // rolling terminator match (comment/cdata/pi)

	piBuf []byte

	rawTag               string // lower-case raw-text element name, "" if none
	rawMatch             int    // rolling match of "</"+rawTag
	rawMatchNeedBoundary bool   // matched "</"+rawTag at chunk end; awaiting boundary byte
	styleTail            string

	// current tag
	phase      int
	tagName    []byte
	attrName   []byte
	quote      byte
	valNorm    []byte // normalised value prefix (scheme check)
	styleVal   []byte
	customEnt  bool // value contained a non-standard entity reference
	entity     []byte
	inEntity   bool
	metaAttrs  map[string]string
	pendingRaw string
}

func newActiveContentScanner() *activeContentScanner {
	return &activeContentScanner{state: scanText}
}

func (s *activeContentScanner) active() bool { return s.found }

func containsActiveHTMLScript(b []byte) bool {
	sc := newActiveContentScanner()
	sc.write(b)
	return sc.active()
}

// scanActiveStream feeds r through a scanner in bounded chunks, checking ctx
// per chunk and enforcing maxBytes on the decompressed stream. It returns the
// number of bytes read.
func (s *activeContentScanner) write(b []byte) {
	for len(b) > 0 {
		switch s.state {
		case scanText:
			i := bytes.IndexByte(b, '<')
			if i < 0 {
				return
			}
			b = b[i+1:]
			s.state = scanMarkup
		case scanRawText:
			b = s.writeRawText(b)
		default:
			s.step(b[0])
			b = b[1:]
		}
		if s.found {
			// Keep consuming cheaply is unnecessary; caller checks active().
			// Still must not lose state if caller keeps writing, but verdict
			// is already final.
			return
		}
	}
}

func (s *activeContentScanner) writeRawText(b []byte) []byte {
	// Search for "</rawTag" case-insensitively followed by a valid tag-name
	// boundary (whitespace, '/', or '>'), feeding style content to the CSS
	// checker on the way. Rolling match handles chunk splits. rawTag is the
	// full lower-cased tag name (including any namespace prefix) so <dc:title>
	// matches </dc:title> and </title> cannot close it.
	pat := "</" + s.rawTag
	for len(b) > 0 {
		if s.rawMatchNeedBoundary {
			s.rawMatchNeedBoundary = false
			if isSpaceByte(b[0]) || b[0] == '/' || b[0] == '>' {
				s.rawMatch = 0
				s.rawTag = ""
				s.styleTail = ""
				s.state = scanEndTag
				s.tagName = s.tagName[:0]
				return b
			}
			// Not a real closing tag: the partial match was literal content.
			if s.rawTag == "style" {
				s.feedStyleText([]byte(pat))
			}
			s.rawMatch = 0
			continue // retry b[0]
		}
		c := b[0]
		want := pat[s.rawMatch]
		if lowerByte(c) == want {
			s.rawMatch++
			b = b[1:]
			if s.rawMatch == len(pat) {
				if len(b) == 0 {
					// Chunk ended right after "</rawTag"; defer boundary decision to next chunk.
					s.rawMatchNeedBoundary = true
					return b
				}
				// Require an ASCII whitespace, '/', or '>' after the closing tag
				// name so "</stylex" cannot exit <style> raw-text mode early.
				if isSpaceByte(b[0]) || b[0] == '/' || b[0] == '>' {
					s.rawMatch = 0
					s.rawTag = ""
					s.styleTail = ""
					s.state = scanEndTag
					s.tagName = s.tagName[:0]
					return b
				}
				// Not a real closing tag: the partial match was literal content.
				if s.rawTag == "style" {
					s.feedStyleText([]byte(pat))
				}
				s.rawMatch = 0
				continue
			}
			continue
		}
		if s.rawMatch > 0 {
			// The partial match was literal text.
			if s.rawTag == "style" {
				s.feedStyleText([]byte(pat[:s.rawMatch]))
			}
			s.rawMatch = 0
			continue // retry c
		}
		// Fast-forward to the next '<'.
		if s.rawTag == "style" {
			i := bytes.IndexByte(b, '<')
			if i < 0 {
				s.feedStyleText(b)
				return nil
			}
			if i > 0 {
				s.feedStyleText(b[:i])
				b = b[i:]
				continue
			}
		} else if c != '<' {
			i := bytes.IndexByte(b, '<')
			if i < 0 {
				return nil
			}
			b = b[i:]
			continue
		}
		// c == '<' but next byte may not be '/'; consume via match attempt.
		s.rawMatch = 1
		b = b[1:]
	}
	return b
}

func (s *activeContentScanner) feedStyleText(b []byte) {
	// Keep a bounded raw tail so CSS comments/quotes split across writes are
	// normalised as one stream; normaliseCSS strips comments and quotes.
	combined := s.styleTail + string(b)
	if unsafeCSS(normaliseCSS(combined)) {
		s.found = true
	}
	if len(combined) > 512 {
		combined = combined[len(combined)-512:]
	}
	s.styleTail = combined
}

// normaliseCSS lower-cases, drops whitespace/controls, strips comments and
// quote characters inside url(...) and decodes CSS backslash escapes (\6a,
// \00006a, \j) so obfuscated schemes compare equal.
func normaliseCSS(in string) string {
	var out strings.Builder
	out.Grow(len(in))
	for i := 0; i < len(in); i++ {
		c := in[i]
		if c == '/' && i+1 < len(in) && in[i+1] == '*' {
			// CSS comment: skip through */
			i += 2
			for i+1 < len(in) && !(in[i] == '*' && in[i+1] == '/') {
				i++
			}
			if i+1 < len(in) {
				i++
			}
			continue
		}
		if c == '\\' && i+1 < len(in) {
			j := i + 1
			hex := ""
			for j < len(in) && len(hex) < 6 && isHex(in[j]) {
				hex += string(in[j])
				j++
			}
			if hex != "" {
				if n, err := strconv.ParseInt(hex, 16, 32); err == nil && n > 0 && n < 128 {
					out.WriteByte(lowerByte(byte(n)))
				}
				if j < len(in) && (in[j] == ' ' || in[j] == '\t' || in[j] == '\n') {
					j++
				}
				i = j - 1
				continue
			}
			out.WriteByte(lowerByte(in[i+1]))
			i++
			continue
		}
		if c <= ' ' || c == 0x7f {
			continue
		}
		if c == '"' || c == '\'' {
			// Strip quotes so url("data:...")/url('data:...') normalises identically.
			continue
		}
		out.WriteByte(lowerByte(c))
	}
	return out.String()
}

func isHex(c byte) bool {
	return ('0' <= c && c <= '9') || ('a' <= c && c <= 'f') || ('A' <= c && c <= 'F')
}

func lowerByte(c byte) byte {
	if 'A' <= c && c <= 'Z' {
		return c + ('a' - 'A')
	}
	return c
}

func isSpaceByte(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f'
}

func isNameByte(c byte) bool {
	return ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z') ||
		('0' <= c && c <= '9') || c == ':' || c == '-' || c == '_' || c == '.'
}

func localName(name string) string {
	if i := strings.LastIndexByte(name, ':'); i >= 0 {
		return name[i+1:]
	}
	return name
}

func (s *activeContentScanner) step(c byte) {
	switch s.state {
	case scanMarkup:
		switch {
		case c == '<':
			// Stay in scanMarkup (HTML5 tag-open reconsumption) so <<script> cannot bypass.
		case c == '!':
			s.state = scanDecl
			s.declPrefix = s.declPrefix[:0]
			s.declHead = s.declHead[:0]
			s.declQuote = 0
			s.declDepth = 0
			s.entityRoll = 0
			s.sawEntity = false
			s.declIsEntity = false
			s.declKeywords = [2]declKeyword{{word: "system"}, {word: "public"}}
		case c == '?':
			s.state = scanPI
			s.piBuf = s.piBuf[:0]
			s.termPos = 0
		case c == '/':
			s.state = scanEndTag
			s.tagName = s.tagName[:0]
		case isNameByte(c) && !('0' <= c && c <= '9'):
			s.state = scanTag
			s.phase = tagNamePhase
			s.tagName = append(s.tagName[:0], lowerByte(c))
			s.metaAttrs = nil
			s.pendingRaw = ""
		default:
			s.state = scanText // literal '<'
		}
	case scanDecl:
		s.stepDecl(c)
	case scanComment:
		s.stepComment(c)
	case scanCDATA:
		if s.rawTag == "style" {
			// CDATA inside <style>: content is CSS until ]]>.
			// Buffer via style checker with terminator tracking.
			s.stepStyleCDATA(c)
		} else {
			s.stepTerminator(c, "]]>", scanText)
		}
	case scanPI:
		if len(s.piBuf) < 8192 {
			s.piBuf = append(s.piBuf, c)
		}
		s.stepTerminator(c, "?>", scanText)
		if s.state == scanText {
			s.checkPI()
		}
	case scanEndTag:
		if c == '>' {
			s.state = scanText
		} else if len(s.tagName) < 64 && isNameByte(c) {
			s.tagName = append(s.tagName, lowerByte(c))
		}
	case scanTag:
		s.stepTag(c)
	}
}

// stepComment handles --> plus HTML abrupt closings <!--> and <!---> and
// the --!> variant, which browsers honour but a plain --> scan misses (B2-03).
func (s *activeContentScanner) stepComment(c byte) {
	s.commentPos++
	if s.commentPos == 1 && c == '>' { // <!-->
		s.state = scanText
		s.termPos = 0
		return
	}
	if s.commentPos == 2 && c == '>' && s.termPos == 1 { // <!---> (termPos tracks first '-')
		s.state = scanText
		s.termPos = 0
		return
	}
	// Track --> and --!> with a small state in termPos: 0 none, 1 '-', 2 '--', 3 '--!'
	switch s.termPos {
	case 0:
		if c == '-' {
			s.termPos = 1
		}
	case 1:
		if c == '-' {
			s.termPos = 2
		} else {
			s.termPos = 0
		}
	case 2:
		switch c {
		case '>':
			s.state = scanText
			s.termPos = 0
		case '!':
			s.termPos = 3
		case '-':
			// stay at 2
		default:
			s.termPos = 0
		}
	case 3:
		if c == '>' {
			s.state = scanText
		}
		s.termPos = 0
	}
}

func (s *activeContentScanner) stepTerminator(c byte, term string, next int) {
	if c == term[s.termPos] {
		s.termPos++
		if s.termPos == len(term) {
			s.termPos = 0
			s.state = next
		}
		return
	}
	// Restart: c may itself begin the terminator.
	s.termPos = 0
	if c == term[0] {
		s.termPos = 1
	}
}

func (s *activeContentScanner) stepStyleCDATA(c byte) {
	term := "]]>"
	if c == term[s.termPos] {
		s.termPos++
		if s.termPos == len(term) {
			s.termPos = 0
			s.state = scanRawText
			s.rawMatch = 0
		}
		return
	}
	if s.termPos > 0 {
		s.feedStyleText([]byte(term[:s.termPos]))
		s.termPos = 0
	}
	s.feedStyleText([]byte{c})
}

func (s *activeContentScanner) stepDecl(c byte) {
	// Track the leading keyword so a top-level <!ENTITY ... PUBLIC/SYSTEM ...>
	// is rejected while <!DOCTYPE ... PUBLIC ...> stays allowed.
	if len(s.declHead) < len("entity") {
		s.declHead = append(s.declHead, lowerByte(c))
		if string(s.declHead) == "entity" {
			s.declIsEntity = true
		}
	}
	// Decide comment / CDATA from the prefix after "<!".
	if len(s.declPrefix) < 7 {
		s.declPrefix = append(s.declPrefix, c)
		p := string(s.declPrefix)
		if p == "--" {
			s.state = scanComment
			s.termPos = 0
			s.commentPos = 0
			return
		}
		if p == "[CDATA[" {
			s.state = scanCDATA
			s.termPos = 0
			return
		}
		if !strings.HasPrefix("--", p) && !strings.HasPrefix("[CDATA[", p) {
			// Ordinary declaration (DOCTYPE/ENTITY etc.): fall through to decl body.
			s.declPrefix = append(s.declPrefix, 0) // mark decided
		} else {
			return
		}
	}
	// Internal ENTITY declarations (e.g. nbsp) are legitimate; external
	// entities (SYSTEM/PUBLIC) are XXE and are rejected. Standard EPUB 2
	// XHTML/NCX/SVG DOCTYPEs carry PUBLIC identifiers and must remain allowed,
	// while <!DOCTYPE ... SYSTEM "..."> and any <!ENTITY ... SYSTEM/PUBLIC>
	// remain rejected (B2-03). Keywords are matched as whole words so
	// 'filesystem' or 'publication' do not false-positive.
	const pat = "<!entity"
	low := lowerByte(c)
	if low == pat[s.entityRoll] {
		s.entityRoll++
		if s.entityRoll == len(pat) {
			s.sawEntity = true
			s.entityRoll = 0
		}
	} else if c == '<' {
		s.entityRoll = 1
	} else {
		s.entityRoll = 0
	}
	if s.declQuote == 0 {
		if !isNameByte(c) {
			s.declPrevWasName = false
		}
		prevWasName := s.declPrevWasName
		for i := range s.declKeywords {
			kw := &s.declKeywords[i]
			if low == kw.word[kw.roll] {
				kw.roll++
				if kw.roll == 1 {
					// Record whether this keyword started on a word boundary.
					kw.leftBoundary = !prevWasName
				}
				if kw.roll == len(kw.word) {
					kw.roll = 0
					if kw.word == "public" && !s.sawEntity && !s.declIsEntity {
						// Standard DOCTYPE PUBLIC declaration is allowed.
						continue
					}
					if kw.word == "system" && !kw.leftBoundary {
						// 'filesystem' must not match.
						continue
					}
					s.found = true
				}
			} else if low == kw.word[0] {
				if prevWasName {
					kw.roll = 0
				} else {
					kw.roll = 1
					kw.leftBoundary = true
				}
			} else {
				kw.roll = 0
			}
		}
		s.declPrevWasName = isNameByte(c)
	}
	if s.declQuote != 0 {
		if c == s.declQuote {
			s.declQuote = 0
		}
		return
	}
	switch c {
	case '"', '\'':
		s.declQuote = c
	case '[':
		s.declDepth++
	case ']':
		if s.declDepth > 0 {
			s.declDepth--
		}
	case '>':
		if s.declDepth == 0 {
			s.state = scanText
		}
	}
}

func (s *activeContentScanner) checkPI() {
	// <?xml-stylesheet href="..."?> and friends.
	low := strings.ToLower(string(s.piBuf))
	i := strings.Index(low, "href")
	if i < 0 {
		return
	}
	rest := strings.TrimSpace(low[i+4:])
	rest = strings.TrimSpace(strings.TrimPrefix(rest, "="))
	rest = strings.Trim(rest, `"'`)
	if unsafeURLScheme(strings.TrimSpace(html.UnescapeString(rest))) {
		s.found = true
	}
}

func (s *activeContentScanner) finishTagName() {
	full := string(s.tagName)
	name := localName(full)
	// Namespaced tags such as <dc:title> in OPF/XHTML are ordinary XML
	// elements, not HTML raw-text elements. Keep the full raw name for
	// closing-tag matching when entering raw-text mode so <style> still
	// matches "</style" and <dc:title> is not treated as <title>.
	if bannedActiveTags[name] {
		s.found = true
	}
	switch name {
	case "style", "title", "textarea", "xmp", "noembed", "noframes", "plaintext":
		if strings.ContainsRune(full, ':') {
			// Namespaced non-HTML element: do not enter HTML raw-text mode.
			break
		}
		s.pendingRaw = full
	}
	if name == "meta" && !strings.ContainsRune(full, ':') {
		s.metaAttrs = map[string]string{}
	}
}

func (s *activeContentScanner) endTag() {
	if s.tagPrev == '/' {
		// Self-closing raw-text element (<style/> in XHTML) has no raw
		// content; entering raw-text state would swallow following markup
		// including <script> (B2-03).
		s.pendingRaw = ""
	}
	if s.metaAttrs != nil {
		if strings.EqualFold(strings.TrimSpace(s.metaAttrs["http-equiv"]), "refresh") {
			s.found = true
		}
		s.metaAttrs = nil
	}
	if s.pendingRaw != "" {
		s.rawTag = s.pendingRaw
		s.pendingRaw = ""
		s.rawMatch = 0
		s.rawMatchNeedBoundary = false
		s.styleTail = ""
		s.state = scanRawText
		return
	}
	s.state = scanText
}

func (s *activeContentScanner) startAttr(c byte) {
	s.attrName = append(s.attrName[:0], lowerByte(c))
	s.valNorm = s.valNorm[:0]
	s.styleVal = s.styleVal[:0]
	s.customEnt = false
	s.inEntity = false
	s.entity = s.entity[:0]
	s.phase = tagAttrName
}

func (s *activeContentScanner) evalAttr() {
	name := string(s.attrName)
	if name == "" {
		return
	}
	s.flushEntity()
	val := string(s.valNorm)
	if eventHandlerAttrs[localName(name)] {
		s.found = true
	}
	if urlAttrs[name] || urlAttrs[localName(name)] {
		if s.customEnt || unsafeURLScheme(val) {
			s.found = true
		}
	}
	if localName(name) == "style" && unsafeCSS(normaliseCSS(string(s.styleVal))) {
		s.found = true
	}
	if s.metaAttrs != nil && len(s.metaAttrs) < 8 {
		s.metaAttrs[localName(name)] = val
	}
	s.attrName = s.attrName[:0]
}

func (s *activeContentScanner) stepTag(c byte) {
	defer func() { s.tagPrev = c }()
	switch s.phase {
	case tagNamePhase:
		switch {
		case isNameByte(c):
			if len(s.tagName) < 64 {
				s.tagName = append(s.tagName, lowerByte(c))
			}
		case c == '>':
			s.finishTagName()
			s.endTag()
		default: // whitespace, '/', '=', controls: name is done
			s.finishTagName()
			s.phase = tagBeforeAttr
			s.stepTag(c)
		}
	case tagBeforeAttr:
		switch {
		case isSpaceByte(c) || c == '/':
			// separator (covers <svg/onload=...>)
		case c == '>':
			s.endTag()
		default:
			s.startAttr(c)
		}
	case tagAttrName:
		switch {
		case c == '=':
			s.phase = tagBeforeValue
		case isSpaceByte(c):
			s.phase = tagAfterAttrName
		case c == '/':
			s.evalAttr()
			s.phase = tagBeforeAttr
		case c == '>':
			s.evalAttr()
			s.endTag()
		default:
			if len(s.attrName) < 128 {
				s.attrName = append(s.attrName, lowerByte(c))
			}
		}
	case tagAfterAttrName:
		switch {
		case isSpaceByte(c):
		case c == '=':
			s.phase = tagBeforeValue
		case c == '/':
			s.evalAttr()
			s.phase = tagBeforeAttr
		case c == '>':
			s.evalAttr()
			s.endTag()
		default:
			s.evalAttr()
			s.startAttr(c)
		}
	case tagBeforeValue:
		switch {
		case isSpaceByte(c):
		case c == '"' || c == '\'':
			s.quote = c
			s.phase = tagValueQuoted
		case c == '>':
			s.evalAttr()
			s.endTag()
		default:
			s.phase = tagValueUnquoted
			s.feedValueByte(c)
		}
	case tagValueQuoted:
		if c == s.quote {
			s.evalAttr()
			s.phase = tagBeforeAttr
		} else {
			s.feedValueByte(c)
		}
	case tagValueUnquoted:
		switch {
		case isSpaceByte(c):
			s.evalAttr()
			s.phase = tagBeforeAttr
		case c == '>':
			s.evalAttr()
			s.endTag()
		default:
			s.feedValueByte(c)
		}
	}
}

// feedValueByte entity-decodes and normalises one attribute-value byte.
// Normalised form: lower-case, tab/newline/controls removed (browsers strip
// them from URLs), leading spaces trimmed. Only a prefix is retained, which
// is all a scheme check needs; style values retain more for pattern search.
func (s *activeContentScanner) feedValueByte(c byte) {
	if s.inEntity {
		if c == ';' {
			s.decodeEntity()
			s.inEntity = false
			s.entity = s.entity[:0]
			return
		}
		if len(s.entity) < 32 && (isNameByte(c) || c == '#') {
			s.entity = append(s.entity, c)
			return
		}
		// Not an entity after all: flush literally and reprocess c.
		s.flushEntity()
		s.inEntity = false
	}
	if c == '&' {
		s.inEntity = true
		s.entity = s.entity[:0]
		return
	}
	s.appendValueByte(c)
}

func (s *activeContentScanner) flushEntity() {
	if !s.inEntity {
		return
	}
	s.inEntity = false
	s.appendValueByte('&')
	for _, c := range s.entity {
		s.appendValueByte(c)
	}
	s.entity = s.entity[:0]
}

func (s *activeContentScanner) decodeEntity() {
	ent := string(s.entity)
	if strings.HasPrefix(ent, "#x") || strings.HasPrefix(ent, "#X") {
		if n, err := strconv.ParseInt(ent[2:], 16, 32); err == nil {
			s.appendValueRune(rune(n))
			return
		}
	} else if strings.HasPrefix(ent, "#") {
		if n, err := strconv.ParseInt(ent[1:], 10, 32); err == nil {
			s.appendValueRune(rune(n))
			return
		}
	}
	dec := html.UnescapeString("&" + ent + ";")
	if dec == "&"+ent+";" {
		// Unknown/custom entity: an XML reader with a DTD could expand it
		// to anything, so URL attributes using one are unsafe.
		s.customEnt = true
		s.appendValueByte('&')
		for i := 0; i < len(ent); i++ {
			s.appendValueByte(ent[i])
		}
		s.appendValueByte(';')
		return
	}
	for _, r := range dec {
		s.appendValueRune(r)
	}
}

func (s *activeContentScanner) appendValueRune(r rune) {
	if r < 128 {
		s.appendValueByte(byte(r))
		return
	}
	// Non-ASCII cannot be part of a scheme; keep a placeholder so prefix
	// comparisons fail closed only for actual ASCII schemes.
	s.appendValueByte(0x80)
}

func (s *activeContentScanner) appendValueByte(c byte) {
	if localName(string(s.attrName)) == "style" {
		if len(s.styleVal) < 64<<10 {
			s.styleVal = append(s.styleVal, c)
		} else {
			s.found = true // absurd style attribute; refuse rather than truncate-check
		}
	}
	if c <= ' ' && c != ' ' {
		return // tab/newline/controls stripped from URLs by browsers
	}
	if c == 0x7f {
		return
	}
	if c == ' ' && len(s.valNorm) == 0 {
		return // leading spaces
	}
	if len(s.valNorm) < 512 {
		s.valNorm = append(s.valNorm, lowerByte(c))
	}
}
