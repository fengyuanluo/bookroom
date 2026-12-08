package httpapi

import (
	"context"
	"io"
	"mime"
	"strings"

	"bookroom/internal/api"
	"bookroom/internal/apperr"
	"bookroom/internal/library"
)

func (s *Server) PutBookCover(ctx context.Context, r api.PutBookCoverRequestObject) (api.PutBookCoverResponseObject, error) {
	if !library.IsHash(r.Hash) {
		return nil, apperr.BadRequest("invalid book hash")
	}
	ok, err := s.Lib.HasBook(rc(ctx), r.Hash)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, apperr.NotFound("book not found")
	}
	rawCT := r.ContentType
	if c := ginCtx(ctx); c != nil {
		if h := c.GetHeader("Content-Type"); h != "" {
			rawCT = h
		}
	}
	if rawCT = strings.TrimSpace(rawCT); rawCT != "" {
		ct, _, err := mime.ParseMediaType(rawCT)
		if err != nil {
			return nil, apperr.Unsupported("unsupported cover Content-Type")
		}
		switch strings.ToLower(strings.TrimSpace(ct)) {
		case "image/jpeg", "image/png", "image/webp", "image/gif", "application/octet-stream":
		default:
			return nil, apperr.Unsupported("unsupported cover Content-Type: " + ct)
		}
	}
	if r.Body == nil {
		return nil, apperr.BadRequest("empty cover image")
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, maxImportCoverBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxImportCoverBytes {
		return nil, apperr.TooLarge("cover exceeds 10 MiB")
	}
	if len(data) == 0 {
		return nil, apperr.BadRequest("empty cover image")
	}
	b, err := s.Lib.SetCover(rc(ctx), currentUser(ctx).ID, r.Hash, data)
	if err != nil {
		return nil, err
	}
	return api.PutBookCover200JSONResponse(modelBookToAPI(b)), nil
}

func (s *Server) DeleteBookCover(ctx context.Context, r api.DeleteBookCoverRequestObject) (api.DeleteBookCoverResponseObject, error) {
	b, err := s.Lib.DeleteCover(rc(ctx), currentUser(ctx).ID, r.Hash)
	if err != nil {
		return nil, err
	}
	return api.DeleteBookCover200JSONResponse(modelBookToAPI(b)), nil
}

func (s *Server) MoveBook(ctx context.Context, r api.MoveBookRequestObject) (api.MoveBookResponseObject, error) {
	var target *string
	if r.Body != nil {
		target = r.Body.TargetWorkId
	}
	b, err := s.Lib.MoveFile(rc(ctx), currentUser(ctx).ID, r.Hash, target)
	if err != nil {
		return nil, err
	}
	return api.MoveBook200JSONResponse(modelBookToAPI(b)), nil
}

func (s *Server) GetWork(ctx context.Context, r api.GetWorkRequestObject) (api.GetWorkResponseObject, error) {
	b, err := s.Lib.GetWork(rc(ctx), currentUser(ctx).ID, r.WorkId)
	if err != nil {
		return nil, err
	}
	return api.GetWork200JSONResponse(modelBookToAPI(b)), nil
}

func (s *Server) DeleteWork(ctx context.Context, r api.DeleteWorkRequestObject) (api.DeleteWorkResponseObject, error) {
	if err := s.Lib.DeleteWork(rc(ctx), r.WorkId); err != nil {
		return nil, err
	}
	return api.DeleteWork204Response{}, nil
}

func (s *Server) SetWorkPrimaryFile(ctx context.Context, r api.SetWorkPrimaryFileRequestObject) (api.SetWorkPrimaryFileResponseObject, error) {
	if r.Body == nil {
		return nil, apperr.BadRequest("missing request body")
	}
	b, err := s.Lib.SetWorkPrimaryFile(rc(ctx), currentUser(ctx).ID, r.WorkId, r.Body.Hash)
	if err != nil {
		return nil, err
	}
	return api.SetWorkPrimaryFile200JSONResponse(modelBookToAPI(b)), nil
}

func (s *Server) ListDuplicateWorks(ctx context.Context, r api.ListDuplicateWorksRequestObject) (api.ListDuplicateWorksResponseObject, error) {
	limit := 50
	if r.Params.Limit != nil {
		limit = *r.Params.Limit
	}
	page, err := s.Lib.ScanDuplicates(rc(ctx), currentUser(ctx).ID, limit, deref(r.Params.Cursor))
	if err != nil {
		return nil, err
	}
	return api.ListDuplicateWorks200JSONResponse(modelDuplicatePageToAPI(page)), nil
}

func (s *Server) MergeWorks(ctx context.Context, r api.MergeWorksRequestObject) (api.MergeWorksResponseObject, error) {
	if r.Body == nil {
		return nil, apperr.BadRequest("missing request body")
	}
	resp, err := s.Lib.MergeWorks(rc(ctx), currentUser(ctx).ID, apiMergeWorksItemsToModel(r.Body.Merges))
	if err != nil {
		return nil, err
	}
	return api.MergeWorks200JSONResponse(modelMergeWorksResponseToAPI(resp)), nil
}
