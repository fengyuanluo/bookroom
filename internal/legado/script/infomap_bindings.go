package script

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/dop251/goja"
)

type infoMapJS struct {
	vm  *goja.Runtime
	ctx context.Context
	im  *InfoMap
}

var reservedInfoMapMethods = map[string]bool{
	"get": true, "put": true, "set": true, "putAll": true,
	"remove": true, "clear": true, "containsKey": true, "containsValue": true,
	"isEmpty": true, "keys": true, "values": true, "entries": true,
	"save": true, "saveNow": true, "size": true,
}

func (d *infoMapJS) Get(key string) goja.Value {
	if reservedInfoMapMethods[key] {
		return nil
	}
	if v, ok := d.im.Lookup(key); ok {
		return d.vm.ToValue(v)
	}
	return nil
}

func (d *infoMapJS) Set(key string, val goja.Value) bool {
	if val == nil || goja.IsUndefined(val) || goja.IsNull(val) {
		d.im.Remove(key)
		return true
	}
	if _, err := d.im.TryPut(key, jsValueToString(val)); err != nil {
		throwRangeError(d.vm, err.Error())
	}
	return true
}

func (d *infoMapJS) Has(key string) bool {
	return d.im.ContainsKey(key)
}

func (d *infoMapJS) Delete(key string) bool {
	d.im.Remove(key)
	return true
}

func (d *infoMapJS) Keys() []string {
	return d.im.Keys()
}

func jsValueToString(val goja.Value) string {
	if val == nil || goja.IsUndefined(val) || goja.IsNull(val) {
		return ""
	}
	exported := val.Export()
	switch v := exported.(type) {
	case string:
		return v
	case bool:
		if v {
			return "true"
		}
		return "false"
	case map[string]any, []any:
		if encoded, err := json.Marshal(v); err == nil {
			return string(encoded)
		}
	}
	return fmt.Sprint(val.String())
}

// NewInfoMapJSObject creates a Goja DynamicObject exposing both Map methods and bracket property access.
func NewInfoMapJSObject(vm *goja.Runtime, ctx context.Context, im *InfoMap) *goja.Object {
	if im == nil {
		im = NewInfoMapStore(nil).Get(ctx, "")
	}
	obj := vm.NewDynamicObject(&infoMapJS{vm: vm, ctx: ctx, im: im})
	proto := vm.NewObject()
	_ = proto.Set("get", func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) == 0 || goja.IsUndefined(call.Arguments[0]) {
			return obj
		}
		key := jsValueToString(call.Arguments[0])
		if v, ok := im.Lookup(key); ok {
			return vm.ToValue(v)
		}
		return goja.Null()
	})
	_ = proto.Set("put", func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) == 0 {
			return goja.Null()
		}
		key := jsValueToString(call.Arguments[0])
		var val goja.Value
		if len(call.Arguments) > 1 {
			val = call.Arguments[1]
		}
		if val == nil || goja.IsUndefined(val) || goja.IsNull(val) {
			if prev, ok := im.Remove(key); ok {
				return vm.ToValue(prev)
			}
			return goja.Null()
		}
		had := im.ContainsKey(key)
		prev, err := im.TryPut(key, jsValueToString(val))
		if err != nil {
			throwRangeError(vm, err.Error())
		}
		if !had {
			return goja.Null()
		}
		return vm.ToValue(prev)
	})
	_ = proto.Set("set", func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) == 0 || goja.IsUndefined(call.Arguments[0]) || goja.IsNull(call.Arguments[0]) {
			return goja.Undefined()
		}
		if len(call.Arguments) >= 2 {
			key := jsValueToString(call.Arguments[0])
			val := call.Arguments[1]
			if val == nil || goja.IsUndefined(val) || goja.IsNull(val) {
				im.Remove(key)
			} else if _, err := im.TryPut(key, jsValueToString(val)); err != nil {
				throwRangeError(vm, err.Error())
			}
			return obj
		}
		if m, ok := jsObjectToStringMap(vm, call.Arguments[0]); ok {
			if err := im.TrySetMap(m); err != nil {
				throwRangeError(vm, err.Error())
			}
			return obj
		}
		return goja.Undefined()
	})
	_ = proto.Set("putAll", func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) > 0 {
			if m, ok := jsObjectToStringMap(vm, call.Arguments[0]); ok {
				if err := im.TryPutAll(m); err != nil {
					throwRangeError(vm, err.Error())
				}
			}
		}
		return goja.Undefined()
	})
	_ = proto.Set("remove", func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) == 0 {
			return goja.Null()
		}
		prev, ok := im.Remove(jsValueToString(call.Arguments[0]))
		if !ok {
			return goja.Null()
		}
		return vm.ToValue(prev)
	})
	_ = proto.Set("clear", func(goja.FunctionCall) goja.Value {
		im.Clear()
		return goja.Undefined()
	})
	_ = proto.Set("containsKey", func(key string) bool {
		return im.ContainsKey(key)
	})
	_ = proto.Set("containsValue", func(val string) bool {
		return im.ContainsValue(val)
	})
	_ = proto.Set("isEmpty", func() bool {
		return im.IsEmpty()
	})
	_ = proto.Set("keys", func() []string {
		return im.Keys()
	})
	_ = proto.Set("values", func() []string {
		return im.Values()
	})
	_ = proto.Set("entries", func() [][]string {
		keys := im.Keys()
		out := make([][]string, 0, len(keys))
		for _, k := range keys {
			out = append(out, []string{k, im.Get(k)})
		}
		return out
	})
	_ = proto.Set("save", func(call goja.FunctionCall) goja.Value {
		timeSec := 0
		need := true
		if len(call.Arguments) >= 1 && !goja.IsUndefined(call.Arguments[0]) && !goja.IsNull(call.Arguments[0]) {
			timeSec = int(call.Arguments[0].ToInteger())
		}
		if len(call.Arguments) >= 2 && !goja.IsUndefined(call.Arguments[1]) && !goja.IsNull(call.Arguments[1]) {
			need = call.Arguments[1].ToBoolean()
		}
		im.Save(timeSec, need)
		return goja.Undefined()
	})
	_ = proto.Set("saveNow", func(goja.FunctionCall) goja.Value {
		if err := im.SaveNow(ctx); err != nil {
			panic(vm.NewGoError(err))
		}
		return goja.Undefined()
	})
	_ = proto.DefineAccessorProperty("size", vm.ToValue(func(goja.FunctionCall) goja.Value {
		return vm.ToValue(im.Size())
	}), nil, goja.FLAG_FALSE, goja.FLAG_TRUE)
	_ = obj.SetPrototype(proto)
	return obj
}

func jsObjectToStringMap(vm *goja.Runtime, v goja.Value) (map[string]string, bool) {
	if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
		return nil, false
	}
	exported := v.Export()
	switch m := exported.(type) {
	case map[string]string:
		out := make(map[string]string, len(m))
		for k, val := range m {
			out[k] = val
		}
		return out, true
	case map[string]any:
		out := make(map[string]string, len(m))
		for k, val := range m {
			if val == nil {
				continue
			}
			out[k] = variableValueString(val)
		}
		return out, true
	}
	obj, ok := v.(*goja.Object)
	if !ok || obj == nil {
		return nil, false
	}
	className := obj.ClassName()
	if className == "String" || className == "Number" || className == "Boolean" || className == "Array" || className == "Function" || className == "RegExp" || className == "Date" {
		return nil, false
	}
	out := make(map[string]string)
	for _, k := range obj.Keys() {
		prop := obj.Get(k)
		if prop == nil || goja.IsUndefined(prop) || goja.IsNull(prop) {
			continue
		}
		out[k] = jsValueToString(prop)
	}
	return out, true
}
