package script

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf16"

	"github.com/dop251/goja"
)

func replaceWithNativeRE2(
	vm *goja.Runtime,
	rxObj *goja.Object,
	re *regexp.Regexp,
	named map[string]int,
	input string,
	replaceStr string,
	tplU16 []uint16,
	tplHasDollar bool,
	global bool,
) goja.Value {
	if len(input) > 1<<20 {
		chargeVMAlloc(vm, int64(len(input)))
	}
	var locs [][]int
	if !global {
		if loc := re.FindStringSubmatchIndex(input); loc != nil {
			locs = [][]int{loc}
		}
	} else {
		_ = rxObj.Set("lastIndex", 0)
		locs = re.FindAllStringSubmatchIndex(input, maxJSRegexMatches+1)
		if len(locs) > maxJSRegexMatches {
			panic(vm.NewGoError(fmt.Errorf("%w: RegExp match count exceeds cap %d", ErrScriptFailed, maxJSRegexMatches)))
		}
	}
	if len(locs) == 0 {
		return vm.ToValue(input)
	}
	if !tplHasDollar {
		total := len(input)
		repLen := len(replaceStr)
		for _, loc := range locs {
			total += repLen - (loc[1] - loc[0])
			if total > maxJSAllocBytes {
				panic(vm.NewGoError(fmt.Errorf("%w: RegExp replace output exceeds size limit", ErrScriptFailed)))
			}
		}
	} else if nativeRE2ExceedsOutputLimit(input, locs, named, tplU16, maxJSAllocBytes) {
		panic(vm.NewGoError(fmt.Errorf("%w: RegExp replace output exceeds size limit", ErrScriptFailed)))
	}
	var txt runeUTF16Text
	if tplHasDollar && (strings.Contains(replaceStr, "$`") || strings.Contains(replaceStr, "$'")) {
		txt = runeUTF16Text{runes: []rune(input), ascii: true}
	}
	var captures []string
	var hasCapture []bool
	var out strings.Builder
	out.Grow(min(len(input), 64<<10))
	nextPos := 0
	for i, loc := range locs {
		if i&255 == 0 {
			checkVMGuard(vm)
		}
		if loc[0] > nextPos {
			if out.Len()+(loc[0]-nextPos) > maxJSAllocBytes {
				panic(vm.NewGoError(fmt.Errorf("%w: RegExp replace output exceeds size limit", ErrScriptFailed)))
			}
			out.WriteString(input[nextPos:loc[0]])
		}
		if !tplHasDollar {
			if out.Len()+len(replaceStr) > maxJSAllocBytes {
				panic(vm.NewGoError(fmt.Errorf("%w: RegExp replace output exceeds size limit", ErrScriptFailed)))
			}
			out.WriteString(replaceStr)
		} else {
			nGroups := len(loc) / 2
			if cap(captures) < nGroups {
				captures = make([]string, nGroups)
				hasCapture = make([]bool, nGroups)
			} else {
				captures = captures[:nGroups]
				hasCapture = hasCapture[:nGroups]
			}
			for g := 0; g < nGroups; g++ {
				if loc[2*g] >= 0 && loc[2*g+1] >= loc[2*g] {
					hasCapture[g] = true
					captures[g] = input[loc[2*g]:loc[2*g+1]]
				} else {
					hasCapture[g] = false
					captures[g] = ""
				}
			}
			md := safeMatchData{
				matched: true, startUTF16: loc[0], endUTF16: loc[1],
				captures: captures, hasCapture: hasCapture, named: named,
			}
			applyJSReplaceTemplate(vm, &out, maxJSAllocBytes, txt, md, tplU16)
		}
		nextPos = loc[1]
	}
	if nextPos < len(input) {
		if out.Len()+(len(input)-nextPos) > maxJSAllocBytes {
			panic(vm.NewGoError(fmt.Errorf("%w: RegExp replace output exceeds size limit", ErrScriptFailed)))
		}
		out.WriteString(input[nextPos:])
	}
	if out.Len() > maxJSAllocBytes {
		panic(vm.NewGoError(fmt.Errorf("%w: RegExp replace output exceeds size limit", ErrScriptFailed)))
	}
	chargeVMAlloc(vm, int64(out.Len()))
	return vm.ToValue(out.String())
}

func nativeRE2ExceedsOutputLimit(input string, locs [][]int, named map[string]int, u16 []uint16, maxOut int) bool {
	var fixedLen, ampCount, beforeCount, afterCount int
	var groupCounts map[int]int
	rl := len(u16)
	for i := 0; i < rl; i++ {
		if u16[i] == '$' && i < rl-1 {
			ch := u16[i+1]
			switch ch {
			case '$':
				fixedLen++
			case '&':
				ampCount++
			case '`':
				beforeCount++
			case '\'':
				afterCount++
			case '<':
				end := -1
				for j := i + 2; j < rl; j++ {
					if u16[j] == '>' {
						end = j
						break
					}
				}
				if end >= 0 && len(named) > 0 {
					name := string(utf16.Decode(u16[i+2 : end]))
					if idx, ok := named[name]; ok {
						if groupCounts == nil {
							groupCounts = make(map[int]int)
						}
						groupCounts[idx]++
						i = end
						continue
					}
				}
				fixedLen += 2
			default:
				if ch >= '0' && ch <= '9' {
					idx := 0
					j := i + 1
					nCaps := len(locs[0]) / 2
					lim := min(j+2, rl)
					for ; j < lim; j++ {
						c := u16[j]
						if c < '0' || c > '9' {
							break
						}
						next := idx*10 + int(c-'0')
						if next >= nCaps {
							break
						}
						idx = next
					}
					if idx > 0 {
						if groupCounts == nil {
							groupCounts = make(map[int]int)
						}
						groupCounts[idx]++
						i = j - 1
						continue
					}
				}
				fixedLen += 2
			}
			i++
		} else {
			fixedLen++
		}
	}
	total := len(input)
	for _, loc := range locs {
		rep := fixedLen + ampCount*(loc[1]-loc[0]) + beforeCount*loc[0] + afterCount*(len(input)-loc[1])
		for g, cnt := range groupCounts {
			if 2*g+1 < len(loc) && loc[2*g] >= 0 && loc[2*g+1] >= loc[2*g] {
				rep += cnt * (loc[2*g+1] - loc[2*g])
			}
		}
		total += rep - (loc[1] - loc[0])
		if total > maxOut {
			return true
		}
	}
	return false
}
