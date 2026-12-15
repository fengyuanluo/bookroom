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
		if proxy, ok := req.Headers["proxy"]; ok {
			delete(req.Headers, "proxy")
			req.Proxy = strings.TrimSpace(proxy)
		}
	}
	if ms := optionalInt64(call, timeoutIndex); ms > 0 {
		req.Timeout = time.Duration(ms) * time.Millisecond
	}
	callCtx, cancel := scriptCallContext(runCtx.ctx, call, timeoutIndex)
	defer cancel()
	resp, err := urlrule.Fetch(callCtx, r.policy.Fetcher, req, vmRequestEvaluator(r, vm))
	if err != nil {
		return nil, err
	}
	if berr := runCtx.chargeHTTPResponse(int64(len(resp.Body))); berr != nil {
		return nil, berr
	}
	return resp, nil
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
	resp, err := urlrule.Fetch(ctx, r.policy.Fetcher, req, vmRequestEvaluator(r, vm))
	if err != nil {
		return nil, err
	}
	if berr := runCtx.chargeHTTPResponse(int64(len(resp.Body))); berr != nil {
		return nil, berr
	}
	return resp, nil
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
	var wg sync.WaitGroup
	for i := range tasks {
		if tasks[i].err != nil {
			results[i].err = tasks[i].err
			continue
		}
		wg.Add(1)
		go func(i int, req domain.FetchRequest) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-runCtx.ctx.Done():
				results[i].err = runCtx.ctx.Err()
				return
			}
			callCtx := runCtx.ctx
			if timeoutMS > 0 {
				var cancel context.CancelFunc
				callCtx, cancel = context.WithTimeout(runCtx.ctx, time.Duration(timeoutMS)*time.Millisecond)
				defer cancel()
			}
			results[i].resp, results[i].err = urlrule.Fetch(callCtx, r.policy.Fetcher, req, nil)
		}(i, tasks[i].req)
	}
	wg.Wait()

	for i := range results {
		if results[i].err == nil && results[i].resp != nil {
			if berr := runCtx.chargeHTTPResponse(int64(len(results[i].resp.Body))); berr != nil {
				throwJS(vm, berr)
			}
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
	_ = obj.DefineDataProperty("__fetchResp", vm.ToValue(resp), goja.FLAG_FALSE, goja.FLAG_FALSE, goja.FLAG_FALSE)
	return obj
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
		if raw := obj.Get("__fetchResp"); raw != nil && !goja.IsUndefined(raw) && !goja.IsNull(raw) {
			if fr, ok := raw.Export().(*domain.FetchResponse); ok {
				return fr, nil
			}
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
