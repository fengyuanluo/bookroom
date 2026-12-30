package httpapi

import (
	"context"
	"net/http"
	"net/url"
	"strings"

	"bookroom/internal/api"
	"bookroom/internal/readest"
)

func (s *Server) ReadestPull(ctx context.Context, r api.ReadestPullRequestObject) (api.ReadestPullResponseObject, error) {
	p := readest.PullParams{Since: r.Params.Since, Book: deref(r.Params.Book), MetaHash: deref(r.Params.MetaHash)}
	if r.Params.Type != nil {
		p.Type = string(*r.Params.Type)
	}
	if r.Params.Limit != nil {
		p.Limit = *r.Params.Limit
	}
	res, err := s.Sync.Pull(rc(ctx), currentUser(ctx).ID, p)
	if err != nil {
		return nil, err
	}
	c := ginCtx(ctx)
	c.Header("Cache-Control", "no-store")
	c.Header("Pragma", "no-cache")
	return api.ReadestPull200JSONResponse(modelReadestPullResponseToAPI(res)), nil
}

func (s *Server) ReadestPush(ctx context.Context, r api.ReadestPushRequestObject) (api.ReadestPushResponseObject, error) {
	res, err := s.Sync.Push(rc(ctx), currentUser(ctx), apiReadestPushRequestToModel(*r.Body))
	if err != nil {
		return nil, err
	}
	return api.ReadestPush200JSONResponse(modelReadestPushResponseToAPI(res)), nil
}

func (s *Server) ReadestPullReplicas(ctx context.Context, r api.ReadestPullReplicasRequestObject) (api.ReadestPullReplicasResponseObject, error) {
	rows, err := s.Replicas.Pull(rc(ctx), currentUser(ctx).ID, string(r.Params.Kind), r.Params.Since)
	if err != nil {
		return nil, err
	}
	return api.ReadestPullReplicas200JSONResponse{Rows: modelReplicaRowsToAPI(rows)}, nil
}

func (s *Server) ReadestPostReplicas(ctx context.Context, r api.ReadestPostReplicasRequestObject) (api.ReadestPostReplicasResponseObject, error) {
	uid := currentUser(ctx).ID
	if r.Body.Cursors != nil {
		results, err := s.Replicas.PullBatch(rc(ctx), uid, apiReplicaCursorsToModel(*r.Body.Cursors))
		if err != nil {
			return nil, err
		}
		apiResults := modelReplicaPullResultsToAPI(results)
		return api.ReadestPostReplicas200JSONResponse{Results: &apiResults}, nil
	}
	if r.Body.Rows == nil {
		return nil, readest.Fail(http.StatusBadRequest, "body.rows must be an array")
	}
	rows, err := s.Replicas.Push(rc(ctx), uid, apiReplicaRowsToModel(*r.Body.Rows))
	if err != nil {
		return nil, err
	}
	apiRows := modelReplicaRowsToAPI(rows)
	return api.ReadestPostReplicas200JSONResponse{Rows: &apiRows}, nil
}

func (s *Server) ReadestListReplicaKeys(ctx context.Context, _ api.ReadestListReplicaKeysRequestObject) (api.ReadestListReplicaKeysResponseObject, error) {
	rows, err := s.Replicas.ListKeys(rc(ctx), currentUser(ctx).ID)
	if err != nil {
		return nil, err
	}
	return api.ReadestListReplicaKeys200JSONResponse{Rows: modelReplicaKeysToAPI(rows)}, nil
}

func (s *Server) ReadestCreateReplicaKey(ctx context.Context, r api.ReadestCreateReplicaKeyRequestObject) (api.ReadestCreateReplicaKeyResponseObject, error) {
	row, err := s.Replicas.CreateKey(rc(ctx), currentUser(ctx).ID, r.Body.Alg)
	if err != nil {
		return nil, err
	}
	return api.ReadestCreateReplicaKey201JSONResponse{Row: modelReplicaKeyToAPI(row)}, nil
}

func (s *Server) ReadestForgetReplicaKeys(ctx context.Context, _ api.ReadestForgetReplicaKeysRequestObject) (api.ReadestForgetReplicaKeysResponseObject, error) {
	if err := s.Replicas.ForgetKeys(rc(ctx), currentUser(ctx).ID); err != nil {
		return nil, err
	}
	return api.ReadestForgetReplicaKeys200JSONResponse{Ok: true}, nil
}

func (s *Server) ReadestPullVocabulary(ctx context.Context, r api.ReadestPullVocabularyRequestObject) (api.ReadestPullVocabularyResponseObject, error) {
	rows, err := s.Vocabulary.Pull(rc(ctx), currentUser(ctx).ID, apiReadestPullVocabularyParamsToModel(r.Params))
	if err != nil {
		return nil, err
	}
	return api.ReadestPullVocabulary200JSONResponse{Rows: modelVocabularyRowsToAPI(rows)}, nil
}

func (s *Server) ReadestPushVocabulary(ctx context.Context, r api.ReadestPushVocabularyRequestObject) (api.ReadestPushVocabularyResponseObject, error) {
	res, err := s.Vocabulary.Push(rc(ctx), currentUser(ctx).ID, apiVocabularyPushRequestToModel(*r.Body))
	if err != nil {
		return nil, err
	}
	return api.ReadestPushVocabulary200JSONResponse(modelVocabularyPushResponseToAPI(res)), nil
}

func (s *Server) StorageUploadUrl(ctx context.Context, r api.StorageUploadUrlRequestObject) (api.StorageUploadUrlResponseObject, error) {
	res, err := s.Storage.UploadURL(rc(ctx), currentUser(ctx), apiUploadUrlRequestToModel(*r.Body), s.baseURL(ctx))
	if err != nil {
		return nil, err
	}
	return api.StorageUploadUrl200JSONResponse(modelUploadUrlResponseToAPI(res)), nil
}

// rawFileKey reproduces Readest's tolerance for unencoded '&' and '+' in fileKey (pages/api/storage/download.ts).
func rawFileKey(rawQuery, parsed string) string {
	i := queryParamIndex(rawQuery, "fileKey")
	if i < 0 || !strings.Contains(rawQuery[i:], "&") {
		return parsed
	}
	v := rawQuery[i+len("fileKey="):]
	v = strings.TrimSuffix(strings.NewReplacer("+", "%20", "&", "%26").Replace(v), "=")
	if dec, err := url.PathUnescape(v); err == nil {
		return dec
	}
	return parsed
}

func (s *Server) StorageDownloadUrl(ctx context.Context, r api.StorageDownloadUrlRequestObject) (api.StorageDownloadUrlResponseObject, error) {
	key := rawFileKey(ginCtx(ctx).Request.URL.RawQuery, r.Params.FileKey)
	if key == "" {
		return nil, readest.Fail(http.StatusBadRequest, "Missing or invalid fileKey")
	}
	urls, err := s.Storage.DownloadURLs(rc(ctx), currentUser(ctx), []string{key}, s.baseURL(ctx))
	if err != nil {
		return nil, err
	}
	if urls[key] == nil {
		return nil, readest.Fail(http.StatusNotFound, "File not found")
	}
	return api.StorageDownloadUrl200JSONResponse{DownloadUrl: *urls[key]}, nil
}

func (s *Server) StorageDownloadUrls(ctx context.Context, r api.StorageDownloadUrlsRequestObject) (api.StorageDownloadUrlsResponseObject, error) {
	if len(r.Body.FileKeys) == 0 {
		return nil, readest.Fail(http.StatusBadRequest, "fileKeys array cannot be empty")
	}
	urls, err := s.Storage.DownloadURLs(rc(ctx), currentUser(ctx), r.Body.FileKeys, s.baseURL(ctx))
	if err != nil {
		return nil, err
	}
	return api.StorageDownloadUrls200JSONResponse{DownloadUrls: urls}, nil
}

func (s *Server) StorageList(ctx context.Context, r api.StorageListRequestObject) (api.StorageListResponseObject, error) {
	p := readest.ListParams{BookHash: deref(r.Params.BookHash), Search: deref(r.Params.Search)}
	if r.Params.Page != nil {
		p.Page = *r.Params.Page
	}
	if r.Params.PageSize != nil {
		p.PageSize = *r.Params.PageSize
	}
	if r.Params.SortBy != nil {
		p.SortBy = string(*r.Params.SortBy)
	}
	if r.Params.SortOrder != nil {
		p.SortOrder = string(*r.Params.SortOrder)
	}
	res, err := s.Storage.List(rc(ctx), currentUser(ctx), p)
	if err != nil {
		return nil, err
	}
	return api.StorageList200JSONResponse(modelStorageListResponseToAPI(res)), nil
}

func (s *Server) StorageDelete(ctx context.Context, r api.StorageDeleteRequestObject) (api.StorageDeleteResponseObject, error) {
	key := rawFileKey(ginCtx(ctx).Request.URL.RawQuery, r.Params.FileKey)
	if key == "" {
		return nil, readest.Fail(http.StatusBadRequest, "Missing or invalid fileKey")
	}
	if err := s.Storage.Delete(rc(ctx), currentUser(ctx), key); err != nil {
		return nil, err
	}
	return api.StorageDelete200JSONResponse{Message: "File deleted successfully"}, nil
}

func (s *Server) StoragePutObject(ctx context.Context, r api.StoragePutObjectRequestObject) (api.StoragePutObjectResponseObject, error) {
	if err := s.Storage.Put(rc(ctx), r.Token, r.Body); err != nil {
		return nil, err
	}
	return api.StoragePutObject200Response{}, nil
}

func (s *Server) storageObjectResponse(ctx context.Context, token string) (fileResponse, error) {
	obj, err := s.Storage.ResolveObject(rc(ctx), token)
	if err != nil {
		return fileResponse{}, err
	}
	release, err := s.acquireDownloadSlot(obj.UserID)
	if err != nil {
		return fileResponse{}, err
	}
	cache := "private, no-store"
	etag := ""
	if obj.Immutable {
		cache = "private, max-age=31536000, immutable"
		etag = obj.Hash
	}
	// Shared covers lack a stored size column in SQLite, while books and per-user objects
	// carry exact byte sizes in SQLite (including 0-byte objects).
	isCover := strings.HasPrefix(obj.File.BlobKey, "covers/")
	var statFn func(context.Context) (int64, error)
	if isCover {
		statFn = func(sctx context.Context) (int64, error) {
			return s.Lib.CoverSize(sctx, obj.File.BlobKey)
		}
	}
	return fileResponse{
		req:       ginCtx(ctx).Request,
		file:      obj.File,
		etag:      etag,
		cache:     cache,
		release:   release,
		blobs:     s.Storage.BlobStore(),
		sizeKnown: !isCover,
		statSize:  statFn,
	}, nil
}

func (s *Server) StorageGetObject(ctx context.Context, r api.StorageGetObjectRequestObject) (api.StorageGetObjectResponseObject, error) {
	return s.storageObjectResponse(ctx, r.Token)
}

func (s *Server) HeadStorageObject(ctx context.Context, r api.HeadStorageObjectRequestObject) (api.HeadStorageObjectResponseObject, error) {
	return s.storageObjectResponse(ctx, r.Token)
}
