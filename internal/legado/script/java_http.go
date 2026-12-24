package script

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/dop251/goja"

	"bookroom/internal/legado/domain"
	"bookroom/internal/legado/platform/apperr"
	"bookroom/internal/legado/platform/ssrfnet"
	urlrule "bookroom/internal/legado/rule/url"
)

const maxScriptFetchBodyBytes = 10 << 20

// fetchReserved sizes req.MaxBodyBytes from the eval's remaining HTTP
// budget, pre-charges that amount against the per-eval/per-operation caps
// and shared MemoryBudget before any body bytes are read, then reconciles
// to the actual body size (F-04). Previously bodies were fully resident
// (batch: all 20) before any accounting happened.
func (r *Runtime) fetchReserved(ctx context.Context, runCtx evalContext, req domain.FetchRequest, eval urlrule.Evaluator) (*domain.FetchResponse, error) {
	remaining := runCtx.httpBytesRemaining()
	if remaining <= 0 {
		return nil, fmt.Errorf("%w: %w: per-evaluation HTTP response bytes exceeded", ErrScriptFailed, ErrMemoryBudget)
	}
	limit := int64(maxScriptFetchBodyBytes)
	if req.MaxBodyBytes > 0 && req.MaxBodyBytes < limit {
		limit = req.MaxBodyBytes
	}
	if limit > remaining {
		limit = remaining
	}
	req.MaxBodyBytes = limit
	// Reserve a modest opening amount (at most 1 MiB) rather than the full
	// remaining eval budget; concurrent batch tasks otherwise race on the
	// same remaining snapshot and collectively over-charge the eval cap.
	// Reconcile to the actual body size once the response arrives.
	reserved := min(limit, int64(1<<20))
	if reserved < 0 {
		reserved = 0
	}
	if err := runCtx.reserveHTTPBytes(reserved); err != nil {
		return nil, err
	}
	resp, err := urlrule.Fetch(ctx, r.policy.Fetcher, req, eval)
	if err != nil || resp == nil {
		runCtx.releaseHTTPReservation(reserved)
		if err != nil && limit < maxScriptFetchBodyBytes && strings.Contains(err.Error(), "response body too large") {
			// The body cap came from the memory budget, not the site.
			return nil, fmt.Errorf("%w: %w: response exceeds remaining HTTP budget %d bytes", ErrScriptFailed, ErrMemoryBudget, limit)
		}
		return resp, err
	}
	actual := int64(len(resp.Body))
	if actual > limit {
		// Fetcher ignored MaxBodyBytes (test doubles / data URIs): charge
		// the excess or fail rather than retaining unaccounted bytes.
		if cerr := runCtx.chargeHTTPResponse(actual - reserved); cerr != nil {
			runCtx.releaseHTTPReservation(reserved)
			return nil, cerr
		}
	} else if actual > reserved {
		if cerr := runCtx.chargeHTTPResponse(actual - reserved); cerr != nil {
			runCtx.releaseHTTPReservation(reserved)
			return nil, cerr
		}
	} else if actual < reserved {
		runCtx.releaseHTTPReservation(reserved - actual)
	}
	return resp, nil
}

func (r *Runtime) fetchScriptCall(runCtx evalContext, vm *goja.Runtime, method string, call goja.FunctionCall, disableRedirects bool) (*domain.FetchResponse, error) {
	if r.policy.Fetcher == nil {
		return nil, runCtx.wrap(ErrScriptFailed, "fetcher is not configured")
	}
	if err := runCtx.nextSubreq(); err != nil {
		return nil, err
	}
	req, err := r.buildScriptRequest(runCtx, vm, call.Argument(0).String(), nil)
	if err != nil {
		return nil, err
	}
	req.AllowNonSuccess = true
	req.DisableRedirects = disableRedirects
	present := func(index int) bool {
		return len(call.Arguments) > index && !goja.IsUndefined(call.Argument(index)) && !goja.IsNull(call.Argument(index))
	}
	headerIndex := 1
	timeoutIndex := 2
	if method != "GET" {
		req.Method = method
	}
	if method == "POST" {
		headerIndex = 2
		timeoutIndex = 3
		if present(1) {
			switch body := call.Argument(1).Export().(type) {
			case map[string]any, []any:
				encoded, err := json.Marshal(body)
				if err != nil {
					return nil, runCtx.wrap(ErrScriptFailed, err)
				}
				req.Body = encoded
				if req.Headers["Content-Type"] == "" {
					req.Headers["Content-Type"] = "application/json"
				}
			default:
				req.Body = []byte(call.Argument(1).String())
			}
		}
	}
	if present(headerIndex) {
		merged := map[string]any{}
		mergeAnyHeaders(merged, normalizeScriptOptions(call.Argument(headerIndex).Export()))
		if err := rejectReservedHeaders(merged, runCtx); err != nil {
			return nil, err
		}
		mergeHeaders(req.Headers, merged)
		for k, v := range req.Headers {
			if strings.EqualFold(strings.TrimSpace(k), "proxy") {
				delete(req.Headers, k)
				req.Proxy = strings.TrimSpace(v)
			}
		}
	}
	if ms := optionalInt64(call, timeoutIndex); ms > 0 {
		req.Timeout = time.Duration(ms) * time.Millisecond
	}
	callCtx, cancel := scriptCallContext(runCtx.ctx, call, timeoutIndex)
	defer cancel()
	return r.fetchReserved(callCtx, runCtx, req, vmRequestEvaluator(r, vm))
}

func (r *Runtime) fetchScriptURL(runCtx evalContext, vm *goja.Runtime, raw string, extraHeaders map[string]string, callTimeoutMS int64) (*domain.FetchResponse, error) {
	if r.policy.Fetcher == nil {
		return nil, runCtx.wrap(ErrScriptFailed, "fetcher is not configured")
	}
	if err := runCtx.nextSubreq(); err != nil {
		return nil, err
	}
	req, err := r.buildScriptRequest(runCtx, vm, raw, extraHeaders)
	if err != nil {
		return nil, err
	}
	ctx := runCtx.ctx
	if callTimeoutMS > 0 {
		req.Timeout = time.Duration(callTimeoutMS) * time.Millisecond
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, req.Timeout)
		defer cancel()
	}
	return r.fetchReserved(ctx, runCtx, req, vmRequestEvaluator(r, vm))
}

func (r *Runtime) fetchBatchURLs(runCtx evalContext, vm *goja.Runtime, urls []string, timeoutMS int64, skipRate bool) goja.Value {
	if len(urls) > maxBatchURLs {
		throwJS(vm, fmt.Errorf("%w: batch URL count %d exceeds cap %d", ErrScriptFailed, len(urls), maxBatchURLs))
	}
	responses := make([]goja.Value, len(urls))
	if r.policy.Fetcher == nil {
		for i := range urls {
			responses[i] = r.newScriptHTTPResponse(vm, nil, ErrScriptFailed)
		}
		return vm.ToValue(responses)
	}

	type fetchTask struct {
		req domain.FetchRequest
		err error
	}
	tasks := make([]fetchTask, len(urls))
	for i, rawURL := range urls {
		if err := runCtx.nextSubreq(); err != nil {
			throwJS(vm, err)
		}
		req, err := r.buildScriptRequest(runCtx, vm, rawURL, nil)
		if err == nil {
			req.SkipRateLimit = skipRate
			req.AllowNonSuccess = true
			if timeoutMS > 0 {
				req.Timeout = time.Duration(timeoutMS) * time.Millisecond
			}
		}
		tasks[i] = fetchTask{req: req, err: err}
	}

	type fetchResult struct {
		resp *domain.FetchResponse
		err  error
	}
	results := make([]fetchResult, len(urls))
	sem := make(chan struct{}, maxBatchConcurrency)
	batchCtx, cancelBatch := context.WithCancel(runCtx.ctx)
	defer cancelBatch()
	var wg sync.WaitGroup
	for i := range tasks {
		if tasks[i].err != nil {
			results[i].err = tasks[i].err
			continue
		}
		wg.Add(1)
		go func(i int, req domain.FetchRequest) {
			defer wg.Done()
			defer func() {
				if rec := recover(); rec != nil {
					results[i].err = fmt.Errorf("script batch fetch panic: %v", rec)
				}
			}()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-batchCtx.Done():
				results[i].err = batchCtx.Err()
				return
			}
			callCtx := batchCtx
			if timeoutMS > 0 {
				var cancel context.CancelFunc
				callCtx, cancel = context.WithTimeout(batchCtx, time.Duration(timeoutMS)*time.Millisecond)
				defer cancel()
			}
			// Reserve-before-read per task; a budget failure cancels the
			// rest of the batch instead of letting all bodies land (F-04).
			resp, ferr := r.fetchReserved(callCtx, runCtx, req, nil)
			if ferr != nil && errors.Is(ferr, ErrMemoryBudget) {
				cancelBatch()
			}
			results[i].resp, results[i].err = resp, ferr
		}(i, tasks[i].req)
	}
	wg.Wait()

	for i := range results {
		if results[i].err != nil && errors.Is(results[i].err, ErrMemoryBudget) {
			throwJS(vm, results[i].err)
		}
		responses[i] = r.newScriptHTTPResponse(vm, results[i].resp, results[i].err)
	}
	return vm.ToValue(responses)
}

func (r *Runtime) newScriptHTTPResponse(vm *goja.Runtime, resp *domain.FetchResponse, err error) goja.Value {
	errorText := ""
	if err != nil {
		errorText = err.Error()
	}
	callTimeMS := int64(0)
	if err != nil {
		callTimeMS = classifyCallTimeError(err)
	} else if resp != nil {
		callTimeMS = resp.CallTimeMS
		if callTimeMS <= 0 {
			callTimeMS = 1
		}
	}
	bodyText := ""
	if resp == nil {
		code := 0
		if err != nil {
			code = http.StatusInternalServerError
		}
		resp = &domain.FetchResponse{StatusCode: code, Headers: domain.Headers{}}
		bodyText = errorText
	} else if len(resp.Body) > 0 {
		bodyText = string(resp.Body)
	}
	requestURL := resp.URL
	errBody := ""
	if err != nil {
		errBody = errorText
	} else if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody = bodyText
		if errBody == "" {
			errBody = resp.Error
		}
	}

	obj := vm.NewObject()
	bodyValue := r.callableString(vm, bodyText)
	urlValue := r.callableString(vm, requestURL)
	headersValue := r.callableHeaders(vm, resp.Headers)
	_ = obj.Set("body", bodyValue)
	_ = obj.Set("url", urlValue)
	_ = obj.Set("statusCode", resp.StatusCode)
	_ = obj.Set("headers", headersValue)
	_ = obj.Set("callTime", func() int64 { return callTimeMS })
	_ = obj.Set("errorBody", func() string { return errBody })
	_ = obj.Set("cookies", func() map[string]string {
		cookies := map[string]string{}
		if resp.Headers == nil {
			return cookies
		}
		for _, raw := range resp.Headers.Values("Set-Cookie") {
			if cookie, parseErr := http.ParseSetCookie(raw); parseErr == nil {
				cookies[cookie.Name] = cookie.Value
			}
		}
		return cookies
	})
	_ = obj.Set("code", func() int { return resp.StatusCode })
	_ = obj.Set("message", func() string {
		if errorText != "" {
			return errorText
		}
		return http.StatusText(resp.StatusCode)
	})
	_ = obj.Set("header", func(name string) string {
		if resp.Headers == nil {
			return ""
		}
		return resp.Headers.Get(name)
	})
	_ = obj.Set("isSuccessful", func() bool {
		return err == nil && resp.StatusCode >= 200 && resp.StatusCode < 300
	})
	_ = obj.Set("raw", func() map[string]any {
		return map[string]any{
			"request": func() map[string]any {
				return map[string]any{
					"url": urlValue,
				}
			},
		}
	})
	registerFetchResponse(obj, resp) // host-side only; JS cannot read the Go pointer (F-46)
	trackFetchResponse(vm, obj)
	return obj
}

// fetchResponseRegistry maps a JS response object to its Go response
// without exposing the pointer as a JS property. Bounded, oldest evicted.
var fetchResponseRegistry = struct {
	sync.Mutex
	byObj map[*goja.Object]*domain.FetchResponse
	order []*goja.Object
}{byObj: map[*goja.Object]*domain.FetchResponse{}}

const maxRegisteredFetchResponses = 1024

func registerFetchResponse(obj *goja.Object, resp *domain.FetchResponse) {
	if obj == nil || resp == nil {
		return
	}
	fetchResponseRegistry.Lock()
	defer fetchResponseRegistry.Unlock()
	if _, exists := fetchResponseRegistry.byObj[obj]; !exists {
		fetchResponseRegistry.order = append(fetchResponseRegistry.order, obj)
	}
	fetchResponseRegistry.byObj[obj] = resp
	for len(fetchResponseRegistry.order) > maxRegisteredFetchResponses {
		oldest := fetchResponseRegistry.order[0]
		fetchResponseRegistry.order = fetchResponseRegistry.order[1:]
		delete(fetchResponseRegistry.byObj, oldest)
	}
}

func lookupFetchResponse(obj *goja.Object) *domain.FetchResponse {
	if obj == nil {
		return nil
	}
	fetchResponseRegistry.Lock()
	defer fetchResponseRegistry.Unlock()
	return fetchResponseRegistry.byObj[obj]
}

func unregisterFetchResponse(obj *goja.Object) {
	if obj == nil {
		return
	}
	fetchResponseRegistry.Lock()
	defer fetchResponseRegistry.Unlock()
	if _, ok := fetchResponseRegistry.byObj[obj]; !ok {
		return
	}
	delete(fetchResponseRegistry.byObj, obj)
	for i, o := range fetchResponseRegistry.order {
		if o == obj {
			fetchResponseRegistry.order = append(fetchResponseRegistry.order[:i], fetchResponseRegistry.order[i+1:]...)
			break
		}
	}
}

// HTTPCheckInput wraps a response and optional fetch error for loginCheckJs evaluation.
type HTTPCheckInput struct {
	Resp *domain.FetchResponse
	Err  error
}

// EvalHTTPCheck evaluates loginCheckJs with `result` bound to a Legado StrResponse.
func (ps *PageSession) EvalHTTPCheck(ctx context.Context, code string, resp *domain.FetchResponse, fetchErr error, bindings Bindings) (*domain.FetchResponse, error) {
	if ps == nil {
		return resp, fetchErr
	}
	merged := cloneBindingsWithCheck(bindings, resp, fetchErr)
	out, err := ps.evalRawWithBindings(ctx, code, merged, extractHTTPCheckValue)
	return finalizeHTTPCheckResult(resp, fetchErr, out, err)
}

// EvalHTTPCheck evaluates loginCheckJs in a standalone runtime session.
func (r *Runtime) EvalHTTPCheck(ctx context.Context, code string, resp *domain.FetchResponse, fetchErr error, bindings Bindings) (*domain.FetchResponse, error) {
	if r == nil {
		return resp, fetchErr
	}
	merged := cloneBindingsWithCheck(bindings, resp, fetchErr)
	out, err := r.evalRawWithBindings(ctx, code, merged, true, extractHTTPCheckValue)
	return finalizeHTTPCheckResult(resp, fetchErr, out, err)
}

func cloneBindingsWithCheck(bindings Bindings, resp *domain.FetchResponse, fetchErr error) Bindings {
	merged := Bindings{}
	for k, v := range bindings {
		merged[k] = v
	}
	merged["result"] = HTTPCheckInput{Resp: resp, Err: fetchErr}
	return merged
}

func extractHTTPCheckValue(val goja.Value) (any, error) {
	if val == nil || goja.IsUndefined(val) || goja.IsNull(val) {
		return nil, nil
	}
	if obj, ok := val.(*goja.Object); ok && obj != nil {
		if fr := lookupFetchResponse(obj); fr != nil {
			return fr, nil
		}
	}
	return val.Export(), nil
}

func finalizeHTTPCheckResult(orig *domain.FetchResponse, fetchErr error, out any, evalErr error) (*domain.FetchResponse, error) {
	if evalErr != nil {
		if fetchErr != nil {
			return nil, fetchErr
		}
		return nil, evalErr
	}
	checked, _ := out.(*domain.FetchResponse)
	if fetchErr != nil {
		if checked == nil || checked == orig || checked.StatusCode == http.StatusInternalServerError || checked.StatusCode == 0 {
			return nil, fetchErr
		}
		return checked, nil
	}
	if checked != nil {
		return checked, nil
	}
	if orig != nil {
		return orig, nil
	}
	return nil, nil
}

// classifyCallTimeError maps fetch failures to negative Sigma/MD3 StrResponse.callTime() codes (-1..-7).
func classifyCallTimeError(err error) int64 {
	if err == nil {
		return 0
	}
	if ae, ok := apperr.As(err); ok {
		switch ae.Code {
		case apperr.CodeChallengeRequired, apperr.CodeUnsupportedBrowserCapability:
			return -7
		case apperr.CodeSSRFBlocked:
			return -6
		case apperr.CodeTimeout:
			return -2
		}
	}
	if errors.Is(err, domain.ErrFetchBlocked) || errors.Is(err, ssrfnet.ErrBlocked) || errors.Is(err, ssrfnet.ErrCredentialedDowngrade) {
		return -6
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return -2
	}
	lower := strings.ToLower(err.Error())
	switch {
	case strings.Contains(lower, "timeout") || strings.Contains(lower, "deadline exceeded"):
		return -2
	case strings.Contains(lower, "no such host") || strings.Contains(lower, "lookup"):
		return -3
	case strings.Contains(lower, "tls") || strings.Contains(lower, "x509") || strings.Contains(lower, "certificate"):
		return -4
	case strings.Contains(lower, "connection refused") || strings.Contains(lower, "reset") || strings.Contains(lower, "eof"):
		return -5
	default:
		return -1
	}
}

const (
	callableStringTemplate = `(function(v){
  var f = function(){ return v; };
  Object.defineProperty(f, "toString", { value: function(){ return v; }, writable: true, configurable: true, enumerable: true });
  Object.defineProperty(f, "valueOf", { value: function(){ return v; }, writable: true, configurable: true, enumerable: true });
  Object.getOwnPropertyNames(String.prototype).forEach(function(name){
    if (name === 'constructor' || typeof String.prototype[name] !== 'function') { return; }
    Object.defineProperty(f, name, {
      value: function(){ return String.prototype[name].apply(v, arguments); },
      writable: true,
      configurable: true,
      enumerable: true
    });
  });
  return f;
})`
	callableHeadersTemplate = `(function(h){
  var f = function(){ return f; };
  f.get = function(name){ return (h && h[name] && h[name][0]) || (h && h[String(name).toLowerCase()] && h[String(name).toLowerCase()][0]) || ""; };
  Object.defineProperty(f, "toString", { value: function(){ return "[headers]"; }, writable: true, configurable: true, enumerable: true });
  return f;
})`
)

func (r *Runtime) callableString(vm *goja.Runtime, value string) *goja.Object {
	program, err := r.callSites.compileScript("callable.string", callableStringTemplate)
	if err != nil {
		throwJS(vm, err)
	}
	fnVal, err := vm.RunProgram(program)
	if err != nil {
		throwJS(vm, err)
	}
	callable, ok := goja.AssertFunction(fnVal)
	if !ok {
		throwJS(vm, fmt.Errorf("%w: callableString template did not compile to a function", ErrScriptFailed))
	}
	out, err := callable(goja.Undefined(), vm.ToValue(value))
	if err != nil {
		throwJS(vm, err)
	}
	return out.(*goja.Object)
}

func (r *Runtime) callableHeaders(vm *goja.Runtime, headers domain.Headers) *goja.Object {
	program, err := r.callSites.compileScript("callable.headers", callableHeadersTemplate)
	if err != nil {
		throwJS(vm, err)
	}
	fnVal, err := vm.RunProgram(program)
	if err != nil {
		throwJS(vm, err)
	}
	callable, ok := goja.AssertFunction(fnVal)
	if !ok {
		throwJS(vm, fmt.Errorf("%w: callableHeaders template did not compile to a function", ErrScriptFailed))
	}
	headerMap := map[string][]string{}
	for key, values := range headers {
		headerMap[key] = values
		headerMap[strings.ToLower(key)] = values
	}
	out, err := callable(goja.Undefined(), vm.ToValue(headerMap))
	if err != nil {
		throwJS(vm, err)
	}
	return out.(*goja.Object)
}

func (r *Runtime) buildScriptRequest(runCtx evalContext, vm *goja.Runtime, raw string, extraHeaders map[string]string) (domain.FetchRequest, error) {
	src := runCtx.src
	expanded, err := r.expandScriptTemplates(runCtx, vm, raw)
	if err != nil {
		return domain.FetchRequest{}, err
	}
	if feat, ok := domain.DetectBrowserFeatureInText(expanded); ok {
		return domain.FetchRequest{}, domain.NewUnsupportedBrowserError(feat)
	}
	baseURL := r.policy.BaseURL
	if baseURL == "" && src != nil {
		baseURL = stripSourceSuffix(src.BookSourceURL)
	}
	req := domain.FetchRequest{Method: http.MethodGet, Headers: map[string]string{}}
	if src != nil {
		req.UseCookieJar = src.EnabledCookieJar
		req.SourceKey = stripSourceSuffix(src.BookSourceURL)
		req.ConcurrentRate = src.ConcurrentRate
		headers, err := r.runtimeHeaderMap(runCtx, vm)
		if err != nil {
			return domain.FetchRequest{}, runCtx.wrap(ErrScriptFailed, err)
		}
		for key, value := range headers {
			req.Headers[key] = value
		}
	}
	for key, value := range extraHeaders {
		req.Headers[key] = value
	}
	req, err = urlrule.BuildRequest(runCtx.ctx, expanded, baseURL, req, vmRequestEvaluator(r, vm))
	if err != nil {
		if ae := domain.ClassifyAppError(err); ae.Code == apperr.CodeUnsupportedBrowserCapability {
			return domain.FetchRequest{}, ae
		}
		return domain.FetchRequest{}, runCtx.wrap(ErrScriptFailed, err)
	}
	return req, nil
}

func (r *Runtime) runtimeHeaderMap(runCtx evalContext, vm *goja.Runtime) (map[string]string, error) {
	src := runCtx.src
	header := strings.TrimSpace(src.Header)
	headers := map[string]string{}
	switch {
	case header == "":
	case strings.HasPrefix(strings.ToLower(header), "@js:"):
		value, err := r.runScriptCached(vm, "source.header.atjs", strings.TrimSpace(header[4:]))
		if err != nil {
			return nil, err
		}
		for k, v := range parseHeaderJSONString(fmt.Sprint(value.Export())) {
			headers[k] = v
		}
	case strings.HasPrefix(strings.ToLower(header), "<js>") && strings.HasSuffix(strings.ToLower(header), "</js>"):
		value, err := r.runScriptCached(vm, "source.header.tagjs", strings.TrimSpace(header[4:len(header)-5]))
		if err != nil {
			return nil, err
		}
		for k, v := range parseHeaderJSONString(fmt.Sprint(value.Export())) {
			headers[k] = v
		}
	default:
		for k, v := range parseHeaderJSONString(src.Header) {
			headers[k] = v
		}
	}
	loginHeader, _, err := r.variables.GetVariable(runCtx.ctx, src.BookSourceURL, domain.VariableNameLoginHeader)
	if err != nil {
		return nil, err
	}
	for k, v := range parseHeaderJSONString(loginHeader) {
		headers[k] = v
	}
	for k := range headers {
		if strings.EqualFold(strings.TrimSpace(k), "proxy") {
			delete(headers, k)
		}
	}
	return headers, nil
}

func (r *Runtime) expandScriptTemplates(runCtx evalContext, vm *goja.Runtime, raw string) (string, error) {
	if !strings.Contains(raw, "{{") || !strings.Contains(raw, "}}") {
		return raw, nil
	}
	var b strings.Builder
	rest := raw
	for {
		start := strings.Index(rest, "{{")
		if start < 0 {
			b.WriteString(rest)
			return b.String(), nil
		}
		b.WriteString(rest[:start])
		rest = rest[start+2:]
		end := strings.Index(rest, "}}")
		if end < 0 {
			b.WriteString("{{")
			b.WriteString(rest)
			return b.String(), nil
		}
		expr := strings.TrimSpace(rest[:end])
		value, err := r.runScriptCached(vm, "url.template", expr)
		if err != nil {
			return "", runCtx.wrapRunError(err)
		}
		b.WriteString(fmt.Sprint(value.Export()))
		rest = rest[end+2:]
	}
}
