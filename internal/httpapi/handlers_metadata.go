package httpapi

import (
	"context"
	"time"

	"bookroom/internal/api"
	"bookroom/internal/apperr"
)

func (s *Server) SearchBookMetadata(ctx context.Context, r api.SearchBookMetadataRequestObject) (api.SearchBookMetadataResponseObject, error) {
	releaseOp, opErr := acquireUserOp(currentUser(ctx).ID, currentUser(ctx).IsAdmin, "metadata-search", "", 5*time.Second, 1)
	if opErr != nil {
		return nil, opErr
	}
	defer releaseOp()
	var q api.MetadataQuery
	if r.Body != nil {
		q = *r.Body
	}
	release, err := acquireLongTask(rc(ctx), currentUser(ctx).ID, longTaskWeightSearch)
	if err != nil {
		return nil, err
	}
	defer release()
	res, err := s.Scrape.Search(rc(ctx), r.Hash, apiMetadataQueryToModel(q))
	if err != nil {
		return nil, err
	}
	return api.SearchBookMetadata200JSONResponse(modelCandidateListToAPI(res)), nil
}

func (s *Server) ApplyBookMetadata(ctx context.Context, r api.ApplyBookMetadataRequestObject) (api.ApplyBookMetadataResponseObject, error) {
	release, err := acquireLongTask(rc(ctx), currentUser(ctx).ID, longTaskWeightSearch)
	if err != nil {
		return nil, err
	}
	defer release()
	b, err := s.Scrape.Apply(rc(ctx), currentUser(ctx).ID, r.Hash, apiApplyMetadataRequestToModel(*r.Body))
	if err != nil {
		return nil, err
	}
	return api.ApplyBookMetadata200JSONResponse(modelBookToAPI(b)), nil
}

func (s *Server) RefreshBookMetadata(ctx context.Context, r api.RefreshBookMetadataRequestObject) (api.RefreshBookMetadataResponseObject, error) {
	releaseOp, opErr := acquireUserOp(currentUser(ctx).ID, currentUser(ctx).IsAdmin, "metadata-refresh", r.Hash, time.Minute, 0)
	if opErr != nil {
		return nil, opErr
	}
	defer releaseOp()
	if s.Cfg != nil && !s.Cfg.ScrapeAuto {
		return nil, apperr.Conflict("automatic metadata scraping is disabled")
	}
	job, err := s.Scrape.Enqueue(rc(ctx), r.Hash)
	if err != nil {
		return nil, err
	}
	return api.RefreshBookMetadata202JSONResponse(modelScrapeJobToAPI(job)), nil
}

func (s *Server) ListMetadataProviders(ctx context.Context, _ api.ListMetadataProvidersRequestObject) (api.ListMetadataProvidersResponseObject, error) {
	items := modelMetadataProvidersToAPI(s.Scrape.Providers(rc(ctx)))
	if items == nil {
		items = []api.MetadataProvider{}
	}
	if !currentUser(ctx).IsAdmin {
		for i := range items {
			items[i].AuthEnvVars = nil
			items[i].Configured = nil
		}
	}
	return api.ListMetadataProviders200JSONResponse{Items: items}, nil
}

func (s *Server) ReorderMetadataProviders(ctx context.Context, r api.ReorderMetadataProvidersRequestObject) (api.ReorderMetadataProvidersResponseObject, error) {
	if r.Body == nil {
		return nil, apperr.BadRequest("missing request body")
	}
	raw, err := s.Scrape.ReorderProviders(rc(ctx), r.Body.ProviderIds)
	if err != nil {
		return nil, err
	}
	items := modelMetadataProvidersToAPI(raw)
	if items == nil {
		items = []api.MetadataProvider{}
	}
	return api.ReorderMetadataProviders200JSONResponse{Items: items}, nil
}

func (s *Server) UpdateMetadataProvider(ctx context.Context, r api.UpdateMetadataProviderRequestObject) (api.UpdateMetadataProviderResponseObject, error) {
	if r.Body == nil {
		return nil, apperr.BadRequest("missing request body")
	}
	mp, err := s.Scrape.UpdateProvider(rc(ctx), r.ProviderId, apiUpdateMetadataProviderToModel(*r.Body))
	if err != nil {
		return nil, err
	}
	return api.UpdateMetadataProvider200JSONResponse(modelMetadataProviderToAPI(mp)), nil
}

func (s *Server) ClearMetadataProviderPause(ctx context.Context, r api.ClearMetadataProviderPauseRequestObject) (api.ClearMetadataProviderPauseResponseObject, error) {
	mp, err := s.Scrape.ClearPause(rc(ctx), r.ProviderId)
	if err != nil {
		return nil, err
	}
	return api.ClearMetadataProviderPause200JSONResponse(modelMetadataProviderToAPI(mp)), nil
}

func (s *Server) TestMetadataProvider(ctx context.Context, r api.TestMetadataProviderRequestObject) (api.TestMetadataProviderResponseObject, error) {
	var req api.TestMetadataProviderRequest
	if r.Body != nil {
		req = *r.Body
	}
	res, err := s.Scrape.TestProvider(rc(ctx), r.ProviderId, apiTestMetadataProviderToModel(req))
	if err != nil {
		return nil, err
	}
	return api.TestMetadataProvider200JSONResponse(modelTestMetadataProviderResponseToAPI(res)), nil
}
