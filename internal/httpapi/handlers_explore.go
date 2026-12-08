package httpapi

import (
	"context"
	"math"
	"strings"
	"time"

	"github.com/fengyuanluo/bookroom-sdk/provider"

	"bookroom/internal/api"
	"bookroom/internal/apperr"
	"bookroom/internal/library"
)

func (s *Server) ListSources(_ context.Context, _ api.ListSourcesRequestObject) (api.ListSourcesResponseObject, error) {
	fmts := library.SupportedFormats()
	formats := make([]string, len(fmts))
	for i, f := range fmts {
		formats[i] = string(f)
	}
	group := library.LibrarySourceGroup
	groups := []string{library.LibrarySourceGroup}
	return api.ListSources200JSONResponse{
		Items: []api.SubSource{
			{
				Id:              library.LibrarySourceID,
				Name:            library.LibrarySourceName,
				Group:           &group,
				Kind:            api.SubSourceKindLibrary,
				Enabled:         true,
				SupportsSearch:  true,
				SupportsExplore: true,
				Formats:         &formats,
			},
		},
		Groups: &groups,
		Total:  1,
	}, nil
}

func (s *Server) ListRecommendedSearchSources(_ context.Context, _ api.ListRecommendedSearchSourcesRequestObject) (api.ListRecommendedSearchSourcesResponseObject, error) {
	var configured []api.RecommendedSearchSource
	if s.Cfg != nil && len(s.Cfg.RecommendedSearchSources) > 0 {
		hasSecret := s.Cfg.DelegatedSearchSecret != "" && s.Cfg.DelegatedSearchSecret != s.Cfg.JWTSecret
		configured = make([]api.RecommendedSearchSource, 0, len(s.Cfg.RecommendedSearchSources))
		for _, src := range s.Cfg.RecommendedSearchSources {
			enabled := true
			if src.EnabledByDefault != nil {
				enabled = *src.EnabledByDefault
			}
			mode := api.RecommendedSearchSourceAuthMode(src.AuthMode)
			if !mode.Valid() {
				mode = api.Public
			}
			delegated := hasSecret && (mode == api.Delegated || src.DelegatedTokenAvailable)
			configured = append(configured, api.RecommendedSearchSource{
				Id:                      src.ID,
				Name:                    src.Name,
				Url:                     src.URL,
				AuthMode:                mode,
				DelegatedTokenAvailable: delegated,
				EnabledByDefault:        enabled,
			})
		}
	} else {
		configured = []api.RecommendedSearchSource{}
	}
	return api.ListRecommendedSearchSources200JSONResponse{Items: configured}, nil
}

func (s *Server) CreateDelegatedSearchToken(ctx context.Context, r api.CreateDelegatedSearchTokenRequestObject) (api.CreateDelegatedSearchTokenResponseObject, error) {
	if s.Cfg == nil {
		return nil, apperr.NotFound("recommended search source not found")
	}
	var found bool
	var allowDelegated bool
	for _, src := range s.Cfg.RecommendedSearchSources {
		if src.ID == r.SourceId {
			found = true
			allowDelegated = src.AuthMode == string(api.Delegated) || src.DelegatedTokenAvailable
			break
		}
	}
	if !found {
		return nil, apperr.NotFound("recommended search source not found")
	}
	if !allowDelegated || s.Cfg.DelegatedSearchSecret == "" || s.Cfg.DelegatedSearchSecret == s.Cfg.JWTSecret {
		return nil, apperr.Conflict("delegated search tokens are not available for this source")
	}
	ttl := s.Cfg.DelegatedSearchTTL
	if ttl <= 0 {
		ttl = 15 * time.Minute
	}
	tok, claims, err := provider.MintDelegatedSearchToken([]byte(s.Cfg.DelegatedSearchSecret), currentUser(ctx).ID, ttl)
	if err != nil {
		return nil, err
	}
	return api.CreateDelegatedSearchToken200JSONResponse{
		AccessToken: tok,
		TokenType:   "Bearer",
		ExpiresAt:   time.Unix(claims.ExpiresAt, 0).UTC(),
	}, nil
}

func (s *Server) GetExploreCatalog(ctx context.Context, _ api.GetExploreCatalogRequestObject) (api.GetExploreCatalogResponseObject, error) {
	cat, err := s.Lib.ExploreCatalog(rc(ctx), currentUser(ctx).ID)
	if err != nil {
		return nil, err
	}
	return api.GetExploreCatalog200JSONResponse(modelExploreCatalogToAPI(cat)), nil
}

func (s *Server) GetExploreKinds(ctx context.Context, r api.GetExploreKindsRequestObject) (api.GetExploreKindsResponseObject, error) {
	if r.SourceId != library.LibrarySourceID {
		return nil, apperr.NotFound("unknown explore source")
	}
	refresh := r.Params.Refresh != nil && *r.Params.Refresh
	if c := ginCtx(ctx); c != nil {
		if refresh {
			c.Header("Cache-Control", "no-store")
		} else {
			c.Header("Cache-Control", "no-cache")
		}
	}
	kinds, err := s.Lib.ExploreKinds(rc(ctx), currentUser(ctx).ID)
	if err != nil {
		return nil, err
	}
	return api.GetExploreKinds200JSONResponse{
		SourceId:   library.LibrarySourceID,
		SourceName: library.LibrarySourceName,
		Kinds:      modelExploreKindsToAPI(kinds),
	}, nil
}

func (s *Server) RunExploreAction(ctx context.Context, r api.RunExploreActionRequestObject) (api.RunExploreActionResponseObject, error) {
	if r.SourceId != library.LibrarySourceID {
		return nil, apperr.NotFound("unknown explore source")
	}
	if r.Body != nil && r.Body.Values != nil {
		if len(*r.Body.Values) > 16 {
			return nil, apperr.BadRequest("too many action values")
		}
		for k, v := range *r.Body.Values {
			if len(k) == 0 || len(k) > 64 || len(v) > 256 {
				return nil, apperr.BadRequest("invalid action value entry")
			}
		}
	}
	kinds, err := s.Lib.ExploreKinds(rc(ctx), currentUser(ctx).ID)
	if err != nil {
		return nil, err
	}
	// Primary library has no configurable action form fields; clear unsupported Values instead of echoing arbitrary input.
	apiKinds := modelExploreKindsToAPI(kinds)
	resp := api.ExploreActionResponse{
		SourceId:  library.LibrarySourceID,
		Kinds:     &apiKinds,
		Refreshed: true,
	}
	return api.RunExploreAction200JSONResponse(resp), nil
}

func (s *Server) ListExploreBooks(ctx context.Context, r api.ListExploreBooksRequestObject) (api.ListExploreBooksResponseObject, error) {
	p := r.Params
	if p.SourceId != nil && *p.SourceId != "" && *p.SourceId != library.LibrarySourceID {
		return nil, apperr.NotFound("unknown explore source")
	}
	lq := library.ListQuery{
		Q:         deref(p.Q),
		Precision: p.Precision,
		Desc:      p.Order == nil || *p.Order != "asc",
		Cursor:    deref(p.Cursor),
	}
	if err := library.DecodeExploreKindID(deref(p.KindId), &lq, p.Recursive != nil); err != nil {
		return nil, err
	}
	if p.Shelf != nil {
		if lq.Shelf == nil {
			lq.Shelf = p.Shelf
			lq.Recursive = p.Recursive != nil && *p.Recursive
		} else {
			normKind := library.NormalizeShelf(*lq.Shelf)
			normParam := library.NormalizeShelf(*p.Shelf)
			if normKind == normParam {
				if p.Recursive != nil {
					lq.Recursive = *p.Recursive
				}
			} else {
				recParam := p.Recursive != nil && *p.Recursive
				merged, mergedRec, ok := intersectShelf(normKind, lq.Recursive, normParam, recParam)
				if !ok {
					lq.Impossible = true
				} else {
					lq.Shelf = &merged
					lq.Recursive = mergedRec
				}
			}
		}
	}
	if p.Recursive != nil && p.Shelf == nil {
		lq.Recursive = *p.Recursive
	}
	if tag := deref(p.Tag); tag != "" {
		lq.Tags = append(lq.Tags, tag)
	}
	if p.Format != nil {
		if lq.Format != "" && lq.Format != string(*p.Format) {
			lq.Impossible = true
		} else {
			lq.Format = string(*p.Format)
		}
	}
	if p.Status != nil {
		if lq.Status != "" && lq.Status != string(*p.Status) {
			lq.Impossible = true
		} else {
			lq.Status = string(*p.Status)
		}
	}
	if p.WorkType != nil {
		if lq.WorkType != "" && lq.WorkType != string(*p.WorkType) {
			lq.Impossible = true
		} else {
			lq.WorkType = string(*p.WorkType)
		}
	}
	if p.Sort != nil {
		lq.Sort = string(*p.Sort)
	}
	if p.Limit != nil {
		lq.Limit = *p.Limit
	}
	lim := lq.Limit
	if lim <= 0 || lim > 500 {
		lim = 50
	}
	if p.Page != nil {
		if *p.Page < 1 || *p.Page > 1_000_000 || (*p.Page-1) > math.MaxInt/lim {
			return nil, apperr.BadRequest("page is out of range")
		}
		if lq.Cursor == "" && *p.Page > 1 {
			lq.Cursor = library.EncodeCursor((*p.Page - 1) * lim)
		}
	}
	page, err := s.Lib.List(rc(ctx), currentUser(ctx).ID, lq)
	if err != nil {
		return nil, err
	}
	return api.ListExploreBooks200JSONResponse(modelBookPageToAPI(page)), nil
}

func intersectShelf(a string, recA bool, b string, recB bool) (string, bool, bool) {
	if a == "" || b == "" {
		return "", false, a == b
	}
	if a == b {
		return a, recA && recB, true
	}
	if recA && strings.HasPrefix(b, a+"/") {
		return b, recB, true
	}
	if recB && strings.HasPrefix(a, b+"/") {
		return a, recA, true
	}
	return "", false, false
}
