package httpapi

import (
	"slices"
	"time"

	openapi_types "github.com/oapi-codegen/runtime/types"

	"bookroom/internal/api"
	"bookroom/internal/model"
)

func mapSlice[A, B any](in []A, fn func(A) B) []B {
	if in == nil {
		return nil
	}
	out := make([]B, len(in))
	for i, v := range in {
		out[i] = fn(v)
	}
	return out
}

func mapPtrSlice[A, B any](in *[]A, fn func(A) B) *[]B {
	if in == nil {
		return nil
	}
	out := make([]B, len(*in))
	for i, v := range *in {
		out[i] = fn(v)
	}
	return &out
}

func cloneStringSlicePtr(in *[]string) *[]string {
	if in == nil {
		return nil
	}
	cp := slices.Clone(*in)
	return &cp
}

func datePtrToTimePtr(d *openapi_types.Date) *time.Time {
	if d == nil {
		return nil
	}
	t := d.Time
	return &t
}

func modelWebnovelToAPI(w *model.WebnovelInfo) *api.WebnovelInfo {
	if w == nil {
		return nil
	}
	var st *api.WebnovelInfoStatus
	if w.Status != nil {
		v := api.WebnovelInfoStatus(*w.Status)
		st = &v
	}
	return &api.WebnovelInfo{
		ChapterCount:  w.ChapterCount,
		LatestChapter: w.LatestChapter,
		LatestUpdate:  w.LatestUpdate,
		SourceUrl:     w.SourceUrl,
		Status:        st,
		WordCount:     w.WordCount,
	}
}

func apiWebnovelToModel(w *api.WebnovelInfo) *model.WebnovelInfo {
	if w == nil {
		return nil
	}
	var st *model.WebnovelInfoStatus
	if w.Status != nil {
		v := model.WebnovelInfoStatus(*w.Status)
		st = &v
	}
	return &model.WebnovelInfo{
		ChapterCount:  w.ChapterCount,
		LatestChapter: w.LatestChapter,
		LatestUpdate:  w.LatestUpdate,
		SourceUrl:     w.SourceUrl,
		Status:        st,
		WordCount:     w.WordCount,
	}
}

func modelBookFileToAPI(f model.BookFile) api.BookFile {
	var prog *[]float64
	if f.Progress != nil {
		cp := slices.Clone(*f.Progress)
		prog = &cp
	}
	return api.BookFile{
		AddedAt:          f.AddedAt,
		Format:           api.BookFormat(f.Format),
		Hash:             f.Hash,
		IsPinned:         f.IsPinned,
		IsPrimary:        f.IsPrimary,
		LastReadAt:       f.LastReadAt,
		OriginalFilename: f.OriginalFilename,
		PageCount:        f.PageCount,
		Progress:         prog,
		Size:             f.Size,
	}
}

func modelBookStateToAPI(s model.BookState) api.BookState {
	var prog *[]float64
	if s.Progress != nil {
		cp := slices.Clone(*s.Progress)
		prog = &cp
	}
	var rs *api.ReadingStatus
	if s.ReadingStatus != nil {
		v := api.ReadingStatus(*s.ReadingStatus)
		rs = &v
	}
	return api.BookState{
		LastReadAt:    s.LastReadAt,
		LastReadHash:  s.LastReadHash,
		Progress:      prog,
		ReadingStatus: rs,
		Shelf:         s.Shelf,
	}
}

func modelQuotaToAPI(q *model.QuotaInfo) *api.QuotaInfo {
	if q == nil {
		return nil
	}
	return &api.QuotaInfo{
		Cost:      q.Cost,
		Label:     q.Label,
		Limit:     q.Limit,
		Remaining: q.Remaining,
		ResetAt:   q.ResetAt,
	}
}

func modelBookSourceLabelToAPI(s *model.BookSourceLabel) *api.BookSourceLabel {
	if s == nil {
		return nil
	}
	return &api.BookSourceLabel{Id: s.Id, Name: s.Name}
}

func modelBookAlternateToAPI(a model.BookAlternate) api.BookAlternate {
	var sk *api.SourceKind
	if a.SourceKind != nil {
		v := api.SourceKind(*a.SourceKind)
		sk = &v
	}
	var tier *api.CandidateTier
	if a.Tier != nil {
		v := api.CandidateTier(*a.Tier)
		tier = &v
	}
	return api.BookAlternate{
		Authors:            cloneStringSlicePtr(a.Authors),
		AvailableFormats:   cloneStringSlicePtr(a.AvailableFormats),
		Cached:             a.Cached,
		ChapterCount:       a.ChapterCount,
		CoverPath:          a.CoverPath,
		DetailPath:         a.DetailPath,
		DirectDownload:     a.DirectDownload,
		FilePath:           a.FilePath,
		Format:             api.BookFormat(a.Format),
		HasCover:           a.HasCover,
		Hash:               a.Hash,
		Id:                 a.Id,
		LatestChapter:      a.LatestChapter,
		Quality:            a.Quality,
		Quota:              modelQuotaToAPI(a.Quota),
		Score:              a.Score,
		Size:               a.Size,
		SourceId:           a.SourceId,
		SourceKind:         sk,
		SourceName:         a.SourceName,
		Tier:               tier,
		Title:              a.Title,
		VerifiedPartialMd5: a.VerifiedPartialMd5,
		WordCount:          a.WordCount,
	}
}

func modelSearchWarningToAPI(w model.SearchWarning) api.SearchWarning {
	var ck *api.ChallengeKind
	if w.ChallengeKind != nil {
		v := api.ChallengeKind(*w.ChallengeKind)
		ck = &v
	}
	return api.SearchWarning{
		ChallengeKind:     ck,
		Code:              api.ProblemCode(w.Code),
		Message:           w.Message,
		Provider:          w.Provider,
		ProviderName:      w.ProviderName,
		RetryAfterSeconds: w.RetryAfterSeconds,
	}
}

func modelBookToAPI(b model.Book) api.Book {
	var sk *api.SourceKind
	if b.SourceKind != nil {
		v := api.SourceKind(*b.SourceKind)
		sk = &v
	}
	var tier *api.CandidateTier
	if b.Tier != nil {
		v := api.CandidateTier(*b.Tier)
		tier = &v
	}
	return api.Book{
		AddedAt:            b.AddedAt,
		Alternates:         mapPtrSlice(b.Alternates, modelBookAlternateToAPI),
		Authors:            slices.Clone(b.Authors),
		AvailableFormats:   cloneStringSlicePtr(b.AvailableFormats),
		Cached:             b.Cached,
		ChapterCount:       b.ChapterCount,
		CoverHash:          b.CoverHash,
		CoverPath:          b.CoverPath,
		Description:        b.Description,
		DetailPath:         b.DetailPath,
		FilePath:           b.FilePath,
		Files:              mapPtrSlice(b.Files, modelBookFileToAPI),
		Format:             api.BookFormat(b.Format),
		HasCover:           b.HasCover,
		Hash:               b.Hash,
		Isbn:               b.Isbn,
		Language:           b.Language,
		LatestChapter:      b.LatestChapter,
		LockedFields:       slices.Clone(b.LockedFields),
		MatchTier:          b.MatchTier,
		MetadataSource:     b.MetadataSource,
		OriginalFilename:   b.OriginalFilename,
		PageCount:          b.PageCount,
		Published:          b.Published,
		Publisher:          b.Publisher,
		Quota:              modelQuotaToAPI(b.Quota),
		Score:              b.Score,
		Series:             b.Series,
		SeriesIndex:        b.SeriesIndex,
		Size:               b.Size,
		Source:             modelBookSourceLabelToAPI(b.Source),
		SourceId:           b.SourceId,
		SourceKind:         sk,
		SourceName:         b.SourceName,
		State:              modelBookStateToAPI(b.State),
		Tags:               slices.Clone(b.Tags),
		Tier:               tier,
		Title:              b.Title,
		UniqueSources:      b.UniqueSources,
		UpdatedAt:          b.UpdatedAt,
		VerifiedPartialMd5: b.VerifiedPartialMd5,
		Webnovel:           modelWebnovelToAPI(b.Webnovel),
		WordCount:          b.WordCount,
		WorkId:             b.WorkId,
		WorkKey:            b.WorkKey,
		WorkType:           api.WorkType(b.WorkType),
	}
}

func modelBookPageToAPI(p model.BookPage) api.BookPage {
	return api.BookPage{
		Items:      mapSlice(p.Items, modelBookToAPI),
		NextCursor: p.NextCursor,
		Total:      p.Total,
		Warnings:   mapPtrSlice(p.Warnings, modelSearchWarningToAPI),
	}
}

func apiBookMetadataPatchToModel(p api.BookMetadataPatch) model.BookMetadataPatch {
	var wt *model.WorkType
	if p.WorkType != nil {
		v := model.WorkType(*p.WorkType)
		wt = &v
	}
	return model.BookMetadataPatch{
		Authors:     cloneStringSlicePtr(p.Authors),
		Description: p.Description,
		Isbn:        p.Isbn,
		Language:    p.Language,
		Published:   p.Published,
		Publisher:   p.Publisher,
		Series:      p.Series,
		SeriesIndex: p.SeriesIndex,
		Tags:        cloneStringSlicePtr(p.Tags),
		Title:       p.Title,
		WorkType:    wt,
	}
}

func apiMetadataFieldsToModel(fs []api.MetadataField) []model.MetadataField {
	return mapSlice(fs, func(f api.MetadataField) model.MetadataField { return model.MetadataField(f) })
}

func modelShelvesToAPI(items []model.ShelfNode) []api.Shelf {
	return mapSlice(items, func(s model.ShelfNode) api.Shelf {
		return api.Shelf{Count: s.Count, Depth: s.Depth, Name: s.Name, Path: s.Path, TotalCount: s.TotalCount}
	})
}

func modelTagsToAPI(items []model.TagCount) []api.Tag {
	return mapSlice(items, func(t model.TagCount) api.Tag {
		return api.Tag{Count: t.Count, Name: t.Name}
	})
}

func modelDuplicatePageToAPI(p model.DuplicateWorkGroupPage) api.DuplicateWorkGroupPage {
	return api.DuplicateWorkGroupPage{
		Items: mapSlice(p.Items, func(g model.DuplicateGroup) api.DuplicateWorkGroup {
			return api.DuplicateWorkGroup{
				Confidence:            api.DuplicateWorkGroupConfidence(g.Confidence),
				Key:                   g.Key,
				Reason:                api.DuplicateWorkGroupReason(g.Reason),
				SuggestedTargetWorkId: g.SuggestedTargetWorkId,
				Works:                 mapSlice(g.Works, modelBookToAPI),
			}
		}),
		NextCursor: p.NextCursor,
		Total:      p.Total,
	}
}

func apiMergeWorksItemsToModel(items []api.MergeWorksItem) []model.MergeWorksItem {
	return mapSlice(items, func(it api.MergeWorksItem) model.MergeWorksItem {
		return model.MergeWorksItem{
			SourceWorkIds: slices.Clone(it.SourceWorkIds),
			TargetWorkId:  it.TargetWorkId,
		}
	})
}

func modelMergeWorksResponseToAPI(r model.MergeWorksResponse) api.MergeWorksResponse {
	return api.MergeWorksResponse{
		Items:       mapSlice(r.Items, modelBookToAPI),
		MergedWorks: r.MergedWorks,
	}
}

func modelExploreKindToAPI(k model.ExploreKind) api.ExploreKind {
	var st *api.FlexChildStyle
	if k.Style != nil {
		st = &api.FlexChildStyle{
			LayoutAlignSelf:        k.Style.LayoutAlignSelf,
			LayoutFlexBasisPercent: k.Style.LayoutFlexBasisPercent,
			LayoutFlexGrow:         k.Style.LayoutFlexGrow,
			LayoutFlexShrink:       k.Style.LayoutFlexShrink,
			LayoutJustifySelf:      k.Style.LayoutJustifySelf,
			LayoutWrapBefore:       k.Style.LayoutWrapBefore,
			Span:                   k.Style.Span,
		}
	}
	return api.ExploreKind{
		Chars:       cloneStringSlicePtr(k.Chars),
		Default:     k.Default,
		DisplayName: k.DisplayName,
		Error:       k.Error,
		FilterKey:   k.FilterKey,
		FilterValue: k.FilterValue,
		HasAction:   k.HasAction,
		Id:          k.Id,
		Interactive: k.Interactive,
		Style:       st,
		Title:       k.Title,
		Type:        api.ExploreKindType(k.Type),
		Value:       k.Value,
	}
}

func modelExploreKindsToAPI(ks []model.ExploreKind) []api.ExploreKind {
	return mapSlice(ks, modelExploreKindToAPI)
}

func modelExploreCatalogToAPI(c model.ExploreCatalogResponse) api.ExploreCatalogResponse {
	filters := mapPtrSlice(c.Filters, func(g model.ExploreFilterGroup) api.ExploreFilterGroup {
		return api.ExploreFilterGroup{
			Key:   g.Key,
			Label: g.Label,
			Type:  g.Type,
			Options: mapSlice(g.Options, func(o model.ExploreFilterOption) api.ExploreFilterOption {
				return api.ExploreFilterOption{Count: o.Count, Label: o.Label, Value: o.Value}
			}),
		}
	})
	sources := mapSlice(c.Sources, func(src model.ExploreSource) api.ExploreSource {
		return api.ExploreSource{
			Description: src.Description,
			Group:       src.Group,
			HasKinds:    src.HasKinds,
			Id:          src.Id,
			Kind:        api.SubSourceKind(src.Kind),
			Kinds:       mapPtrSlice(src.Kinds, modelExploreKindToAPI),
			Name:        src.Name,
		}
	})
	return api.ExploreCatalogResponse{
		Filters:         filters,
		Mode:            api.ExploreMode(c.Mode),
		ProtocolVersion: c.ProtocolVersion,
		Sources:         sources,
	}
}

func apiMetadataQueryToModel(q api.MetadataQuery) model.MetadataQuery {
	var wt *model.WorkType
	if q.WorkType != nil {
		v := model.WorkType(*q.WorkType)
		wt = &v
	}
	return model.MetadataQuery{
		Author:   q.Author,
		Isbn:     q.Isbn,
		Provider: q.Provider,
		Title:    q.Title,
		WorkType: wt,
	}
}

func modelMetadataCandidateToAPI(c model.MetadataCandidate) api.MetadataCandidate {
	return api.MetadataCandidate{
		Authors:     slices.Clone(c.Authors),
		CoverUrl:    c.CoverUrl,
		Description: c.Description,
		Isbn:        c.Isbn,
		Language:    c.Language,
		PageCount:   c.PageCount,
		Provider:    c.Provider,
		ProviderId:  c.ProviderId,
		Published:   c.Published,
		Publisher:   c.Publisher,
		Score:       c.Score,
		Series:      c.Series,
		SeriesIndex: c.SeriesIndex,
		SourceUrl:   c.SourceUrl,
		Tags:        slices.Clone(c.Tags),
		Title:       c.Title,
		Webnovel:    modelWebnovelToAPI(c.Webnovel),
		WorkType:    api.WorkType(c.WorkType),
	}
}

func modelCandidateListToAPI(l model.CandidateList) api.CandidateList {
	return api.CandidateList{
		Candidates: mapSlice(l.Candidates, modelMetadataCandidateToAPI),
		Errors: mapSlice(l.Errors, func(e model.ProviderError) api.ProviderError {
			return api.ProviderError{Message: e.Message, Provider: e.Provider, RetryAt: e.RetryAt}
		}),
	}
}

func apiApplyMetadataRequestToModel(r api.ApplyMetadataRequest) model.ApplyMetadataRequest {
	return model.ApplyMetadataRequest{
		Fields:     mapPtrSlice(r.Fields, func(f api.MetadataField) model.MetadataField { return model.MetadataField(f) }),
		Provider:   r.Provider,
		ProviderId: r.ProviderId,
	}
}

func modelScrapeJobToAPI(j model.ScrapeJob) api.ScrapeJob {
	return api.ScrapeJob{
		Hash:      j.Hash,
		NextRunAt: j.NextRunAt,
		Status:    api.ScrapeJobStatus(j.Status),
		WorkId:    j.WorkId,
	}
}

func modelMetadataProviderToAPI(p model.MetadataProviderInfo) api.MetadataProvider {
	var caps *api.ProviderCapabilities
	if p.Capabilities != nil {
		caps = &api.ProviderCapabilities{
			Cover:       p.Capabilities.Cover,
			Isbn:        p.Capabilities.Isbn,
			Series:      p.Capabilities.Series,
			TitleAuthor: p.Capabilities.TitleAuthor,
			Webnovel:    p.Capabilities.Webnovel,
		}
	}
	var rl *api.MetadataProviderRiskLevel
	if p.RiskLevel != nil {
		v := api.MetadataProviderRiskLevel(*p.RiskLevel)
		rl = &v
	}
	var settings *map[string]string
	if p.Settings != nil {
		cp := make(map[string]string, len(*p.Settings))
		for k, v := range *p.Settings {
			cp[k] = v
		}
		settings = &cp
	}
	schema := mapPtrSlice(p.SettingsSchema, func(f model.ProviderSettingField) api.ProviderSettingField {
		return api.ProviderSettingField{
			DefaultValue: f.DefaultValue,
			Description:  f.Description,
			EnvVar:       f.EnvVar,
			Key:          f.Key,
			Label:        f.Label,
			Secret:       f.Secret,
			Type:         f.Type,
		}
	})
	wts := mapPtrSlice(p.WorkTypes, func(wt model.WorkType) api.WorkType { return api.WorkType(wt) })
	return api.MetadataProvider{
		AuthEnvVars:      cloneStringSlicePtr(p.AuthEnvVars),
		Capabilities:     caps,
		Configured:       p.Configured,
		DefaultEnabled:   p.DefaultEnabled,
		DefaultPriority:  p.DefaultPriority,
		DefaultRateLimit: p.DefaultRateLimit,
		Description:      p.Description,
		DocsUrl:          p.DocsUrl,
		Enabled:          p.Enabled,
		EnabledOverride:  p.EnabledOverride,
		Id:               p.Id,
		Languages:        cloneStringSlicePtr(p.Languages),
		LastError:        p.LastError,
		Name:             p.Name,
		PausedUntil:      p.PausedUntil,
		Priority:         p.Priority,
		RateLimit:        p.RateLimit,
		Reason:           p.Reason,
		RequiresAuth:     p.RequiresAuth,
		RiskLevel:        rl,
		Settings:         settings,
		SettingsSchema:   schema,
		SourceProject:    p.SourceProject,
		WorkType:         api.WorkType(p.WorkType),
		WorkTypes:        wts,
	}
}

func modelMetadataProvidersToAPI(ps []model.MetadataProviderInfo) []api.MetadataProvider {
	return mapSlice(ps, modelMetadataProviderToAPI)
}

func apiUpdateMetadataProviderToModel(r api.UpdateMetadataProviderRequest) model.UpdateMetadataProviderRequest {
	return model.UpdateMetadataProviderRequest{
		Enabled:   r.Enabled,
		Priority:  r.Priority,
		RateLimit: r.RateLimit,
		Settings:  r.Settings,
	}
}

func apiTestMetadataProviderToModel(r api.TestMetadataProviderRequest) model.TestMetadataProviderRequest {
	return model.TestMetadataProviderRequest{
		Author:      r.Author,
		FetchDetail: r.FetchDetail,
		Isbn:        r.Isbn,
		ProbeCover:  r.ProbeCover,
		Title:       r.Title,
	}
}

func modelTestMetadataProviderResponseToAPI(r model.TestMetadataProviderResponse) api.TestMetadataProviderResponse {
	var cp *api.CoverProbeResult
	if r.CoverProbe != nil {
		cp = &api.CoverProbeResult{
			Bytes:       r.CoverProbe.Bytes,
			ContentType: r.CoverProbe.ContentType,
			Error:       r.CoverProbe.Error,
			Ok:          r.CoverProbe.Ok,
			Status:      r.CoverProbe.Status,
			Url:         r.CoverProbe.Url,
		}
	}
	var top *api.MetadataCandidate
	if r.TopCandidate != nil {
		v := modelMetadataCandidateToAPI(*r.TopCandidate)
		top = &v
	}
	return api.TestMetadataProviderResponse{
		CandidateCount: r.CandidateCount,
		CoverProbe:     cp,
		Diagnosis: api.ProviderDiagnosis{
			Category:   api.ProviderDiagnosisCategory(r.Diagnosis.Category),
			Hint:       r.Diagnosis.Hint,
			HttpStatus: r.Diagnosis.HttpStatus,
			Message:    r.Diagnosis.Message,
		},
		DurationMs:   r.DurationMs,
		Ok:           r.Ok,
		ProviderId:   r.ProviderId,
		TopCandidate: top,
	}
}

func modelStatsSummaryToAPI(s model.StatsSummary) api.StatsSummary {
	return api.StatsSummary{
		BooksRead:     s.BooksRead,
		CurrentStreak: s.CurrentStreak,
		From:          openapi_types.Date{Time: s.From},
		LongestStreak: s.LongestStreak,
		ReadingDays:   s.ReadingDays,
		To:            openapi_types.Date{Time: s.To},
		TotalPages:    s.TotalPages,
		TotalSeconds:  s.TotalSeconds,
	}
}

func modelDailyStatsToAPI(d model.DailyStats) api.DailyStats {
	return api.DailyStats{
		Items: mapSlice(d.Items, func(it model.DailyStat) api.DailyStat {
			return api.DailyStat{
				Date:    openapi_types.Date{Time: it.Date},
				Pages:   it.Pages,
				Seconds: it.Seconds,
			}
		}),
		Timezone: d.Timezone,
	}
}

func modelBookStatsToAPI(b model.BookStats) api.BookStats {
	return api.BookStats{
		Items: mapSlice(b.Items, func(it model.BookStat) api.BookStat {
			return api.BookStat{
				Authors:    it.Authors,
				BookHash:   it.BookHash,
				LastReadAt: it.LastReadAt,
				Pages:      it.Pages,
				Seconds:    it.Seconds,
				Title:      it.Title,
			}
		}),
	}
}

func apiKosyncProgressInToModel(in api.KosyncProgressIn) model.KosyncProgressIn {
	return model.KosyncProgressIn{
		Device:     in.Device,
		DeviceId:   in.DeviceId,
		Document:   in.Document,
		Metadata:   in.Metadata,
		Percentage: in.Percentage,
		Progress:   in.Progress,
	}
}

func modelKosyncPutResultToAPI(r model.KosyncPutResult) api.KosyncPutResult {
	return api.KosyncPutResult{Document: r.Document, Timestamp: r.Timestamp}
}

func modelKosyncProgressToAPI(p model.KosyncProgress) api.KosyncProgress {
	return api.KosyncProgress{
		Device:     p.Device,
		DeviceId:   p.DeviceId,
		Document:   p.Document,
		Percentage: p.Percentage,
		Progress:   p.Progress,
		Timestamp:  p.Timestamp,
	}
}

func modelReadestBookRowToAPI(b model.ReadestBookRow) api.ReadestBookRow {
	var prog *[]float64
	if b.Progress != nil {
		cp := slices.Clone(*b.Progress)
		prog = &cp
	}
	return api.ReadestBookRow{
		Author:                 b.Author,
		BookHash:               b.BookHash,
		CoverHash:              b.CoverHash,
		CoverUpdatedAt:         b.CoverUpdatedAt,
		CreatedAt:              b.CreatedAt,
		DeletedAt:              b.DeletedAt,
		Format:                 b.Format,
		GroupId:                b.GroupId,
		GroupName:              b.GroupName,
		GroupUpdatedAt:         b.GroupUpdatedAt,
		MetaHash:               b.MetaHash,
		Metadata:               b.Metadata,
		MetadataUpdatedAt:      b.MetadataUpdatedAt,
		OriginalFilename:       b.OriginalFilename,
		PageCount:              b.PageCount,
		Progress:               prog,
		ReadingStatus:          b.ReadingStatus,
		ReadingStatusUpdatedAt: b.ReadingStatusUpdatedAt,
		SourceTitle:            b.SourceTitle,
		SyncedAt:               b.SyncedAt,
		Tags:                   cloneStringSlicePtr(b.Tags),
		Title:                  b.Title,
		UpdatedAt:              b.UpdatedAt,
		UploadedAt:             b.UploadedAt,
		UserId:                 b.UserId,
	}
}

func modelReadestConfigRowToAPI(c model.ReadestConfigRow) api.ReadestConfigRow {
	return api.ReadestConfigRow{
		BookHash:     c.BookHash,
		CreatedAt:    c.CreatedAt,
		DeletedAt:    c.DeletedAt,
		Location:     c.Location,
		MetaHash:     c.MetaHash,
		Progress:     c.Progress,
		RsvpPosition: c.RsvpPosition,
		SearchConfig: c.SearchConfig,
		TtsPacks:     c.TtsPacks,
		UpdatedAt:    c.UpdatedAt,
		UserId:       c.UserId,
		ViewSettings: c.ViewSettings,
		Xpointer:     c.Xpointer,
	}
}

func modelReadestNoteRowToAPI(n model.ReadestNoteRow) api.ReadestNoteRow {
	return api.ReadestNoteRow{
		BookHash:   n.BookHash,
		Cfi:        n.Cfi,
		Color:      n.Color,
		CreatedAt:  n.CreatedAt,
		Crosspoint: n.Crosspoint,
		DeletedAt:  n.DeletedAt,
		Global:     n.Global,
		Id:         n.Id,
		Ink:        n.Ink,
		MetaHash:   n.MetaHash,
		Note:       n.Note,
		Page:       n.Page,
		Style:      n.Style,
		Text:       n.Text,
		Type:       n.Type,
		UpdatedAt:  n.UpdatedAt,
		UserId:     n.UserId,
		Xpointer0:  n.Xpointer0,
		Xpointer1:  n.Xpointer1,
	}
}

func modelReadestStatBookToAPI(s model.ReadestStatBook) api.ReadestStatBook {
	return api.ReadestStatBook{
		Authors:     s.Authors,
		BookHash:    s.BookHash,
		DeletedAt:   s.DeletedAt,
		DeletedAtMs: s.DeletedAtMs,
		Title:       s.Title,
		UpdatedAt:   s.UpdatedAt,
		UpdatedAtMs: s.UpdatedAtMs,
		UserId:      s.UserId,
	}
}

func apiReadestStatBookToModel(s api.ReadestStatBook) model.ReadestStatBook {
	return model.ReadestStatBook{
		Authors:     s.Authors,
		BookHash:    s.BookHash,
		DeletedAt:   s.DeletedAt,
		DeletedAtMs: s.DeletedAtMs,
		Title:       s.Title,
		UpdatedAt:   s.UpdatedAt,
		UpdatedAtMs: s.UpdatedAtMs,
		UserId:      s.UserId,
	}
}

func modelReadestStatPageToAPI(p model.ReadestStatPage) api.ReadestStatPage {
	return api.ReadestStatPage{
		BookHash:    p.BookHash,
		DeletedAt:   p.DeletedAt,
		DeletedAtMs: p.DeletedAtMs,
		Duration:    p.Duration,
		Ext:         p.Ext,
		Page:        p.Page,
		StartTime:   p.StartTime,
		TotalPages:  p.TotalPages,
		UpdatedAt:   p.UpdatedAt,
		UpdatedAtMs: p.UpdatedAtMs,
		UserId:      p.UserId,
	}
}

func apiReadestStatPageToModel(p api.ReadestStatPage) model.ReadestStatPage {
	return model.ReadestStatPage{
		BookHash:    p.BookHash,
		DeletedAt:   p.DeletedAt,
		DeletedAtMs: p.DeletedAtMs,
		Duration:    p.Duration,
		Ext:         p.Ext,
		Page:        p.Page,
		StartTime:   p.StartTime,
		TotalPages:  p.TotalPages,
		UpdatedAt:   p.UpdatedAt,
		UpdatedAtMs: p.UpdatedAtMs,
		UserId:      p.UserId,
	}
}

func modelReadestPullResponseToAPI(r model.ReadestPullResponse) api.ReadestPullResponse {
	return api.ReadestPullResponse{
		Books:     mapSlice(r.Books, modelReadestBookRowToAPI),
		Configs:   mapSlice(r.Configs, modelReadestConfigRowToAPI),
		Notes:     mapSlice(r.Notes, modelReadestNoteRowToAPI),
		StatBooks: mapSlice(r.StatBooks, modelReadestStatBookToAPI),
		StatPages: mapSlice(r.StatPages, modelReadestStatPageToAPI),
	}
}

func apiReadestPushRequestToModel(r api.ReadestPushRequest) model.ReadestPushRequest {
	return model.ReadestPushRequest{
		Books: mapPtrSlice(r.Books, func(b api.ReadestBookIn) model.ReadestBookIn {
			var prog *[]float64
			if b.Progress != nil {
				cp := slices.Clone(*b.Progress)
				prog = &cp
			}
			return model.ReadestBookIn{
				Author:                 b.Author,
				CoverHash:              b.CoverHash,
				CoverUpdatedAt:         b.CoverUpdatedAt,
				CreatedAt:              b.CreatedAt,
				DeletedAt:              b.DeletedAt,
				Format:                 b.Format,
				GroupId:                b.GroupId,
				GroupName:              b.GroupName,
				GroupUpdatedAt:         b.GroupUpdatedAt,
				Hash:                   b.Hash,
				MetaHash:               b.MetaHash,
				Metadata:               b.Metadata,
				MetadataUpdatedAt:      b.MetadataUpdatedAt,
				OriginalFilename:       b.OriginalFilename,
				PageCount:              b.PageCount,
				Progress:               prog,
				ReadingStatus:          b.ReadingStatus,
				ReadingStatusUpdatedAt: b.ReadingStatusUpdatedAt,
				SourceTitle:            b.SourceTitle,
				Tags:                   cloneStringSlicePtr(b.Tags),
				Title:                  b.Title,
				UpdatedAt:              b.UpdatedAt,
				UploadedAt:             b.UploadedAt,
				AdditionalProperties:   b.AdditionalProperties,
			}
		}),
		Configs: mapPtrSlice(r.Configs, func(c api.ReadestConfigIn) model.ReadestConfigIn {
			return model.ReadestConfigIn{
				BookHash:             c.BookHash,
				Location:             c.Location,
				MetaHash:             c.MetaHash,
				Progress:             c.Progress,
				RsvpPosition:         c.RsvpPosition,
				SearchConfig:         c.SearchConfig,
				TtsPacks:             c.TtsPacks,
				UpdatedAt:            c.UpdatedAt,
				ViewSettings:         c.ViewSettings,
				Xpointer:             c.Xpointer,
				AdditionalProperties: c.AdditionalProperties,
			}
		}),
		Notes: mapPtrSlice(r.Notes, func(n api.ReadestNoteIn) model.ReadestNoteIn {
			return model.ReadestNoteIn{
				BookHash:             n.BookHash,
				Cfi:                  n.Cfi,
				Color:                n.Color,
				CreatedAt:            n.CreatedAt,
				Crosspoint:           n.Crosspoint,
				DeletedAt:            n.DeletedAt,
				Global:               n.Global,
				Id:                   n.Id,
				Ink:                  n.Ink,
				MetaHash:             n.MetaHash,
				Note:                 n.Note,
				Page:                 n.Page,
				Style:                n.Style,
				Text:                 n.Text,
				Type:                 n.Type,
				UpdatedAt:            n.UpdatedAt,
				Xpointer0:            n.Xpointer0,
				Xpointer1:            n.Xpointer1,
				AdditionalProperties: n.AdditionalProperties,
			}
		}),
		StatBooks: mapPtrSlice(r.StatBooks, apiReadestStatBookToModel),
		StatPages: mapPtrSlice(r.StatPages, apiReadestStatPageToModel),
	}
}

func modelReadestPushResponseToAPI(r model.ReadestPushResponse) api.ReadestPushResponse {
	return api.ReadestPushResponse{
		Books:   mapSlice(r.Books, modelReadestBookRowToAPI),
		Configs: mapSlice(r.Configs, modelReadestConfigRowToAPI),
		Notes:   mapSlice(r.Notes, modelReadestNoteRowToAPI),
	}
}

func modelReplicaRowToAPI(r model.ReplicaRow) api.ReplicaRow {
	return api.ReplicaRow{
		CreatedAt:     r.CreatedAt,
		DeletedAtTs:   r.DeletedAtTs,
		FieldsJsonb:   r.FieldsJsonb,
		Kind:          r.Kind,
		ManifestJsonb: r.ManifestJsonb,
		ModifiedAt:    r.ModifiedAt,
		Reincarnation: r.Reincarnation,
		ReplicaId:     r.ReplicaId,
		SchemaVersion: r.SchemaVersion,
		UpdatedAtTs:   r.UpdatedAtTs,
		UserId:        r.UserId,
	}
}

func modelReplicaRowsToAPI(rows []model.ReplicaRow) []api.ReplicaRow {
	return mapSlice(rows, modelReplicaRowToAPI)
}

func apiReplicaRowsToModel(rows []api.ReplicaRow) []model.ReplicaRow {
	return mapSlice(rows, func(r api.ReplicaRow) model.ReplicaRow {
		return model.ReplicaRow{
			CreatedAt:     r.CreatedAt,
			DeletedAtTs:   r.DeletedAtTs,
			FieldsJsonb:   r.FieldsJsonb,
			Kind:          r.Kind,
			ManifestJsonb: r.ManifestJsonb,
			ModifiedAt:    r.ModifiedAt,
			Reincarnation: r.Reincarnation,
			ReplicaId:     r.ReplicaId,
			SchemaVersion: r.SchemaVersion,
			UpdatedAtTs:   r.UpdatedAtTs,
			UserId:        r.UserId,
		}
	})
}

func apiReplicaCursorsToModel(cs []api.ReplicaCursor) []model.ReplicaCursor {
	return mapSlice(cs, func(c api.ReplicaCursor) model.ReplicaCursor {
		return model.ReplicaCursor{Kind: c.Kind, Since: c.Since}
	})
}

func modelReplicaPullResultsToAPI(rs []model.ReplicaPullResult) []api.ReplicaPullResult {
	return mapSlice(rs, func(r model.ReplicaPullResult) api.ReplicaPullResult {
		return api.ReplicaPullResult{Kind: r.Kind, Rows: modelReplicaRowsToAPI(r.Rows)}
	})
}

func modelReplicaKeyToAPI(k model.ReplicaKey) api.ReplicaKey {
	return api.ReplicaKey{Alg: k.Alg, CreatedAt: k.CreatedAt, Salt: k.Salt, SaltId: k.SaltId}
}

func modelReplicaKeysToAPI(ks []model.ReplicaKey) []api.ReplicaKey {
	return mapSlice(ks, modelReplicaKeyToAPI)
}

func apiReadestPullVocabularyParamsToModel(p api.ReadestPullVocabularyParams) model.ReadestPullVocabularyParams {
	return model.ReadestPullVocabularyParams{SinceTs: p.SinceTs, SinceId: p.SinceId, Limit: p.Limit}
}

func modelVocabularyRowToAPI(r model.VocabularyRow) api.VocabularyRow {
	return api.VocabularyRow{
		CreatedAt:   r.CreatedAt,
		DeletedAt:   r.DeletedAt,
		Hint:        r.Hint,
		Id:          r.Id,
		Lang:        r.Lang,
		ModifiedAt:  r.ModifiedAt,
		Occurrences: slices.Clone(r.Occurrences),
		State:       api.VocabularyRowState(r.State),
		UpdatedAt:   r.UpdatedAt,
		UserId:      r.UserId,
		Word:        r.Word,
		WordKey:     r.WordKey,
	}
}

func modelVocabularyRowsToAPI(rows []model.VocabularyRow) []api.VocabularyRow {
	return mapSlice(rows, modelVocabularyRowToAPI)
}

func apiVocabularyPushRequestToModel(r api.VocabularyPushRequest) model.VocabularyPushRequest {
	return model.VocabularyPushRequest{Rows: slices.Clone(r.Rows)}
}

func modelVocabularyPushResponseToAPI(r model.VocabularyPushResponse) api.VocabularyPushResponse {
	return api.VocabularyPushResponse{
		Rejected: slices.Clone(r.Rejected),
		Rows:     modelVocabularyRowsToAPI(r.Rows),
	}
}

func apiUploadUrlRequestToModel(r api.UploadUrlRequest) model.UploadUrlRequest {
	return model.UploadUrlRequest{
		BookHash:    r.BookHash,
		FileName:    r.FileName,
		FileSize:    r.FileSize,
		Media:       r.Media,
		ReplicaId:   r.ReplicaId,
		ReplicaKind: r.ReplicaKind,
		Temp:        r.Temp,
	}
}

func modelUploadUrlResponseToAPI(r model.UploadUrlResponse) api.UploadUrlResponse {
	return api.UploadUrlResponse{
		DownloadUrl: r.DownloadUrl,
		FileKey:     r.FileKey,
		Quota:       r.Quota,
		UploadUrl:   r.UploadUrl,
		Usage:       r.Usage,
	}
}

func modelStorageListResponseToAPI(r model.StorageListResponse) api.StorageListResponse {
	return api.StorageListResponse{
		Files: mapSlice(r.Files, func(f model.StorageFile) api.StorageFile {
			return api.StorageFile{
				BookHash:    f.BookHash,
				CreatedAt:   f.CreatedAt,
				FileKey:     f.FileKey,
				FileSize:    f.FileSize,
				ReplicaId:   f.ReplicaId,
				ReplicaKind: f.ReplicaKind,
				UpdatedAt:   f.UpdatedAt,
			}
		}),
		Page:       r.Page,
		PageSize:   r.PageSize,
		Total:      r.Total,
		TotalPages: r.TotalPages,
	}
}
