package script

import (
	"encoding/hex"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/dop251/goja"
)

func (r *Runtime) fetchBytes(runCtx evalContext, vm *goja.Runtime, raw string) ([]byte, string, error) {
	if r.policy.Fetcher == nil {
		return nil, "", runCtx.wrap(ErrScriptFailed, "fetcher is not configured")
	}
	if err := runCtx.nextSubreq(); err != nil {
		return nil, "", err
	}
	req, err := r.buildScriptRequest(runCtx, vm, raw, nil)
	if err != nil {
		return nil, "", err
	}
	req.EncodeBodyAsHex = false
	resp, err := r.fetchReserved(runCtx.ctx, runCtx, req, nil)
	if err != nil {
		return nil, "", err
	}
	fileType, _ := parseCustomURL(raw).Attribute["type"].(string)
	return resp.Body, strings.TrimSpace(fileType), nil
}

func (r *Runtime) archiveBytes(runCtx evalContext, vm *goja.Runtime, raw string) ([]byte, error) {
	if isAbsURL(raw) {
		data, _, err := r.fetchBytes(runCtx, vm, raw)
		return data, err
	}
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) > maxHexArchiveChars || len(trimmed)/2 > maxJSAllocBytes {
		return nil, fmt.Errorf("%w: hex input exceeds %d decoded bytes", ErrScriptFailed, maxJSAllocBytes)
	}
	decodedLen := int64(len(trimmed) / 2)
	if decodedLen > 0 {
		if vm != nil && getVMGuardState(vm) != nil {
			chargeVMAlloc(vm, decodedLen)
		} else if err := runCtx.acquireBytes(decodedLen); err != nil {
			return nil, err
		}
	}
	return hex.DecodeString(trimmed)
}

func newFileObject(vm *goja.Runtime, sandbox *fileSandbox, abs string) *goja.Object {
	obj := vm.NewObject()
	stat := func() os.FileInfo {
		info, err := os.Stat(abs)
		if err != nil {
			return nil
		}
		return info
	}
	_ = obj.Set("exists", func() bool { return stat() != nil })
	_ = obj.Set("isFile", func() bool { info := stat(); return info != nil && !info.IsDir() })
	_ = obj.Set("isDirectory", func() bool { info := stat(); return info != nil && info.IsDir() })
	_ = obj.Set("length", func() int64 {
		if info := stat(); info != nil {
			return info.Size()
		}
		return 0
	})
	_ = obj.Set("getName", func() string { return filepath.Base(abs) })
	_ = obj.Set("getPath", func() string { return sandbox.relative(abs) })
	_ = obj.Set("toString", func() string { return sandbox.relative(abs) })
	return obj
}

func (r *Runtime) fileBindings(runCtx evalContext, vm *goja.Runtime) map[string]any {
	files := newFileSandbox(r.policy.FileRoot, runCtx.sourceID, r.fileQuota)
	must := func(err error) {
		if err != nil {
			throwJS(vm, err)
		}
	}
	zipBytes := func(rawArchive, entryName string) ([]byte, bool) {
		data, err := r.archiveBytes(runCtx, vm, rawArchive)
		must(err)
		content, ok, err := zipEntryContentWithLimit(data, entryName, maxJSAllocBytes)
		if err != nil {
			must(fmt.Errorf("%w: %v", ErrScriptFailed, err))
		}
		if !ok {
			return nil, false
		}
		if len(content) > maxJSAllocBytes {
			must(fmt.Errorf("%w: zip entry exceeds %d bytes", ErrScriptFailed, maxJSAllocBytes))
		}
		chargeVMAlloc(vm, int64(len(content)))
		return content, true
	}
	zipString := func(call goja.FunctionCall) goja.Value {
		content, ok := zipBytes(call.Argument(0).String(), call.Argument(1).String())
		if !ok {
			return vm.ToValue("")
		}
		text, err := decodeDetected(content, optionalString(call, 2))
		must(err)
		if len(text) > maxJSAllocBytes {
			must(fmt.Errorf("%w: decoded zip string exceeds %d bytes", ErrScriptFailed, maxJSAllocBytes))
		}
		if len(text) > len(content) {
			chargeVMAlloc(vm, int64(len(text)-len(content)))
		}
		return vm.ToValue(text)
	}
	unsupportedArchive := func(name string) func(goja.FunctionCall) goja.Value {
		return func(goja.FunctionCall) goja.Value {
			throwJS(vm, fmt.Errorf("%w: java.%s (7z/rar archives are not supported)", ErrScriptUnsupported, name))
			return goja.Undefined()
		}
	}
	bindings := map[string]any{
		"getFile": func(rel string) *goja.Object {
			abs, err := files.resolve(rel)
			must(err)
			return newFileObject(vm, files, abs)
		},
		"readFile": func(rel string) goja.Value {
			data, ok, err := files.readBytes(rel)
			must(err)
			if !ok {
				return goja.Null()
			}
			if len(data) > maxJSAllocBytes {
				must(fmt.Errorf("%w: file exceeds %d bytes", ErrScriptFailed, maxJSAllocBytes))
			}
			chargeVMAlloc(vm, int64(len(data)))
			return vm.ToValue(data)
		},
		"readTxtFile": func(call goja.FunctionCall) goja.Value {
			text, err := files.readText(call.Argument(0).String(), optionalString(call, 1))
			must(err)
			if len(text) > maxJSAllocBytes {
				must(fmt.Errorf("%w: text file exceeds %d bytes", ErrScriptFailed, maxJSAllocBytes))
			}
			chargeVMAlloc(vm, int64(len(text)))
			return vm.ToValue(text)
		},
		"deleteFile": func(rel string) bool {
			ok, err := files.delete(rel)
			must(err)
			return ok
		},
		"downloadFile": func(call goja.FunctionCall) goja.Value {
			if _, err := files.resolve(""); err != nil {
				throwJS(vm, err)
			}
			if len(call.Arguments) > 1 {
				content, target := call.Argument(0).String(), call.Argument(1).String()
				fileType, _ := parseCustomURL(target).Attribute["type"].(string)
				if strings.TrimSpace(fileType) == "" {
					return vm.ToValue("")
				}
				if len(content) > maxHexArchiveChars || len(content)/2 > maxJSAllocBytes {
					throwJS(vm, fmt.Errorf("%w: hex input exceeds %d decoded bytes", ErrScriptFailed, maxJSAllocBytes))
				}
				if decodedLen := int64(len(content) / 2); decodedLen > 0 {
					chargeVMAlloc(vm, decodedLen)
				}
				data, err := hex.DecodeString(content)
				must(err)
				rel, err := files.write(md5Encode16(target)+"."+strings.TrimSpace(fileType), data)
				must(err)
				return vm.ToValue(rel)
			}
			target := call.Argument(0).String()
			data, fileType, err := r.fetchBytes(runCtx, vm, target)
			must(err)
			if fileType == "" {
				fileType = urlSuffix(target)
			}
			rel, err := files.write(md5Encode16(target)+"."+fileType, data)
			must(err)
			return vm.ToValue(rel)
		},
		"unzipFile": func(rel string) string {
			if rel == "" {
				return ""
			}
			out, err := files.unzip(rel)
			must(err)
			return out
		},
		"unArchiveFile": func(rel string) string {
			if rel == "" {
				return ""
			}
			if !strings.EqualFold(path.Ext(rel), ".zip") {
				throwJS(vm, fmt.Errorf("%w: java.unArchiveFile only supports zip archives", ErrScriptUnsupported))
			}
			out, err := files.unzip(rel)
			must(err)
			return out
		},
		"getTxtInFolder": func(rel string) string {
			if rel == "" {
				return ""
			}
			text, err := files.txtInFolder(rel)
			must(err)
			if len(text) > maxJSAllocBytes {
				must(fmt.Errorf("%w: folder text exceeds %d bytes", ErrScriptFailed, maxJSAllocBytes))
			}
			chargeVMAlloc(vm, int64(len(text)))
			return text
		},
		"getZipStringContent": zipString,
		"getZipByteArrayContent": func(call goja.FunctionCall) goja.Value {
			content, ok := zipBytes(call.Argument(0).String(), call.Argument(1).String())
			if !ok {
				return goja.Null()
			}
			return vm.ToValue(content)
		},
	}
	for _, name := range []string{"un7zFile", "unrarFile", "getRarStringContent", "getRarByteArrayContent", "get7zStringContent", "get7zByteArrayContent"} {
		bindings[name] = unsupportedArchive(name)
	}
	return bindings
}
