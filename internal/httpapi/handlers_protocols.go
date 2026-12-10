package httpapi

import (
	"context"
	"net/http"
	"net/url"
	"strings"

	"bookroom/internal/api"
	"bookroom/internal/apperr"
	"bookroom/internal/kosync"
	"bookroom/internal/opds"
)

// queryParamIndex finds "key=" at the start of rawQuery or immediately after '&'.
func queryParamIndex(rawQuery, key string) int {
	prefix := key + "="
	if strings.HasPrefix(rawQuery, prefix) {
		return 0
	}
	if i := strings.Index(rawQuery, "&"+prefix); i >= 0 {
		return i + 1
	}
	return -1
}

// ── KOSync ──

func (s *Server) KosyncHealthcheck(context.Context, api.KosyncHealthcheckRequestObject) (api.KosyncHealthcheckResponseObject, error) {
	return api.KosyncHealthcheck200JSONResponse{State: "OK"}, nil
}

func (s *Server) KosyncCreateUser(context.Context, api.KosyncCreateUserRequestObject) (api.KosyncCreateUserResponseObject, error) {
	return nil, kosync.Fail(http.StatusPaymentRequired, kosync.CodeRegistrationOff,
		"User registration is disabled. Create a device key in BookRoom and use it as the password.")
}

func (s *Server) KosyncAuth(context.Context, api.KosyncAuthRequestObject) (api.KosyncAuthResponseObject, error) {
	return api.KosyncAuth200JSONResponse{Authorized: "OK"}, nil
}

func (s *Server) KosyncPutProgress(ctx context.Context, r api.KosyncPutProgressRequestObject) (api.KosyncPutProgressResponseObject, error) {
	res, err := s.Kosync.Put(rc(ctx), currentUser(ctx).ID, apiKosyncProgressInToModel(*r.Body))
	if err != nil {
		return nil, err
	}
	return api.KosyncPutProgress200JSONResponse(modelKosyncPutResultToAPI(res)), nil
}

func (s *Server) KosyncGetProgress(ctx context.Context, r api.KosyncGetProgressRequestObject) (api.KosyncGetProgressResponseObject, error) {
	res, err := s.Kosync.Get(rc(ctx), currentUser(ctx).ID, r.Document)
	if err != nil {
		return nil, err
	}
	return api.KosyncGetProgress200JSONResponse(modelKosyncProgressToAPI(res)), nil
}

// ── OPDS ──

func page(p *int) int {
	if p == nil || *p < 1 {
		return 1
	}
	return *p
}

func (s *Server) OpdsRoot(ctx context.Context, _ api.OpdsRootRequestObject) (api.OpdsRootResponseObject, error) {
	f, err := s.OPDS.Root(s.baseURL(ctx))
	if err != nil {
		return nil, err
	}
	return feedResponse{f}, nil
}

func (s *Server) OpdsBooks(ctx context.Context, r api.OpdsBooksRequestObject) (api.OpdsBooksResponseObject, error) {
	q := opds.BookQuery{Tag: deref(r.Params.Tag), Page: page(r.Params.Page)}
	params := url.Values{}
	var titleParts []string
	idParts := []string{"books"}
	if r.Params.Sort != nil {
		q.Sort = string(*r.Params.Sort)
		params.Set("sort", q.Sort)
		idParts = append(idParts, "sort:"+q.Sort)
		if q.Sort == "title" {
			titleParts = append(titleParts, "All books by title")
		} else {
			titleParts = append(titleParts, "Recently added")
		}
	}
	if r.Params.Status != nil {
		q.Status = string(*r.Params.Status)
		params.Set("status", q.Status)
		idParts = append(idParts, "status:"+q.Status)
		titleParts = append(titleParts, "Books: "+q.Status)
	}
	if q.Tag != "" {
		params.Set("tag", q.Tag)
		idParts = append(idParts, "tag:"+q.Tag)
		titleParts = append(titleParts, "Tag: "+q.Tag)
	}
	title := "Recently added"
	if len(titleParts) > 0 {
		title = strings.Join(titleParts, " — ")
	}
	id := strings.Join(idParts, ":")
	self := "/opds/books"
	if len(params) > 0 {
		self += "?" + params.Encode()
	}
	f, err := s.OPDS.Books(rc(ctx), s.baseURL(ctx), currentUser(ctx).ID, title, id, self, q)
	if err != nil {
		return nil, err
	}
	return feedResponse{f}, nil
}

func (s *Server) OpdsShelf(ctx context.Context, r api.OpdsShelfRequestObject) (api.OpdsShelfResponseObject, error) {
	f, err := s.OPDS.Shelf(rc(ctx), s.baseURL(ctx), currentUser(ctx).ID, deref(r.Params.Path), page(r.Params.Page))
	if err != nil {
		return nil, err
	}
	return feedResponse{f}, nil
}

func (s *Server) OpdsTags(ctx context.Context, _ api.OpdsTagsRequestObject) (api.OpdsTagsResponseObject, error) {
	f, err := s.OPDS.Tags(rc(ctx), s.baseURL(ctx))
	if err != nil {
		return nil, err
	}
	return feedResponse{f}, nil
}

func (s *Server) OpdsSearch(ctx context.Context, r api.OpdsSearchRequestObject) (api.OpdsSearchResponseObject, error) {
	q := opds.BookQuery{Q: r.Params.Q, Page: page(r.Params.Page)}
	self := "/opds/search?" + url.Values{"q": {r.Params.Q}}.Encode()
	f, err := s.OPDS.Books(rc(ctx), s.baseURL(ctx), currentUser(ctx).ID, "Search: "+r.Params.Q, "search:"+r.Params.Q, self, q)
	if err != nil {
		return nil, err
	}
	return feedResponse{f}, nil
}

func (s *Server) OpdsOpenSearch(ctx context.Context, _ api.OpdsOpenSearchRequestObject) (api.OpdsOpenSearchResponseObject, error) {
	return feedResponse{opds.OpenSearchDescription(s.baseURL(ctx))}, nil
}

func (s *Server) OpdsDownload(ctx context.Context, r api.OpdsDownloadRequestObject) (api.OpdsDownloadResponseObject, error) {
	f, err := s.Lib.BookFile(rc(ctx), r.Hash)
	if err != nil {
		return nil, err
	}
	return fileResponse{req: ginCtx(ctx).Request, file: f, etag: r.Hash, attachment: true}, nil
}

func (s *Server) OpdsCover(ctx context.Context, r api.OpdsCoverRequestObject) (api.OpdsCoverResponseObject, error) {
	return s.coverResponse(ctx, r.Hash, r.Params.V, r.Params.W)
}

// ── Retired third-party proxies (moved to standalone Web Next.js container; return 410 Gone) ──

func retiredProxyErr(endpoint string) error {
	return apperr.New(http.StatusGone, "endpoint_retired",
		"proxy endpoint "+endpoint+" has been retired from BookRoom API; please upgrade BookRoom Client")
}

func (s *Server) ProxyOpds(context.Context, api.ProxyOpdsRequestObject) (api.ProxyOpdsResponseObject, error) {
	return nil, retiredProxyErr("/api/opds/proxy")
}

func (s *Server) ProxyOpdsHead(context.Context, api.ProxyOpdsHeadRequestObject) (api.ProxyOpdsHeadResponseObject, error) {
	return nil, retiredProxyErr("/api/opds/proxy")
}

func (s *Server) ProxyKosync(context.Context, api.ProxyKosyncRequestObject) (api.ProxyKosyncResponseObject, error) {
	return nil, retiredProxyErr("/api/kosync")
}

func (s *Server) ProxyBookorbit(context.Context, api.ProxyBookorbitRequestObject) (api.ProxyBookorbitResponseObject, error) {
	return nil, retiredProxyErr("/api/bookorbit")
}

func (s *Server) ProxyGrimmory(context.Context, api.ProxyGrimmoryRequestObject) (api.ProxyGrimmoryResponseObject, error) {
	return nil, retiredProxyErr("/api/grimmory")
}

func (s *Server) ProxyHardcover(context.Context, api.ProxyHardcoverRequestObject) (api.ProxyHardcoverResponseObject, error) {
	return nil, retiredProxyErr("/api/hardcover/graphql")
}

func (s *Server) ProxyNotion1Post(context.Context, api.ProxyNotion1PostRequestObject) (api.ProxyNotion1PostResponseObject, error) {
	return nil, retiredProxyErr("/api/notion")
}

func (s *Server) ProxyNotion2Get(context.Context, api.ProxyNotion2GetRequestObject) (api.ProxyNotion2GetResponseObject, error) {
	return nil, retiredProxyErr("/api/notion")
}

func (s *Server) ProxyNotion2Patch(context.Context, api.ProxyNotion2PatchRequestObject) (api.ProxyNotion2PatchResponseObject, error) {
	return nil, retiredProxyErr("/api/notion")
}

func (s *Server) ProxyNotion2Delete(context.Context, api.ProxyNotion2DeleteRequestObject) (api.ProxyNotion2DeleteResponseObject, error) {
	return nil, retiredProxyErr("/api/notion")
}

func (s *Server) ProxyNotion3Get(context.Context, api.ProxyNotion3GetRequestObject) (api.ProxyNotion3GetResponseObject, error) {
	return nil, retiredProxyErr("/api/notion")
}

func (s *Server) ProxyNotion3Post(context.Context, api.ProxyNotion3PostRequestObject) (api.ProxyNotion3PostResponseObject, error) {
	return nil, retiredProxyErr("/api/notion")
}

func (s *Server) ProxyNotion3Patch(context.Context, api.ProxyNotion3PatchRequestObject) (api.ProxyNotion3PatchResponseObject, error) {
	return nil, retiredProxyErr("/api/notion")
}

func (s *Server) ProxySearchSource(context.Context, api.ProxySearchSourceRequestObject) (api.ProxySearchSourceResponseObject, error) {
	return nil, retiredProxyErr("/api/search-source/proxy")
}
