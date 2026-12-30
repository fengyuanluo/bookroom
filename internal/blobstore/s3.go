package blobstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

const (
	// DefaultSinglePutThreshold is the maximum known object size sent via single PutObject.
	// Larger or unknown-size streams automatically use S3 Multipart Upload.
	DefaultSinglePutThreshold int64 = 32 << 20 // 32 MiB
	// DefaultMultipartPartSize is the part size used for S3 Multipart Uploads.
	DefaultMultipartPartSize int64 = 16 << 20 // 16 MiB
	minMultipartPartSize     int64 = 5 << 20  // 5 MiB (S3 specification minimum)
	maxMultipartParts              = 10000

	defaultPresignTTL = 30 * time.Minute
	minPresignTTL     = time.Minute
	maxPresignTTL     = 24 * time.Hour

	defaultStallTimeout    = 60 * time.Second
	abortMultipartTimeout  = 15 * time.Second
	deleteObjectsBatchSize = 1000
	deleteFallbackWorkers  = 8
)

// S3Config configures an S3Store backed by official aws-sdk-go-v2/service/s3.
type S3Config struct {
	Endpoint       string        // internal/primary S3 endpoint for API calls
	PublicEndpoint string        // optional public HTTPS endpoint for presigned GET links (defaults to Endpoint)
	Region         string        // default "us-east-1"
	Bucket         string        // required
	AccessKey      string        // required
	SecretKey      string        // required
	PathStyle      bool          // use path-style addressing (recommended true for S3-compatible gateways)
	PresignTTL     time.Duration // default 30m, clamped 1m..24h
	Prefix         string        // optional key prefix (trimmed of leading/trailing '/')

	// Optional overrides primarily useful for tests / custom transport tuning.
	HTTPClient         *http.Client
	SinglePutThreshold int64
	MultipartPartSize  int64
}

// WithCredentials returns a copy of cfg populated with the given static S3 credentials.
func (c S3Config) WithCredentials(accessKey, secretKey string) S3Config {
	c.AccessKey = accessKey
	c.SecretKey = secretKey
	return c
}

// S3Store implements Store against any standard S3-compatible object storage service.
type S3Store struct {
	apiClient          *awss3.Client
	presignClient      *awss3.PresignClient
	bucket             string
	prefix             string
	presignTTL         time.Duration
	singlePutThreshold int64
	partSize           int64
	stallTimeout       time.Duration
}

// NewS3 validates cfg and constructs an S3Store with separate API and presign clients.
func NewS3(cfg S3Config) (*S3Store, error) {
	endpoint := strings.TrimRight(strings.TrimSpace(cfg.Endpoint), "/")
	if err := validateEndpointURL("endpoint", endpoint); err != nil {
		return nil, err
	}
	pubEndpoint := strings.TrimRight(strings.TrimSpace(cfg.PublicEndpoint), "/")
	if pubEndpoint == "" {
		pubEndpoint = endpoint
	} else if err := validateEndpointURL("public_endpoint", pubEndpoint); err != nil {
		return nil, err
	}

	region := strings.TrimSpace(cfg.Region)
	if region == "" {
		region = "us-east-1"
	}
	bucket := strings.TrimSpace(cfg.Bucket)
	if bucket == "" || strings.ContainsAny(bucket, "/\\ \t\r\n") {
		return nil, errors.New("blobstore: s3 bucket is required")
	}
	accessKey := strings.TrimSpace(cfg.AccessKey)
	secretKey := strings.TrimSpace(cfg.SecretKey)
	if accessKey == "" || secretKey == "" {
		return nil, errors.New("blobstore: s3 access_key and secret_key are required")
	}
	prefix := strings.Trim(strings.TrimSpace(cfg.Prefix), "/")
	if prefix != "" {
		var err error
		prefix, err = CleanKey(prefix)
		if err != nil {
			return nil, fmt.Errorf("blobstore: invalid s3 prefix: %w", err)
		}
	}

	presignTTL := clampPresignTTL(cfg.PresignTTL)

	threshold := cfg.SinglePutThreshold
	if threshold <= 0 {
		threshold = DefaultSinglePutThreshold
	}
	partSize := cfg.MultipartPartSize
	if partSize <= 0 {
		partSize = DefaultMultipartPartSize
	}
	if partSize < minMultipartPartSize {
		partSize = minMultipartPartSize
	}

	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{
			Transport: &http.Transport{
				DialContext: (&net.Dialer{
					Timeout:   15 * time.Second,
					KeepAlive: 30 * time.Second,
				}).DialContext,
				TLSHandshakeTimeout:   15 * time.Second,
				ResponseHeaderTimeout: 60 * time.Second,
				ExpectContinueTimeout: 2 * time.Second,
				MaxIdleConns:          128,
				MaxIdleConnsPerHost:   32,
				IdleConnTimeout:       90 * time.Second,
				ForceAttemptHTTP2:     true,
			},
		}
	}

	awsCfg := aws.Config{
		Region:                     region,
		Credentials:                credentials.NewStaticCredentialsProvider(accessKey, secretKey, ""),
		HTTPClient:                 httpClient,
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
		RetryMaxAttempts:           3,
	}

	apiClient := awss3.NewFromConfig(awsCfg, func(o *awss3.Options) {
		o.BaseEndpoint = aws.String(endpoint)
		o.UsePathStyle = cfg.PathStyle
	})

	presignBase := apiClient
	if pubEndpoint != endpoint {
		presignBase = awss3.NewFromConfig(awsCfg, func(o *awss3.Options) {
			o.BaseEndpoint = aws.String(pubEndpoint)
			o.UsePathStyle = cfg.PathStyle
		})
	}
	presignClient := awss3.NewPresignClient(presignBase)

	return &S3Store{
		apiClient:          apiClient,
		presignClient:      presignClient,
		bucket:             bucket,
		prefix:             prefix,
		presignTTL:         presignTTL,
		singlePutThreshold: threshold,
		partSize:           partSize,
		stallTimeout:       defaultStallTimeout,
	}, nil
}

func (s *S3Store) Backend() Backend                { return BackendS3 }
func (s *S3Store) LocalPath(string) (string, bool) { return "", false }

func (s *S3Store) getStallTimeout() time.Duration {
	if s.stallTimeout > 0 {
		return s.stallTimeout
	}
	return defaultStallTimeout
}

func (s *S3Store) fullKey(cleanKey string) string {
	if s.prefix == "" {
		return cleanKey
	}
	return s.prefix + "/" + cleanKey
}

func (s *S3Store) Put(ctx context.Context, key string, r io.Reader, size int64, opts PutOptions) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	clean, err := CleanKey(key)
	if err != nil {
		return err
	}
	fk := s.fullKey(clean)
	if opts.NoClobber {
		exists, err := s.exists(ctx, fk)
		if err != nil {
			return err
		}
		if exists {
			return fmt.Errorf("s3 put %q: %w", key, ErrAlreadyExists)
		}
	}
	if size == 0 {
		return s.putSingle(ctx, fk, bytes.NewReader(nil), 0, opts.ContentType)
	}
	if size > 0 && size <= s.singlePutThreshold {
		if rs, ok := r.(io.ReadSeeker); ok {
			return s.putSingle(ctx, fk, rs, size, opts.ContentType)
		}
		// Non-seekable stream: read lazily up to one partSize; if EOF within the first part,
		// upload via single PutObject without pre-allocating a full 16 MiB buffer.
		return s.putStreaming(ctx, fk, r, size, opts.ContentType)
	}
	if size > s.singlePutThreshold {
		if ra, ok := r.(io.ReaderAt); ok {
			return s.putMultipartReaderAt(ctx, fk, ra, size, opts.ContentType)
		}
	}
	return s.putStreaming(ctx, fk, r, size, opts.ContentType)
}

func (s *S3Store) PutFromFile(ctx context.Context, key, localPath string, opts PutOptions) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	clean, err := CleanKey(key)
	if err != nil {
		return false, err
	}
	fk := s.fullKey(clean)
	if opts.NoClobber {
		exists, err := s.exists(ctx, fk)
		if err != nil {
			return false, err
		}
		if exists {
			return false, nil
		}
	}
	f, err := os.Open(localPath)
	if err != nil {
		return false, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return false, err
	}
	size := st.Size()
	if size <= s.singlePutThreshold {
		if err := s.putSingle(ctx, fk, f, size, opts.ContentType); err != nil {
			return false, err
		}
		return true, nil
	}
	if err := s.putMultipartReaderAt(ctx, fk, f, size, opts.ContentType); err != nil {
		return false, err
	}
	return true, nil
}

func (s *S3Store) exists(ctx context.Context, fk string) (bool, error) {
	_, err := s.apiClient.HeadObject(ctx, &awss3.HeadObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(fk),
	})
	if err == nil {
		return true, nil
	}
	if isS3NotFound(err) {
		return false, nil
	}
	return false, fmt.Errorf("s3 head %q: %w", fk, err)
}

func (s *S3Store) putSingle(ctx context.Context, fk string, body io.ReadSeeker, size int64, contentType string) error {
	reqCtx, cancelReq := context.WithCancelCause(ctx)
	defer cancelReq(nil)

	guarded := newStallReadSeeker(body, s.getStallTimeout(), func() {
		cancelReq(ErrStallTimeout)
	})
	defer guarded.Stop()

	in := &awss3.PutObjectInput{
		Bucket:        aws.String(s.bucket),
		Key:           aws.String(fk),
		Body:          guarded,
		ContentLength: aws.Int64(size),
	}
	if contentType != "" {
		in.ContentType = aws.String(contentType)
	}
	if _, err := s.apiClient.PutObject(reqCtx, in); err != nil {
		if errors.Is(context.Cause(reqCtx), ErrStallTimeout) {
			return fmt.Errorf("s3 put %q: %w", fk, ErrStallTimeout)
		}
		return fmt.Errorf("s3 put %q: %w", fk, err)
	}
	return nil
}

func (s *S3Store) uploadPartGuarded(ctx context.Context, fk, uploadID string, partNum int32, body io.ReadSeeker, size int64) (*string, error) {
	reqCtx, cancelReq := context.WithCancelCause(ctx)
	defer cancelReq(nil)

	guarded := newStallReadSeeker(body, s.getStallTimeout(), func() {
		cancelReq(ErrStallTimeout)
	})
	defer guarded.Stop()

	out, err := s.apiClient.UploadPart(reqCtx, &awss3.UploadPartInput{
		Bucket:        aws.String(s.bucket),
		Key:           aws.String(fk),
		UploadId:      aws.String(uploadID),
		PartNumber:    aws.Int32(partNum),
		Body:          guarded,
		ContentLength: aws.Int64(size),
	})
	if err != nil {
		if errors.Is(context.Cause(reqCtx), ErrStallTimeout) {
			return nil, fmt.Errorf("s3 upload part %d of %q: %w", partNum, fk, ErrStallTimeout)
		}
		return nil, fmt.Errorf("s3 upload part %d of %q: %w", partNum, fk, err)
	}
	return out.ETag, nil
}

// putMultipartReaderAt streams a large random-access source (e.g. *os.File) via S3 Multipart
// Upload using io.NewSectionReader slices with zero large heap buffers.
func (s *S3Store) putMultipartReaderAt(ctx context.Context, fk string, ra io.ReaderAt, size int64, contentType string) error {
	partSize := s.partSize
	if needParts := (size + partSize - 1) / partSize; needParts > maxMultipartParts {
		partSize = (size + maxMultipartParts - 1) / maxMultipartParts
	}

	uploadID, err := s.createMultipart(ctx, fk, contentType)
	if err != nil {
		return err
	}
	completed := false
	defer func() {
		if !completed {
			s.abortMultipart(ctx, fk, uploadID)
		}
	}()

	numParts := int((size + partSize - 1) / partSize)
	parts := make([]types.CompletedPart, 0, numParts)
	partNum := int32(1)
	for off := int64(0); off < size; off += partSize {
		if err := ctx.Err(); err != nil {
			return err
		}
		n := min(partSize, size-off)
		sr := io.NewSectionReader(ra, off, n)
		etag, err := s.uploadPartGuarded(ctx, fk, uploadID, partNum, sr, n)
		if err != nil {
			return err
		}
		parts = append(parts, types.CompletedPart{
			PartNumber: aws.Int32(partNum),
			ETag:       etag,
		})
		partNum++
	}
	if err := s.completeMultipart(ctx, fk, uploadID, parts); err != nil {
		return err
	}
	completed = true
	return nil
}

// putStreaming uploads an arbitrary non-seekable io.Reader using lazy buffering up to partSize.
// Streams <= partSize avoid allocating a full 16 MiB buffer and finish in a single PutObject;
// larger streams use S3 Multipart Upload with one reusable partSize buffer and abort cleanly
// with a detached context on any error or cancellation.
func (s *S3Store) putStreaming(ctx context.Context, fk string, r io.Reader, sizeHint int64, contentType string) error {
	first, eof, err := readChunkLazy(ctx, r, s.partSize, sizeHint)
	if err != nil {
		return err
	}
	if eof {
		return s.putSingle(ctx, fk, bytes.NewReader(first), int64(len(first)), contentType)
	}

	uploadID, err := s.createMultipart(ctx, fk, contentType)
	if err != nil {
		return err
	}
	completed := false
	defer func() {
		if !completed {
			s.abortMultipart(ctx, fk, uploadID)
		}
	}()

	var parts []types.CompletedPart
	partNum := int32(1)
	buf := first
	n := len(first)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if int(partNum) > maxMultipartParts {
			return fmt.Errorf("s3 multipart %q: exceeded maximum %d parts", fk, maxMultipartParts)
		}
		etag, err := s.uploadPartGuarded(ctx, fk, uploadID, partNum, bytes.NewReader(buf[:n]), int64(n))
		if err != nil {
			return err
		}
		parts = append(parts, types.CompletedPart{
			PartNumber: aws.Int32(partNum),
			ETag:       etag,
		})
		if eof {
			break
		}
		partNum++
		if int64(cap(buf)) < s.partSize {
			buf = make([]byte, s.partSize)
		} else {
			buf = buf[:s.partSize]
		}
		n, eof, err = readChunk(ctx, r, buf)
		if err != nil {
			return err
		}
		if n == 0 && eof {
			break
		}
	}
	if err := s.completeMultipart(ctx, fk, uploadID, parts); err != nil {
		return err
	}
	completed = true
	return nil
}

// readChunkLazy reads up to limit bytes without pre-allocating limit upfront, so small
// non-seekable streams only allocate close to their actual byte length.
func readChunkLazy(ctx context.Context, r io.Reader, limit, sizeHint int64) ([]byte, bool, error) {
	initCap := int64(32 << 10)
	if sizeHint > 0 && sizeHint < initCap {
		initCap = sizeHint + 1
	}
	if initCap > limit {
		initCap = limit
	}
	if initCap < 512 {
		initCap = 512
	}
	buf := make([]byte, 0, int(initCap))
	for int64(len(buf)) < limit {
		if err := ctx.Err(); err != nil {
			return buf, false, err
		}
		if len(buf) == cap(buf) {
			nextCap := int64(cap(buf)) * 2
			if nextCap > limit {
				nextCap = limit
			}
			grown := make([]byte, len(buf), int(nextCap))
			copy(grown, buf)
			buf = grown
		}
		room := cap(buf)
		if int64(room) > limit {
			room = int(limit)
		}
		nr, rerr := r.Read(buf[len(buf):room])
		buf = buf[:len(buf)+nr]
		if rerr == io.EOF {
			return buf, true, nil
		}
		if rerr != nil {
			return buf, false, rerr
		}
	}
	return buf, false, nil
}

func readChunk(ctx context.Context, r io.Reader, buf []byte) (n int, eof bool, err error) {
	for n < len(buf) {
		if err := ctx.Err(); err != nil {
			return n, false, err
		}
		nr, rerr := r.Read(buf[n:])
		n += nr
		if rerr == io.EOF {
			return n, true, nil
		}
		if rerr != nil {
			return n, false, rerr
		}
	}
	return n, false, nil
}

func (s *S3Store) createMultipart(ctx context.Context, fk, contentType string) (string, error) {
	in := &awss3.CreateMultipartUploadInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(fk),
	}
	if contentType != "" {
		in.ContentType = aws.String(contentType)
	}
	out, err := s.apiClient.CreateMultipartUpload(ctx, in)
	if err != nil {
		return "", fmt.Errorf("s3 create multipart %q: %w", fk, err)
	}
	uploadID := aws.ToString(out.UploadId)
	if uploadID == "" {
		return "", fmt.Errorf("s3 create multipart %q: empty upload ID", fk)
	}
	return uploadID, nil
}

func (s *S3Store) completeMultipart(ctx context.Context, fk, uploadID string, parts []types.CompletedPart) error {
	_, err := s.apiClient.CompleteMultipartUpload(ctx, &awss3.CompleteMultipartUploadInput{
		Bucket:          aws.String(s.bucket),
		Key:             aws.String(fk),
		UploadId:        aws.String(uploadID),
		MultipartUpload: &types.CompletedMultipartUpload{Parts: parts},
	})
	if err != nil {
		return fmt.Errorf("s3 complete multipart %q: %w", fk, err)
	}
	return nil
}

func (s *S3Store) abortMultipart(ctx context.Context, fk, uploadID string) {
	abortCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), abortMultipartTimeout)
	defer cancel()
	_, _ = s.apiClient.AbortMultipartUpload(abortCtx, &awss3.AbortMultipartUploadInput{
		Bucket:   aws.String(s.bucket),
		Key:      aws.String(fk),
		UploadId: aws.String(uploadID),
	})
}

func (s *S3Store) Open(ctx context.Context, key string) (io.ReadCloser, ObjectInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, ObjectInfo{}, err
	}
	clean, err := CleanKey(key)
	if err != nil {
		return nil, ObjectInfo{}, err
	}
	fk := s.fullKey(clean)

	reqCtx, cancelReq := context.WithCancelCause(ctx)
	timeout := s.getStallTimeout()
	headerTimer := time.AfterFunc(timeout, func() {
		cancelReq(ErrStallTimeout)
	})

	out, err := s.apiClient.GetObject(reqCtx, &awss3.GetObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(fk),
	})
	headerTimer.Stop()
	if err != nil {
		cause := context.Cause(reqCtx)
		cancelReq(nil)
		if errors.Is(cause, ErrStallTimeout) {
			return nil, ObjectInfo{}, fmt.Errorf("s3 get %q: %w", key, ErrStallTimeout)
		}
		if isS3NotFound(err) {
			return nil, ObjectInfo{}, fmt.Errorf("s3 get %q: %w", key, ErrNotExist)
		}
		return nil, ObjectInfo{}, fmt.Errorf("s3 get %q: %w", key, err)
	}
	info := ObjectInfo{
		Size:        aws.ToInt64(out.ContentLength),
		ETag:        aws.ToString(out.ETag),
		ContentType: aws.ToString(out.ContentType),
	}
	if out.LastModified != nil {
		info.ModTime = *out.LastModified
	}
	return newStallReadCloser(out.Body, timeout, cancelReq), info, nil
}

func (s *S3Store) Stat(ctx context.Context, key string) (ObjectInfo, error) {
	if err := ctx.Err(); err != nil {
		return ObjectInfo{}, err
	}
	clean, err := CleanKey(key)
	if err != nil {
		return ObjectInfo{}, err
	}
	fk := s.fullKey(clean)
	out, err := s.apiClient.HeadObject(ctx, &awss3.HeadObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(fk),
	})
	if err != nil {
		if isS3NotFound(err) {
			return ObjectInfo{}, fmt.Errorf("s3 stat %q: %w", key, ErrNotExist)
		}
		return ObjectInfo{}, fmt.Errorf("s3 stat %q: %w", key, err)
	}
	info := ObjectInfo{
		Size:        aws.ToInt64(out.ContentLength),
		ETag:        aws.ToString(out.ETag),
		ContentType: aws.ToString(out.ContentType),
	}
	if out.LastModified != nil {
		info.ModTime = *out.LastModified
	}
	return info, nil
}

func (s *S3Store) Delete(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	clean, err := CleanKey(key)
	if err != nil {
		return err
	}
	fk := s.fullKey(clean)
	_, err = s.apiClient.DeleteObject(ctx, &awss3.DeleteObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(fk),
	})
	if err != nil && !isS3NotFound(err) {
		return fmt.Errorf("s3 delete %q: %w", key, err)
	}
	return nil
}

// DeletePrefix deletes all objects under prefix using paginated ListObjectsV2 + batch DeleteObjects
// (falling back to bounded 8-way concurrent DeleteObject when the gateway rejects the batch request
// with any 4xx or 501 status, or silently returns 200 without deleting objects). Continues past
// individual key failures and returns all aggregated errors via errors.Join.
func (s *S3Store) DeletePrefix(ctx context.Context, prefix string) error {
	clean, err := CleanPrefix(prefix)
	if err != nil {
		return err
	}
	listPrefix := s.fullKey(clean) + "/"
	var allErrs []error
	useSingleFallback := false
	sawBatchDelete := false

	runPass := func(forceSingle bool) {
		var token *string
		for {
			if err := ctx.Err(); err != nil {
				allErrs = append(allErrs, err)
				break
			}
			out, err := s.apiClient.ListObjectsV2(ctx, &awss3.ListObjectsV2Input{
				Bucket:            aws.String(s.bucket),
				Prefix:            aws.String(listPrefix),
				ContinuationToken: token,
			})
			if err != nil {
				if isS3NotFound(err) {
					break
				}
				allErrs = append(allErrs, fmt.Errorf("s3 list %q: %w", prefix, err))
				break
			}

			keys := make([]string, 0, len(out.Contents))
			for _, obj := range out.Contents {
				if k := aws.ToString(obj.Key); k != "" {
					keys = append(keys, k)
				}
			}

			for start := 0; start < len(keys); start += deleteObjectsBatchSize {
				batch := keys[start:min(start+deleteObjectsBatchSize, len(keys))]
				if !forceSingle && !useSingleFallback {
					sawBatchDelete = true
					batchErrs, fallback := s.deleteBatch(ctx, batch)
					if fallback {
						useSingleFallback = true
					} else {
						allErrs = append(allErrs, batchErrs...)
						continue
					}
				}
				allErrs = append(allErrs, s.deleteConcurrentFallback(ctx, batch)...)
			}

			if !aws.ToBool(out.IsTruncated) || out.NextContinuationToken == nil {
				break
			}
			token = out.NextContinuationToken
		}
	}

	runPass(false)

	// Guard against non-standard gateways that ignore ?delete and silently reply 200 OK with an
	// empty body: verify with a single MaxKeys=1 ListObjectsV2, and if anything remains despite 0
	// reported errors, run one bounded per-key DeleteObject fallback pass.
	if len(allErrs) == 0 && sawBatchDelete && !useSingleFallback && ctx.Err() == nil {
		rem, lerr := s.hasObjectsUnderPrefix(ctx, listPrefix)
		if lerr != nil {
			allErrs = append(allErrs, fmt.Errorf("s3 verify delete prefix %q: %w", prefix, lerr))
		} else if rem {
			runPass(true)
			if len(allErrs) == 0 && ctx.Err() == nil {
				if stillRem, verr := s.hasObjectsUnderPrefix(ctx, listPrefix); verr != nil {
					allErrs = append(allErrs, fmt.Errorf("s3 verify fallback delete prefix %q: %w", prefix, verr))
				} else if stillRem {
					allErrs = append(allErrs, fmt.Errorf("s3 delete prefix %q: objects still remain after fallback delete", prefix))
				}
			}
		}
	}
	return errors.Join(allErrs...)
}

func (s *S3Store) hasObjectsUnderPrefix(ctx context.Context, listPrefix string) (bool, error) {
	out, err := s.apiClient.ListObjectsV2(ctx, &awss3.ListObjectsV2Input{
		Bucket:  aws.String(s.bucket),
		Prefix:  aws.String(listPrefix),
		MaxKeys: aws.Int32(1),
	})
	if err != nil {
		if isS3NotFound(err) {
			return false, nil
		}
		return false, err
	}
	return len(out.Contents) > 0, nil
}

func (s *S3Store) deleteBatch(ctx context.Context, keys []string) (errs []error, fallback bool) {
	objs := make([]types.ObjectIdentifier, len(keys))
	for i, k := range keys {
		objs[i] = types.ObjectIdentifier{Key: aws.String(k)}
	}
	out, err := s.apiClient.DeleteObjects(ctx, &awss3.DeleteObjectsInput{
		Bucket: aws.String(s.bucket),
		Delete: &types.Delete{
			Objects: objs,
			Quiet:   aws.Bool(true),
		},
	})
	if err != nil {
		if shouldFallbackFromBatchDelete(err) {
			return nil, true
		}
		return []error{fmt.Errorf("s3 delete batch (%d keys): %w", len(keys), err)}, false
	}
	for _, de := range out.Errors {
		code := aws.ToString(de.Code)
		if code == "NoSuchKey" || code == "NotFound" {
			continue
		}
		errs = append(errs, fmt.Errorf("s3 delete %q: %s: %s", aws.ToString(de.Key), code, aws.ToString(de.Message)))
	}
	return errs, false
}

func (s *S3Store) deleteConcurrentFallback(ctx context.Context, keys []string) []error {
	workers := min(deleteFallbackWorkers, len(keys))
	if workers <= 0 {
		return nil
	}
	ch := make(chan string, len(keys))
	for _, k := range keys {
		ch <- k
	}
	close(ch)

	var mu sync.Mutex
	var errs []error
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for k := range ch {
				if err := ctx.Err(); err != nil {
					mu.Lock()
					errs = append(errs, err)
					mu.Unlock()
					return
				}
				if _, derr := s.apiClient.DeleteObject(ctx, &awss3.DeleteObjectInput{
					Bucket: aws.String(s.bucket),
					Key:    aws.String(k),
				}); derr != nil && !isS3NotFound(derr) {
					mu.Lock()
					errs = append(errs, fmt.Errorf("s3 delete %q: %w", k, derr))
					mu.Unlock()
				}
			}
		}()
	}
	wg.Wait()
	return errs
}

func (s *S3Store) PresignGet(ctx context.Context, key string, opts PresignGetOptions) (string, bool, error) {
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	clean, err := CleanKey(key)
	if err != nil {
		return "", false, err
	}
	fk := s.fullKey(clean)
	ttl := s.presignTTL
	if opts.TTL > 0 {
		ttl = clampPresignTTL(opts.TTL)
	}
	in := &awss3.GetObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(fk),
	}
	if opts.ContentType != "" {
		in.ResponseContentType = aws.String(opts.ContentType)
	}
	if opts.ContentDisposition != "" {
		in.ResponseContentDisposition = aws.String(opts.ContentDisposition)
	}
	if opts.CacheControl != "" {
		in.ResponseCacheControl = aws.String(opts.CacheControl)
	}
	req, err := s.presignClient.PresignGetObject(ctx, in, awss3.WithPresignExpires(ttl))
	if err != nil {
		return "", false, fmt.Errorf("s3 presign get %q: %w", key, err)
	}
	return req.URL, true, nil
}

// ── Per-transfer idle-stall watchdogs ──

type stallReadSeeker struct {
	rs      io.ReadSeeker
	timeout time.Duration
	onStall func()

	mu      sync.Mutex
	timer   *time.Timer
	stopped bool
}

func newStallReadSeeker(rs io.ReadSeeker, timeout time.Duration, onStall func()) *stallReadSeeker {
	s := &stallReadSeeker{
		rs:      rs,
		timeout: timeout,
		onStall: onStall,
	}
	s.timer = time.AfterFunc(timeout, onStall)
	return s
}

func (s *stallReadSeeker) touch() {
	s.mu.Lock()
	if !s.stopped && s.timer != nil {
		s.timer.Reset(s.timeout)
	}
	s.mu.Unlock()
}

func (s *stallReadSeeker) Read(p []byte) (int, error) {
	n, err := s.rs.Read(p)
	if n > 0 {
		s.touch()
	}
	return n, err
}

func (s *stallReadSeeker) Seek(offset int64, whence int) (int64, error) {
	s.touch()
	return s.rs.Seek(offset, whence)
}

func (s *stallReadSeeker) Stop() {
	s.mu.Lock()
	s.stopped = true
	if s.timer != nil {
		s.timer.Stop()
	}
	s.mu.Unlock()
}

type stallReadCloser struct {
	rc      io.ReadCloser
	timeout time.Duration
	cancel  context.CancelCauseFunc
	stalled atomic.Bool

	mu     sync.Mutex
	closed bool
}

func newStallReadCloser(rc io.ReadCloser, timeout time.Duration, cancel context.CancelCauseFunc) *stallReadCloser {
	return &stallReadCloser{
		rc:      rc,
		timeout: timeout,
		cancel:  cancel,
	}
}

func (s *stallReadCloser) Read(p []byte) (int, error) {
	t := time.AfterFunc(s.timeout, func() {
		s.stalled.Store(true)
		s.cancel(ErrStallTimeout)
		_ = s.rc.Close()
	})
	n, err := s.rc.Read(p)
	t.Stop()
	if err != nil && s.stalled.Load() {
		return n, ErrStallTimeout
	}
	return n, err
}

func (s *stallReadCloser) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.mu.Unlock()
	err := s.rc.Close()
	s.cancel(nil)
	return err
}

func validateEndpointURL(name, raw string) error {
	if raw == "" {
		return fmt.Errorf("blobstore: s3 %s is required", name)
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < 0x20 || raw[i] == 0x7f {
			return fmt.Errorf("blobstore: s3 %s contains control characters", name)
		}
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" ||
		u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return fmt.Errorf("blobstore: s3 %s %q must be an http(s) origin without userinfo, path, query or fragment", name, raw)
	}
	return nil
}

func clampPresignTTL(ttl time.Duration) time.Duration {
	if ttl <= 0 {
		return defaultPresignTTL
	}
	if ttl < minPresignTTL {
		return minPresignTTL
	}
	if ttl > maxPresignTTL {
		return maxPresignTTL
	}
	return ttl
}

func isS3NotFound(err error) bool {
	if err == nil {
		return false
	}
	var nsk *types.NoSuchKey
	if errors.As(err, &nsk) {
		return true
	}
	var nf *types.NotFound
	if errors.As(err, &nf) {
		return true
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "NoSuchKey", "NotFound":
			return true
		case "NoSuchBucket":
			return false
		}
	}
	var respErr *smithyhttp.ResponseError
	if errors.As(err, &respErr) && respErr.HTTPStatusCode() == http.StatusNotFound {
		return true
	}
	return false
}

// shouldFallbackFromBatchDelete reports whether a batch DeleteObjects failure should fall back
// to bounded per-key DeleteObject calls (any HTTP 4xx or 501 status; genuine auth errors like
// 401/403 will still fail on per-key DeleteObject and surface via errors.Join).
func shouldFallbackFromBatchDelete(err error) bool {
	if err == nil {
		return false
	}
	var respErr *smithyhttp.ResponseError
	if errors.As(err, &respErr) {
		code := respErr.HTTPStatusCode()
		if (code >= 400 && code < 500) || code == http.StatusNotImplemented {
			return true
		}
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "NotImplemented", "MethodNotAllowed", "InvalidRequest", "MissingContentMD5", "MalformedXML":
			return true
		}
	}
	return false
}
