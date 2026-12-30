package testutil

import (
	"bytes"
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// RecordedS3Request captures an incoming HTTP request to FakeS3 for test assertions.
type RecordedS3Request struct {
	Endpoint  string // "api" or "public"
	Op        string // PutObject, CreateMultipartUpload, UploadPart, CompleteMultipartUpload, AbortMultipartUpload, HeadObject, GetObject, DeleteObject, ListObjectsV2
	Method    string
	Host      string
	Path      string
	Key       string
	Query     url.Values
	Presigned bool
}

type fakeS3Object struct {
	data        []byte
	contentType string
	etag        string
	modTime     time.Time
}

type fakeS3Multipart struct {
	key         string
	contentType string
	parts       map[int][]byte
	etags       map[int]string
}

// FakeS3 is an in-process S3-compatible test server supporting real AWS SigV4
// (header + query presigned), single PutObject, Multipart Upload (Create/UploadPart/Complete/Abort),
// HeadObject, GetObject (Range + response-* overrides), DeleteObject, and ListObjectsV2.
// It exposes two distinct httptest.Servers (APIServer and PublicServer) sharing one bucket so
// tests can verify dual-endpoint S3Endpoint vs S3PublicEndpoint routing and SigV4 host signing.
type FakeS3 struct {
	APIServer    *httptest.Server
	PublicServer *httptest.Server

	Bucket    string
	AccessKey string
	SecretKey string
	Region    string

	mu            sync.Mutex
	objects       map[string]*fakeS3Object
	multiparts    map[string]*fakeS3Multipart
	nextUploadSeq int
	abortedCount  int
	requests      []RecordedS3Request

	// Optional hooks for fault injection / pagination testing.
	MaxListKeys        int
	DisableBatchDelete bool
	FailUploadPart     func(key string, partNumber int) error
	FailCompletePart   func(key string) error
	FailDeleteKey      func(key string) error
}

// NewFakeS3 creates and starts a dual-endpoint FakeS3 registered for automatic cleanup.
func NewFakeS3(t testing.TB, bucket, ak, sk, region string) *FakeS3 {
	t.Helper()
	if bucket == "" {
		bucket = "bookroom-test"
	}
	if ak == "" {
		ak = strings.Repeat("a", 16)
	}
	if sk == "" {
		sk = strings.Repeat("s", 32)
	}
	if region == "" {
		region = "us-east-1"
	}
	f := &FakeS3{
		Bucket:     bucket,
		AccessKey:  ak,
		SecretKey:  sk,
		Region:     region,
		objects:    make(map[string]*fakeS3Object),
		multiparts: make(map[string]*fakeS3Multipart),
	}
	f.APIServer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.serve(w, r, "api")
	}))
	f.PublicServer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.serve(w, r, "public")
	}))
	t.Cleanup(func() {
		f.APIServer.Close()
		f.PublicServer.Close()
	})
	return f
}

func (f *FakeS3) PutRaw(key string, data []byte, contentType string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := append([]byte(nil), data...)
	sum := md5.Sum(cp)
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	f.objects[key] = &fakeS3Object{
		data:        cp,
		contentType: contentType,
		etag:        `"` + hex.EncodeToString(sum[:]) + `"`,
		modTime:     time.Now().UTC().Truncate(time.Second),
	}
}

func (f *FakeS3) GetBytes(key string) ([]byte, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	obj, ok := f.objects[key]
	if !ok {
		return nil, false
	}
	return append([]byte(nil), obj.data...), true
}

func (f *FakeS3) Keys() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, 0, len(f.objects))
	for k := range f.objects {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func (f *FakeS3) ActiveMultipartCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.multiparts)
}

func (f *FakeS3) AbortedMultipartCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.abortedCount
}

func (f *FakeS3) ResetCounters() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = nil
}

func (f *FakeS3) CountRequests(endpoint, op string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, r := range f.requests {
		if (endpoint == "" || r.Endpoint == endpoint) && (op == "" || r.Op == op) {
			n++
		}
	}
	return n
}

func (f *FakeS3) LastRequest(endpoint, op string) (RecordedS3Request, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.requests) - 1; i >= 0; i-- {
		r := f.requests[i]
		if (endpoint == "" || r.Endpoint == endpoint) && (op == "" || r.Op == op) {
			return r, true
		}
	}
	return RecordedS3Request{}, false
}

func (f *FakeS3) record(endpoint, op string, r *http.Request, key string, presigned bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	qCopy := make(url.Values, len(r.URL.Query()))
	for k, v := range r.URL.Query() {
		qCopy[k] = append([]string(nil), v...)
	}
	f.requests = append(f.requests, RecordedS3Request{
		Endpoint:  endpoint,
		Op:        op,
		Method:    r.Method,
		Host:      r.Host,
		Path:      r.URL.Path,
		Key:       key,
		Query:     qCopy,
		Presigned: presigned,
	})
}

func (f *FakeS3) serve(w http.ResponseWriter, r *http.Request, endpoint string) {
	presigned, err := verifyFakeSigV4(r, f.AccessKey, f.SecretKey, f.Region, time.Now().UTC())
	if err != nil {
		writeFakeS3Error(w, http.StatusForbidden, "SignatureDoesNotMatch", err.Error())
		return
	}

	// Path-style addressing: /<bucket> or /<bucket>/<key>
	trimmed := strings.TrimPrefix(r.URL.Path, "/")
	bkt, key, hasSlash := strings.Cut(trimmed, "/")
	if bkt != f.Bucket {
		writeFakeS3Error(w, http.StatusNotFound, "NoSuchBucket", "bucket not found: "+bkt)
		return
	}

	q := r.URL.Query()
	if !hasSlash || key == "" {
		if r.Method == http.MethodPost && q.Has("delete") {
			f.record(endpoint, "DeleteObjects", r, "", presigned)
			f.handleDeleteObjects(w, r)
			return
		}
		if r.Method == http.MethodGet && (q.Get("list-type") == "2" || q.Has("prefix") || q.Get("list-type") == "") {
			f.record(endpoint, "ListObjectsV2", r, "", presigned)
			f.handleListV2(w, r)
			return
		}
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		writeFakeS3Error(w, http.StatusMethodNotAllowed, "MethodNotAllowed", "unsupported bucket op")
		return
	}

	switch r.Method {
	case http.MethodPost:
		if q.Has("uploads") {
			f.record(endpoint, "CreateMultipartUpload", r, key, presigned)
			f.handleCreateMultipart(w, r, key)
			return
		}
		if uploadID := q.Get("uploadId"); uploadID != "" {
			f.record(endpoint, "CompleteMultipartUpload", r, key, presigned)
			f.handleCompleteMultipart(w, r, key, uploadID)
			return
		}
	case http.MethodPut:
		if uploadID := q.Get("uploadId"); uploadID != "" && q.Get("partNumber") != "" {
			f.record(endpoint, "UploadPart", r, key, presigned)
			f.handleUploadPart(w, r, key, uploadID, q.Get("partNumber"))
			return
		}
		f.record(endpoint, "PutObject", r, key, presigned)
		f.handlePutObject(w, r, key)
		return
	case http.MethodHead:
		f.record(endpoint, "HeadObject", r, key, presigned)
		f.handleHeadObject(w, key)
		return
	case http.MethodGet:
		f.record(endpoint, "GetObject", r, key, presigned)
		f.handleGetObject(w, r, key)
		return
	case http.MethodDelete:
		if uploadID := q.Get("uploadId"); uploadID != "" {
			f.record(endpoint, "AbortMultipartUpload", r, key, presigned)
			f.handleAbortMultipart(w, key, uploadID)
			return
		}
		f.record(endpoint, "DeleteObject", r, key, presigned)
		f.handleDeleteObject(w, key)
		return
	}
	writeFakeS3Error(w, http.StatusMethodNotAllowed, "MethodNotAllowed", "unsupported op")
}

func (f *FakeS3) handlePutObject(w http.ResponseWriter, r *http.Request, key string) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeFakeS3Error(w, http.StatusInternalServerError, "InternalError", err.Error())
		return
	}
	sum := md5.Sum(body)
	etag := `"` + hex.EncodeToString(sum[:]) + `"`
	ct := r.Header.Get("Content-Type")
	if ct == "" {
		ct = "application/octet-stream"
	}
	f.mu.Lock()
	f.objects[key] = &fakeS3Object{
		data:        body,
		contentType: ct,
		etag:        etag,
		modTime:     time.Now().UTC().Truncate(time.Second),
	}
	f.mu.Unlock()
	w.Header().Set("ETag", etag)
	w.WriteHeader(http.StatusOK)
}

func (f *FakeS3) handleCreateMultipart(w http.ResponseWriter, r *http.Request, key string) {
	ct := r.Header.Get("Content-Type")
	if ct == "" {
		ct = "application/octet-stream"
	}
	f.mu.Lock()
	f.nextUploadSeq++
	uid := fmt.Sprintf("upload-%06d", f.nextUploadSeq)
	f.multiparts[uid] = &fakeS3Multipart{
		key:         key,
		contentType: ct,
		parts:       make(map[int][]byte),
		etags:       make(map[int]string),
	}
	f.mu.Unlock()

	type initResp struct {
		XMLName  xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ InitiateMultipartUploadResult"`
		Bucket   string   `xml:"Bucket"`
		Key      string   `xml:"Key"`
		UploadId string   `xml:"UploadId"`
	}
	writeXML(w, http.StatusOK, initResp{Bucket: f.Bucket, Key: key, UploadId: uid})
}

func (f *FakeS3) handleUploadPart(w http.ResponseWriter, r *http.Request, key, uploadID, partNumStr string) {
	partNum, err := strconv.Atoi(partNumStr)
	if err != nil || partNum < 1 {
		writeFakeS3Error(w, http.StatusBadRequest, "InvalidArgument", "invalid partNumber")
		return
	}
	if f.FailUploadPart != nil {
		if ferr := f.FailUploadPart(key, partNum); ferr != nil {
			writeFakeS3Error(w, http.StatusInternalServerError, "InternalError", ferr.Error())
			return
		}
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeFakeS3Error(w, http.StatusInternalServerError, "InternalError", err.Error())
		return
	}
	sum := md5.Sum(body)
	etag := `"` + hex.EncodeToString(sum[:]) + `"`

	f.mu.Lock()
	mp, ok := f.multiparts[uploadID]
	if !ok || mp.key != key {
		f.mu.Unlock()
		writeFakeS3Error(w, http.StatusNotFound, "NoSuchUpload", "upload not found")
		return
	}
	mp.parts[partNum] = body
	mp.etags[partNum] = etag
	f.mu.Unlock()

	w.Header().Set("ETag", etag)
	w.WriteHeader(http.StatusOK)
}

func (f *FakeS3) handleCompleteMultipart(w http.ResponseWriter, r *http.Request, key, uploadID string) {
	if f.FailCompletePart != nil {
		if ferr := f.FailCompletePart(key); ferr != nil {
			writeFakeS3Error(w, http.StatusInternalServerError, "InternalError", ferr.Error())
			return
		}
	}
	type reqPart struct {
		PartNumber int    `xml:"PartNumber"`
		ETag       string `xml:"ETag"`
	}
	type completeReq struct {
		Parts []reqPart `xml:"Part"`
	}
	var req completeReq
	if err := xml.NewDecoder(r.Body).Decode(&req); err != nil {
		writeFakeS3Error(w, http.StatusBadRequest, "MalformedXML", err.Error())
		return
	}

	f.mu.Lock()
	mp, ok := f.multiparts[uploadID]
	if !ok || mp.key != key {
		f.mu.Unlock()
		writeFakeS3Error(w, http.StatusNotFound, "NoSuchUpload", "upload not found")
		return
	}
	var buf bytes.Buffer
	for _, p := range req.Parts {
		data, exists := mp.parts[p.PartNumber]
		if !exists {
			f.mu.Unlock()
			writeFakeS3Error(w, http.StatusBadRequest, "InvalidPart", fmt.Sprintf("missing part %d", p.PartNumber))
			return
		}
		if strings.Trim(mp.etags[p.PartNumber], `"`) != strings.Trim(p.ETag, `"`) {
			f.mu.Unlock()
			writeFakeS3Error(w, http.StatusBadRequest, "InvalidPart", fmt.Sprintf("etag mismatch part %d", p.PartNumber))
			return
		}
		buf.Write(data)
	}
	assembled := buf.Bytes()
	sum := md5.Sum(assembled)
	etag := fmt.Sprintf(`"%s-%d"`, hex.EncodeToString(sum[:]), len(req.Parts))
	f.objects[key] = &fakeS3Object{
		data:        assembled,
		contentType: mp.contentType,
		etag:        etag,
		modTime:     time.Now().UTC().Truncate(time.Second),
	}
	delete(f.multiparts, uploadID)
	f.mu.Unlock()

	type completeResp struct {
		XMLName xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ CompleteMultipartUploadResult"`
		Bucket  string   `xml:"Bucket"`
		Key     string   `xml:"Key"`
		ETag    string   `xml:"ETag"`
	}
	writeXML(w, http.StatusOK, completeResp{Bucket: f.Bucket, Key: key, ETag: etag})
}

func (f *FakeS3) handleAbortMultipart(w http.ResponseWriter, key, uploadID string) {
	f.mu.Lock()
	if mp, ok := f.multiparts[uploadID]; ok && mp.key == key {
		delete(f.multiparts, uploadID)
		f.abortedCount++
	}
	f.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (f *FakeS3) handleHeadObject(w http.ResponseWriter, key string) {
	f.mu.Lock()
	obj, ok := f.objects[key]
	f.mu.Unlock()
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", obj.contentType)
	w.Header().Set("Content-Length", strconv.Itoa(len(obj.data)))
	w.Header().Set("ETag", obj.etag)
	w.Header().Set("Last-Modified", obj.modTime.Format(http.TimeFormat))
	w.Header().Set("Accept-Ranges", "bytes")
	w.WriteHeader(http.StatusOK)
}

func (f *FakeS3) handleGetObject(w http.ResponseWriter, r *http.Request, key string) {
	f.mu.Lock()
	obj, ok := f.objects[key]
	var data []byte
	var ct, etag string
	var mod time.Time
	if ok {
		data = append([]byte(nil), obj.data...)
		ct = obj.contentType
		etag = obj.etag
		mod = obj.modTime
	}
	f.mu.Unlock()
	if !ok {
		writeFakeS3Error(w, http.StatusNotFound, "NoSuchKey", "key not found: "+key)
		return
	}
	q := r.URL.Query()
	if ov := q.Get("response-content-type"); ov != "" {
		ct = ov
	}
	if ov := q.Get("response-content-disposition"); ov != "" {
		w.Header().Set("Content-Disposition", ov)
	}
	if ov := q.Get("response-cache-control"); ov != "" {
		w.Header().Set("Cache-Control", ov)
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("ETag", etag)
	http.ServeContent(w, r, key, mod, bytes.NewReader(data))
}

func (f *FakeS3) handleDeleteObject(w http.ResponseWriter, key string) {
	if f.FailDeleteKey != nil {
		if err := f.FailDeleteKey(key); err != nil {
			writeFakeS3Error(w, http.StatusInternalServerError, "InternalError", err.Error())
			return
		}
	}
	f.mu.Lock()
	delete(f.objects, key)
	f.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (f *FakeS3) handleDeleteObjects(w http.ResponseWriter, r *http.Request) {
	if f.DisableBatchDelete {
		writeFakeS3Error(w, http.StatusNotImplemented, "NotImplemented", "batch delete disabled")
		return
	}
	type delObj struct {
		Key string `xml:"Key"`
	}
	type delReq struct {
		Quiet   bool     `xml:"Quiet"`
		Objects []delObj `xml:"Object"`
	}
	var req delReq
	if err := xml.NewDecoder(r.Body).Decode(&req); err != nil {
		writeFakeS3Error(w, http.StatusBadRequest, "MalformedXML", err.Error())
		return
	}
	type deletedItem struct {
		Key string `xml:"Key"`
	}
	type errItem struct {
		Key     string `xml:"Key"`
		Code    string `xml:"Code"`
		Message string `xml:"Message"`
	}
	type delResp struct {
		XMLName xml.Name      `xml:"http://s3.amazonaws.com/doc/2006-03-01/ DeleteResult"`
		Deleted []deletedItem `xml:"Deleted,omitempty"`
		Errors  []errItem     `xml:"Error,omitempty"`
	}
	var resp delResp
	for _, o := range req.Objects {
		if f.FailDeleteKey != nil {
			if err := f.FailDeleteKey(o.Key); err != nil {
				resp.Errors = append(resp.Errors, errItem{Key: o.Key, Code: "InternalError", Message: err.Error()})
				continue
			}
		}
		f.mu.Lock()
		delete(f.objects, o.Key)
		f.mu.Unlock()
		if !req.Quiet {
			resp.Deleted = append(resp.Deleted, deletedItem{Key: o.Key})
		}
	}
	writeXML(w, http.StatusOK, resp)
}

func (f *FakeS3) handleListV2(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	prefix := q.Get("prefix")
	startAfter := q.Get("continuation-token")
	maxKeys := 1000
	if f.MaxListKeys > 0 {
		maxKeys = f.MaxListKeys
	}
	if mk, err := strconv.Atoi(q.Get("max-keys")); err == nil && mk > 0 && mk < maxKeys {
		maxKeys = mk
	}

	f.mu.Lock()
	var matched []string
	for k := range f.objects {
		if strings.HasPrefix(k, prefix) && (startAfter == "" || k > startAfter) {
			matched = append(matched, k)
		}
	}
	sort.Strings(matched)
	truncated := false
	nextToken := ""
	if len(matched) > maxKeys {
		truncated = true
		matched = matched[:maxKeys]
		nextToken = matched[len(matched)-1]
	}
	type listObj struct {
		Key  string `xml:"Key"`
		Size int    `xml:"Size"`
		ETag string `xml:"ETag"`
	}
	contents := make([]listObj, 0, len(matched))
	for _, k := range matched {
		o := f.objects[k]
		contents = append(contents, listObj{Key: k, Size: len(o.data), ETag: o.etag})
	}
	f.mu.Unlock()

	type listResp struct {
		XMLName               xml.Name  `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListBucketResult"`
		Name                  string    `xml:"Name"`
		Prefix                string    `xml:"Prefix"`
		KeyCount              int       `xml:"KeyCount"`
		MaxKeys               int       `xml:"MaxKeys"`
		IsTruncated           bool      `xml:"IsTruncated"`
		NextContinuationToken string    `xml:"NextContinuationToken,omitempty"`
		Contents              []listObj `xml:"Contents"`
	}
	writeXML(w, http.StatusOK, listResp{
		Name:                  f.Bucket,
		Prefix:                prefix,
		KeyCount:              len(contents),
		MaxKeys:               maxKeys,
		IsTruncated:           truncated,
		NextContinuationToken: nextToken,
		Contents:              contents,
	})
}

func writeXML(w http.ResponseWriter, status int, v any) {
	b, _ := xml.Marshal(v)
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(xml.Header))
	_, _ = w.Write(b)
}

func writeFakeS3Error(w http.ResponseWriter, status int, code, msg string) {
	type errXML struct {
		XMLName xml.Name `xml:"Error"`
		Code    string   `xml:"Code"`
		Message string   `xml:"Message"`
	}
	writeXML(w, status, errXML{Code: code, Message: msg})
}

// ── Stdlib AWS SigV4 verification (header + query presigned) ──

func verifyFakeSigV4(r *http.Request, accessKey, secretKey, wantRegion string, now time.Time) (bool, error) {
	q := r.URL.Query()
	if q.Get("X-Amz-Algorithm") != "" {
		return true, verifyFakeQuerySigV4(r, q, accessKey, secretKey, wantRegion, now)
	}
	if auth := r.Header.Get("Authorization"); auth != "" {
		return false, verifyFakeHeaderSigV4(r, auth, accessKey, secretKey, wantRegion)
	}
	return false, fmt.Errorf("missing SigV4 credentials")
}

func verifyFakeHeaderSigV4(r *http.Request, authHdr, accessKey, secretKey, wantRegion string) error {
	if !strings.HasPrefix(authHdr, "AWS4-HMAC-SHA256 ") {
		return fmt.Errorf("malformed Authorization header")
	}
	params := map[string]string{}
	for _, part := range strings.Split(strings.TrimPrefix(authHdr, "AWS4-HMAC-SHA256 "), ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if ok {
			params[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	credParts := strings.Split(params["Credential"], "/")
	if len(credParts) != 5 || credParts[4] != "aws4_request" {
		return fmt.Errorf("invalid Credential scope")
	}
	reqAK, dateStamp, region, service := credParts[0], credParts[1], credParts[2], credParts[3]
	if subtle.ConstantTimeCompare([]byte(reqAK), []byte(accessKey)) != 1 {
		return fmt.Errorf("invalid access key")
	}
	if wantRegion != "" && region != wantRegion {
		return fmt.Errorf("region mismatch: got %q want %q", region, wantRegion)
	}
	amzDate := r.Header.Get("X-Amz-Date")
	if amzDate == "" {
		return fmt.Errorf("missing X-Amz-Date")
	}
	payloadHash := r.Header.Get("X-Amz-Content-Sha256")
	if payloadHash == "" {
		payloadHash = "UNSIGNED-PAYLOAD"
	}
	signedHeaders := strings.Split(params["SignedHeaders"], ";")
	canonReq := fakeCanonicalRequest(r, r.URL.Query(), signedHeaders, payloadHash, false)
	scope := fmt.Sprintf("%s/%s/%s/aws4_request", dateStamp, region, service)
	expected := hex.EncodeToString(fakeHMAC(fakeSigningKey(secretKey, dateStamp, region, service), fakeStringToSign(amzDate, scope, canonReq)))
	if subtle.ConstantTimeCompare([]byte(strings.ToLower(params["Signature"])), []byte(expected)) != 1 {
		return fmt.Errorf("header signature mismatch")
	}
	return nil
}

func verifyFakeQuerySigV4(r *http.Request, q url.Values, accessKey, secretKey, wantRegion string, now time.Time) error {
	if q.Get("X-Amz-Algorithm") != "AWS4-HMAC-SHA256" {
		return fmt.Errorf("unsupported algorithm")
	}
	credParts := strings.Split(q.Get("X-Amz-Credential"), "/")
	if len(credParts) != 5 || credParts[4] != "aws4_request" {
		return fmt.Errorf("invalid query Credential")
	}
	reqAK, dateStamp, region, service := credParts[0], credParts[1], credParts[2], credParts[3]
	if subtle.ConstantTimeCompare([]byte(reqAK), []byte(accessKey)) != 1 {
		return fmt.Errorf("invalid access key")
	}
	if wantRegion != "" && region != wantRegion {
		return fmt.Errorf("region mismatch: got %q want %q", region, wantRegion)
	}
	amzDate := q.Get("X-Amz-Date")
	reqTime, err := time.Parse("20060102T150405Z", amzDate)
	if err != nil {
		return fmt.Errorf("invalid X-Amz-Date")
	}
	expSec, err := strconv.ParseInt(q.Get("X-Amz-Expires"), 10, 64)
	if err != nil || expSec < 1 {
		return fmt.Errorf("invalid X-Amz-Expires")
	}
	if now.After(reqTime.Add(time.Duration(expSec) * time.Second)) {
		return fmt.Errorf("presigned URL expired")
	}
	signedHeaders := strings.Split(q.Get("X-Amz-SignedHeaders"), ";")
	canonReq := fakeCanonicalRequest(r, q, signedHeaders, "UNSIGNED-PAYLOAD", true)
	scope := fmt.Sprintf("%s/%s/%s/aws4_request", dateStamp, region, service)
	expected := hex.EncodeToString(fakeHMAC(fakeSigningKey(secretKey, dateStamp, region, service), fakeStringToSign(amzDate, scope, canonReq)))
	if subtle.ConstantTimeCompare([]byte(strings.ToLower(q.Get("X-Amz-Signature"))), []byte(expected)) != 1 {
		return fmt.Errorf("presigned signature mismatch (method=%s host=%s)", r.Method, r.Host)
	}
	return nil
}

func fakeCanonicalRequest(r *http.Request, q url.Values, signedHeaders []string, payloadHash string, excludeSig bool) string {
	canonURI := fakeAWSEncode(r.URL.Path, false)
	if r.URL.Path == "" {
		canonURI = "/"
	}
	type kv struct{ k, v string }
	var pairs []kv
	for k, vals := range q {
		if excludeSig && k == "X-Amz-Signature" {
			continue
		}
		ek := fakeAWSEncode(k, true)
		for _, v := range vals {
			pairs = append(pairs, kv{k: ek, v: fakeAWSEncode(v, true)})
		}
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].k != pairs[j].k {
			return pairs[i].k < pairs[j].k
		}
		return pairs[i].v < pairs[j].v
	})
	var qs strings.Builder
	for i, p := range pairs {
		if i > 0 {
			qs.WriteByte('&')
		}
		qs.WriteString(p.k)
		qs.WriteByte('=')
		qs.WriteString(p.v)
	}
	normSigned := make([]string, len(signedHeaders))
	var hdrBuf strings.Builder
	for i, h := range signedHeaders {
		lh := strings.ToLower(strings.TrimSpace(h))
		normSigned[i] = lh
		val := ""
		if lh == "host" {
			val = strings.TrimSpace(r.Host)
		} else {
			vals := r.Header.Values(http.CanonicalHeaderKey(lh))
			trimmed := make([]string, len(vals))
			for j, v := range vals {
				trimmed[j] = strings.Join(strings.Fields(strings.TrimSpace(v)), " ")
			}
			val = strings.Join(trimmed, ",")
		}
		hdrBuf.WriteString(lh + ":" + val + "\n")
	}
	return strings.Join([]string{
		r.Method,
		canonURI,
		qs.String(),
		hdrBuf.String(),
		strings.Join(normSigned, ";"),
		payloadHash,
	}, "\n")
}

func fakeStringToSign(amzDate, scope, canonReq string) string {
	sum := sha256.Sum256([]byte(canonReq))
	return "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + hex.EncodeToString(sum[:])
}

func fakeSigningKey(secret, dateStamp, region, service string) []byte {
	kDate := fakeHMAC([]byte("AWS4"+secret), dateStamp)
	kRegion := fakeHMAC(kDate, region)
	kService := fakeHMAC(kRegion, service)
	return fakeHMAC(kService, "aws4_request")
}

func fakeHMAC(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(data))
	return mac.Sum(nil)
}

func fakeAWSEncode(s string, encodeSlash bool) string {
	const hexDigits = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
		} else if c == '/' && !encodeSlash {
			b.WriteByte('/')
		} else {
			b.WriteByte('%')
			b.WriteByte(hexDigits[c>>4])
			b.WriteByte(hexDigits[c&0x0F])
		}
	}
	return b.String()
}
