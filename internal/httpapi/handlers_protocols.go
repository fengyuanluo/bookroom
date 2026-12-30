package httpapi

import (
	"context"
	"net/http"
	"net/url"
	"strings"

	"github.com/gin-gonic/gin"

	"bookroom/internal/api"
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
	q := opds.BookQuery{Tag: deref(r.Params.Tag), Page: page(r.Params.Page), Cursor: deref(r.Params.Cursor)}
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
	return s.bookDownloadResponse(ctx, r.Hash)
}

func (s *Server) HeadOpdsDownload(ctx context.Context, r api.HeadOpdsDownloadRequestObject) (api.HeadOpdsDownloadResponseObject, error) {
	return s.bookDownloadResponse(ctx, r.Hash)
}

func (s *Server) OpdsCover(ctx context.Context, r api.OpdsCoverRequestObject) (api.OpdsCoverResponseObject, error) {
	return s.coverResponse(ctx, r.Hash, r.Params.V, r.Params.W)
}

func (s *Server) HeadOpdsCover(ctx context.Context, r api.HeadOpdsCoverRequestObject) (api.HeadOpdsCoverResponseObject, error) {
	return s.coverResponse(ctx, r.Hash, r.Params.V, r.Params.W)
}

// ── Retired third-party proxies & delegated search endpoints (return 410 Gone) ──

func (s *Server) registerRetiredRoutes(r *gin.Engine) {
	gone := func(endpoint string) gin.HandlerFunc {
		return func(c *gin.Context) {
			c.Header("Content-Type", "application/problem+json")
			c.JSON(http.StatusGone, gin.H{
				"type":      "/problems/endpoint_retired",
				"title":     "Gone",
				"status":    http.StatusGone,
				"detail":    "endpoint " + endpoint + " has been retired from BookRoom API; please upgrade BookRoom Client",
				"retryable": false,
			})
		}
	}
	r.GET("/api/opds/proxy", gone("/api/opds/proxy"))
	r.HEAD("/api/opds/proxy", gone("/api/opds/proxy"))
	r.POST("/api/kosync", gone("/api/kosync"))
	r.POST("/api/bookorbit", gone("/api/bookorbit"))
	r.POST("/api/grimmory", gone("/api/grimmory"))
	r.POST("/api/hardcover/graphql", gone("/api/hardcover/graphql"))
	r.POST("/api/notion/:s1", gone("/api/notion"))
	r.GET("/api/notion/:s1/:s2", gone("/api/notion"))
	r.PATCH("/api/notion/:s1/:s2", gone("/api/notion"))
	r.DELETE("/api/notion/:s1/:s2", gone("/api/notion"))
	r.GET("/api/notion/:s1/:s2/:s3", gone("/api/notion"))
	r.POST("/api/notion/:s1/:s2/:s3", gone("/api/notion"))
	r.PATCH("/api/notion/:s1/:s2/:s3", gone("/api/notion"))
	r.POST("/api/search-source/proxy", gone("/api/search-source/proxy"))
	r.GET("/api/v1/search-sources/recommendations", gone("/api/v1/search-sources/recommendations"))
	r.POST("/api/v1/search-sources/:sourceId/token", gone("/api/v1/search-sources/{sourceId}/token"))
}
