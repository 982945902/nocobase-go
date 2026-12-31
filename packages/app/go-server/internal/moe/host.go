package moe

import (
	"github.com/MoeForge/moejs"
	"github.com/MoeForge/moejs/engine"
	"nocobase.local/server/internal/script"
)

const hostGlobal = "__nocobaseHost"

func (i *instance) installHost(host script.HostCall) error {
	rt := i.rt
	r := rt.Realm()
	valueKey := r.KeyFromGoString("value")
	errorKey := r.KeyFromGoString("error")
	result := func(key engine.PropertyKey, value moejs.Value) (moejs.Value, error) {
		obj := r.NewObjectCap(1)
		if err := obj.SetProp(r, key, value); err != nil {
			return moejs.Undefined(), err
		}
		return engine.ObjectValue(obj), nil
	}
	failure := func(message string) (moejs.Value, error) {
		if len(message) > runtimeMemoryLimit {
			return moejs.Undefined(), &moejs.InterruptedError{Value: moejs.ErrMemoryLimit}
		}
		if err := r.ChargeMemory(len(message)); err != nil {
			return moejs.Undefined(), err
		}
		return result(errorKey, moejs.String(message))
	}
	call := rt.Function(hostGlobal, 2, func(_ *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
		ctx := i.host
		checkCanceled := func() (moejs.Value, error) {
			if err := i.active.Err(); err != nil {
				return moejs.Undefined(), &moejs.InterruptedError{Value: err}
			}
			return failure(ctx.Err().Error())
		}
		if ctx.Err() != nil || i.active.Err() != nil {
			return checkCanceled()
		}
		if len(args) == 3 && args[0].IsString() && args[0].AsString().GoString() == "runtime.binary" && args[1].IsString() {
			exchange, _ := ctx.Value(script.BinaryKey{}).(script.BinaryExchange)
			if exchange == nil {
				return failure("no binary capability")
			}
			var input []byte
			if !args[2].IsNull() {
				if !args[2].IsObject() {
					return failure("expected an ArrayBuffer")
				}
				var ok bool
				input, ok = args[2].AsObject().BufferData()
				if !ok {
					return failure("expected an ArrayBuffer")
				}
			}
			data, err := exchange(args[1].AsString().GoString(), input)
			if ctx.Err() != nil || i.active.Err() != nil {
				return checkCanceled()
			}
			if err != nil {
				return failure("binary transfer failed")
			}
			if data == nil {
				return result(valueKey, engine.Null())
			}
			if err := r.ChargeMemory(len(data)); err != nil {
				return moejs.Undefined(), err
			}
			view, err := r.NewUint8Array(data, nil)
			if err != nil {
				return moejs.Undefined(), err
			}
			return result(valueKey, engine.ObjectValue(view))
		}
		if len(args) != 2 || !args[0].IsString() || !args[1].IsObject() {
			return failure("expected a string method and a JSON object payload")
		}
		payload, err := encodeJSON(rt, args[1])
		if err != nil {
			if runtimeAborted(err) {
				return moejs.Undefined(), err
			}
			return failure("host payload is not a JSON object")
		}
		if len(payload) == 0 || payload[0] != '{' {
			return failure("host payload is not a JSON object")
		}
		method := args[0].AsString().GoString()
		if ctx.Err() != nil || i.active.Err() != nil {
			return checkCanceled()
		}
		response, err := host(ctx, method, payload)
		work := i.wait
		i.wait = nil
		if ctx.Err() != nil || i.active.Err() != nil {
			return checkCanceled()
		}
		if err != nil {
			return failure(err.Error())
		}
		if work != nil {
			promise, resolve, reject := rt.NewPromise()
			unroot := rt.AddLiveRoots(func(add func(moejs.Value)) { add(promise) })
			i.queue = append(i.queue, pendingWait{work, resolve, reject, unroot})
			return result(valueKey, promise)
		}
		if len(response) > runtimeMemoryLimit {
			return moejs.Undefined(), &moejs.InterruptedError{Value: moejs.ErrMemoryLimit}
		}
		value, err := rt.ParseJSON(response)
		if err != nil {
			if runtimeAborted(err) {
				return moejs.Undefined(), err
			}
			return failure("host returned invalid JSON")
		}
		return result(valueKey, value)
	})
	_, err := r.Global.DefineOwnProperty(r, r.KeyFromGoString(hostGlobal), engine.DataDescriptor(call, 0))
	return err
}
