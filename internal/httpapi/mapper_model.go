package httpapi

import (
	"maps"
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
	out := mapSlice(*in, fn)
	return &out
}

func mapPtr[A, B any](in *A, fn func(A) B) *B {
	if in == nil {
		return nil
	}
	v := fn(*in)
	return &v
}

func mapPtrEnum[A, B ~string](in *A) *B {
	if in == nil {
		return nil
	}
	v := B(*in)
	return &v
}

func cloneSlicePtr[T any](in *[]T) *[]T {
	if in == nil {
		return nil
	}
	cp := slices.Clone(*in)
	return &cp
}

func datePtrToTimePtr(d *openapi_types.Date) *time.Time {
	return mapPtr(d, func(v openapi_types.Date) time.Time { return v.Time })
}

func modelWebnovelToAPI(w *model.WebnovelInfo) *api.WebnovelInfo {
	return mapPtr(w, func(v model.WebnovelInfo) api.WebnovelInfo {
		return api.WebnovelInfo{
			ChapterCount:  v.ChapterCount,
			LatestChapter: v.LatestChapter,
			LatestUpdate:  v.LatestUpdate,
			SourceUrl:     v.SourceUrl,
			Status:        mapPtrEnum[model.WebnovelInfoStatus, api.WebnovelInfoStatus](v.Status),
			WordCount:     v.WordCount,
		}
	})
}

func apiWebnovelToModel(w *api.WebnovelInfo) *model.WebnovelInfo {
	return mapPtr(w, func(v api.WebnovelInfo) model.WebnovelInfo {
		return model.WebnovelInfo{
			ChapterCount:  v.ChapterCount,
			LatestChapter: v.LatestChapter,
			LatestUpdate:  v.LatestUpdate,
			SourceUrl:     v.SourceUrl,
			Status:        mapPtrEnum[api.WebnovelInfoStatus, model.WebnovelInfoStatus](v.Status),
			WordCount:     v.WordCount,
		}
	})
}

func modelBookFileToAPI(f model.BookFile) api.BookFile {
	return api.BookFile{
		AddedAt:          f.AddedAt,
		Format:           api.BookFormat(f.Format),
		Hash:             f.Hash,
		IsPinned:         f.IsPinned,
		IsPrimary:        f.IsPrimary,
		LastReadAt:       f.LastReadAt,
		OriginalFilename: f.OriginalFilename,
		PageCount:        f.PageCount,
		Progress:         cloneSlicePtr(f.Progress),
		Size:             f.Size,
	}
}

func modelBookStateToAPI(s model.BookState) api.BookState {
	return api.BookState{
		LastReadAt:    s.LastReadAt,
		LastReadHash:  s.LastReadHash,
		Progress:      cloneSlicePtr(s.Progress),
		ReadingStatus: mapPtrEnum[model.ReadingStatus, api.ReadingStatus](s.ReadingStatus),
		Shelf:         s.Shelf,
	}
}

func modelBookAlternateToAPI(a model.BookAlternate) api.BookAlternate {
	return api.BookAlternate{
		Authors:            cloneSlicePtr(a.Authors),
		AvailableFormats:   cloneSlicePtr(a.AvailableFormats),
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
		Quota:              mapPtr(a.Quota, func(q model.QuotaInfo) api.QuotaInfo { return api.QuotaInfo(q) }),
		Score:              a.Score,
		Size:               a.Size,
		SourceId:           a.SourceId,
		SourceKind:         mapPtrEnum[model.SourceKind, api.SourceKind](a.SourceKind),
		SourceName:         a.SourceName,
		Tier:               mapPtrEnum[model.CandidateTier, api.CandidateTier](a.Tier),
		Title:              a.Title,
		VerifiedPartialMd5: a.VerifiedPartialMd5,
		WordCount:          a.WordCount,
	}
}

func modelSearchWarningToAPI(w model.SearchWarning) api.SearchWarning {
	return api.SearchWarning{
		ChallengeKind:     mapPtrEnum[string, api.ChallengeKind](w.ChallengeKind),
		Code:              api.ProblemCode(w.Code),
		Message:           w.Message,
		Provider:          w.Provider,
		ProviderName:      w.ProviderName,
		RetryAfterSeconds: w.RetryAfterSeconds,
	}
}

func modelBookToAPI(b model.Book) api.Book {
	return api.Book{
		AddedAt:            b.AddedAt,
		Alternates:         mapPtrSlice(b.Alternates, modelBookAlternateToAPI),
		Authors:            slices.Clone(b.Authors),
		AvailableFormats:   cloneSlicePtr(b.AvailableFormats),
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
		Quota:              mapPtr(b.Quota, func(q model.QuotaInfo) api.QuotaInfo { return api.QuotaInfo(q) }),
		Score:              b.Score,
		Series:             b.Series,
		SeriesIndex:        b.SeriesIndex,
		Size:               b.Size,
		Source:             mapPtr(b.Source, func(s model.BookSourceLabel) api.BookSourceLabel { return api.BookSourceLabel(s) }),
		SourceId:           b.SourceId,
		SourceKind:         mapPtrEnum[model.SourceKind, api.SourceKind](b.SourceKind),
		SourceName:         b.SourceName,
		State:              modelBookStateToAPI(b.State),
		Tags:               slices.Clone(b.Tags),
		Tier:               mapPtrEnum[model.CandidateTier, api.CandidateTier](b.Tier),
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
	return model.BookMetadataPatch{
		Authors:     cloneSlicePtr(p.Authors),
		Description: p.Description,
		Isbn:        p.Isbn,
		Language:    p.Language,
		Published:   p.Published,
		Publisher:   p.Publisher,
		Series:      p.Series,
		SeriesIndex: p.SeriesIndex,
		Tags:        cloneSlicePtr(p.Tags),
		Title:       p.Title,
		WorkType:    mapPtrEnum[api.WorkType, model.WorkType](p.WorkType),
	}
}

func apiMetadataFieldsToModel(fs []api.MetadataField) []model.MetadataField {
	return mapSlice(fs, func(f api.MetadataField) model.MetadataField { return model.MetadataField(f) })
}

func modelShelvesToAPI(items []model.ShelfNode) []api.Shelf {
	if items == nil {
		return []api.Shelf{}
	}
	return mapSlice(items, func(s model.ShelfNode) api.Shelf {
		return api.Shelf{
			Count:          s.Count,
			Depth:          s.Depth,
			Hidden:         new(s.Hidden),
			HiddenDirectly: new(s.HiddenDirectly),
			Name:           s.Name,
			Path:           s.Path,
			TotalCount:     s.TotalCount,
		}
	})
}

func modelTagsToAPI(items []model.TagCount) []api.Tag {
	return mapSlice(items, func(t model.TagCount) api.Tag { return api.Tag(t) })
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
	return api.ExploreKind{
		Chars:       cloneSlicePtr(k.Chars),
		Default:     k.Default,
		DisplayName: k.DisplayName,
		Error:       k.Error,
		FilterKey:   k.FilterKey,
		FilterValue: k.FilterValue,
		HasAction:   k.HasAction,
		Id:          k.Id,
		Interactive: k.Interactive,
		Style:       mapPtr(k.Style, func(s model.FlexChildStyle) api.FlexChildStyle { return api.FlexChildStyle(s) }),
		Title:       k.Title,
		Type:        api.ExploreKindType(k.Type),
		Value:       k.Value,
	}
}

func modelExploreKindsToAPI(ks []model.ExploreKind) []api.ExploreKind {
	return mapSlice(ks, modelExploreKindToAPI)
}

func modelExploreCatalogToAPI(c model.ExploreCatalogResponse) api.ExploreCatalogResponse {
	return api.ExploreCatalogResponse{
		Filters: mapPtrSlice(c.Filters, func(g model.ExploreFilterGroup) api.ExploreFilterGroup {
			return api.ExploreFilterGroup{
				Key:     g.Key,
				Label:   g.Label,
				Type:    g.Type,
				Options: mapSlice(g.Options, func(o model.ExploreFilterOption) api.ExploreFilterOption { return api.ExploreFilterOption(o) }),
			}
		}),
		Mode:            api.ExploreMode(c.Mode),
		ProtocolVersion: c.ProtocolVersion,
		Sources: mapSlice(c.Sources, func(src model.ExploreSource) api.ExploreSource {
			return api.ExploreSource{
				Description: src.Description,
				Group:       src.Group,
				HasKinds:    src.HasKinds,
				Id:          src.Id,
				Kind:        api.SubSourceKind(src.Kind),
				Kinds:       mapPtrSlice(src.Kinds, modelExploreKindToAPI),
				Name:        src.Name,
			}
		}),
	}
}

func apiMetadataQueryToModel(q api.MetadataQuery) model.MetadataQuery {
	return model.MetadataQuery{
		Author:   q.Author,
		Isbn:     q.Isbn,
		Provider: q.Provider,
		Title:    q.Title,
		WorkType: mapPtrEnum[api.WorkType, model.WorkType](q.WorkType),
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
		Errors:     mapSlice(l.Errors, func(e model.ProviderError) api.ProviderError { return api.ProviderError(e) }),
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
	status := j.Status
	if status == model.ScrapeJobSkippedNoQuery {
		status = model.ScrapeJobNoMatch
	}
	return api.ScrapeJob{
		Hash:      j.Hash,
		NextRunAt: j.NextRunAt,
		Status:    api.ScrapeJobStatus(status),
		WorkId:    j.WorkId,
	}
}

func modelMetadataProviderToAPI(p model.MetadataProviderInfo) api.MetadataProvider {
	var settings *map[string]string
	if p.Settings != nil {
		cp := make(map[string]string, len(*p.Settings))
		maps.Copy(cp, *p.Settings)
		settings = &cp
	}
	return api.MetadataProvider{
		AuthEnvVars:      cloneSlicePtr(p.AuthEnvVars),
		Capabilities:     mapPtr(p.Capabilities, func(c model.ProviderCapabilities) api.ProviderCapabilities { return api.ProviderCapabilities(c) }),
		Configured:       p.Configured,
		DefaultEnabled:   p.DefaultEnabled,
		DefaultPriority:  p.DefaultPriority,
		DefaultRateLimit: p.DefaultRateLimit,
		Description:      p.Description,
		DocsUrl:          p.DocsUrl,
		Enabled:          p.Enabled,
		EnabledOverride:  p.EnabledOverride,
		Id:               p.Id,
		Languages:        cloneSlicePtr(p.Languages),
		LastError:        p.LastError,
		Name:             p.Name,
		PausedUntil:      p.PausedUntil,
		Priority:         p.Priority,
		RateLimit:        p.RateLimit,
		Reason:           p.Reason,
		RequiresAuth:     p.RequiresAuth,
		RiskLevel:        mapPtrEnum[model.MetadataProviderRiskLevel, api.MetadataProviderRiskLevel](p.RiskLevel),
		Settings:         settings,
		SettingsSchema:   mapPtrSlice(p.SettingsSchema, func(f model.ProviderSettingField) api.ProviderSettingField { return api.ProviderSettingField(f) }),
		SourceProject:    p.SourceProject,
		WorkType:         api.WorkType(p.WorkType),
		WorkTypes:        mapPtrSlice(p.WorkTypes, func(wt model.WorkType) api.WorkType { return api.WorkType(wt) }),
	}
}

func modelMetadataProvidersToAPI(ps []model.MetadataProviderInfo) []api.MetadataProvider {
	return mapSlice(ps, modelMetadataProviderToAPI)
}

func apiUpdateMetadataProviderToModel(r api.UpdateMetadataProviderRequest) model.UpdateMetadataProviderRequest {
	return model.UpdateMetadataProviderRequest(r)
}

func apiTestMetadataProviderToModel(r api.TestMetadataProviderRequest) model.TestMetadataProviderRequest {
	return model.TestMetadataProviderRequest(r)
}

func modelTestMetadataProviderResponseToAPI(r model.TestMetadataProviderResponse) api.TestMetadataProviderResponse {
	return api.TestMetadataProviderResponse{
		CandidateCount: r.CandidateCount,
		CoverProbe:     mapPtr(r.CoverProbe, func(c model.CoverProbeResult) api.CoverProbeResult { return api.CoverProbeResult(c) }),
		Diagnosis: api.ProviderDiagnosis{
			Category:   api.ProviderDiagnosisCategory(r.Diagnosis.Category),
			Hint:       r.Diagnosis.Hint,
			HttpStatus: r.Diagnosis.HttpStatus,
			Message:    r.Diagnosis.Message,
		},
		DurationMs:   r.DurationMs,
		Ok:           r.Ok,
		ProviderId:   r.ProviderId,
		TopCandidate: mapPtr(r.TopCandidate, modelMetadataCandidateToAPI),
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
		Items: mapSlice(b.Items, func(it model.BookStat) api.BookStat { return api.BookStat(it) }),
	}
}

func apiKosyncProgressInToModel(in api.KosyncProgressIn) model.KosyncProgressIn {
	return model.KosyncProgressIn(in)
}

func modelKosyncPutResultToAPI(r model.KosyncPutResult) api.KosyncPutResult {
	return api.KosyncPutResult(r)
}

func modelKosyncProgressToAPI(p model.KosyncProgress) api.KosyncProgress {
	return api.KosyncProgress(p)
}

func modelReadestBookRowToAPI(b model.ReadestBookRow) api.ReadestBookRow {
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
		Progress:               cloneSlicePtr(b.Progress),
		ReadingStatus:          b.ReadingStatus,
		ReadingStatusUpdatedAt: b.ReadingStatusUpdatedAt,
		SourceTitle:            b.SourceTitle,
		SyncedAt:               b.SyncedAt,
		Tags:                   cloneSlicePtr(b.Tags),
		Title:                  b.Title,
		UpdatedAt:              b.UpdatedAt,
		UploadedAt:             b.UploadedAt,
		UserId:                 b.UserId,
	}
}

func modelReadestConfigRowToAPI(c model.ReadestConfigRow) api.ReadestConfigRow {
	return api.ReadestConfigRow(c)
}

func modelReadestNoteRowToAPI(n model.ReadestNoteRow) api.ReadestNoteRow {
	return api.ReadestNoteRow(n)
}

func modelReadestStatBookToAPI(s model.ReadestStatBook) api.ReadestStatBook {
	return api.ReadestStatBook(s)
}

func modelReadestStatPageToAPI(p model.ReadestStatPage) api.ReadestStatPage {
	return api.ReadestStatPage(p)
}

func modelReadestPullResponseToAPI(r model.ReadestPullResponse) api.ReadestPullResponse {
	return api.ReadestPullResponse{
		Books:      mapSlice(r.Books, modelReadestBookRowToAPI),
		BooksTotal: r.BooksTotal,
		Configs:    mapSlice(r.Configs, modelReadestConfigRowToAPI),
		Notes:      mapSlice(r.Notes, modelReadestNoteRowToAPI),
		StatBooks:  mapSlice(r.StatBooks, modelReadestStatBookToAPI),
		StatPages:  mapSlice(r.StatPages, modelReadestStatPageToAPI),
	}
}

func apiReadestPushRequestToModel(r api.ReadestPushRequest) model.ReadestPushRequest {
	return model.ReadestPushRequest{
		Books: mapPtrSlice(r.Books, func(b api.ReadestBookIn) model.ReadestBookIn {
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
				Progress:               cloneSlicePtr(b.Progress),
				ReadingStatus:          b.ReadingStatus,
				ReadingStatusUpdatedAt: b.ReadingStatusUpdatedAt,
				SourceTitle:            b.SourceTitle,
				Tags:                   cloneSlicePtr(b.Tags),
				Title:                  b.Title,
				UpdatedAt:              b.UpdatedAt,
				UploadedAt:             b.UploadedAt,
				AdditionalProperties:   b.AdditionalProperties,
			}
		}),
		Configs:   mapPtrSlice(r.Configs, func(c api.ReadestConfigIn) model.ReadestConfigIn { return model.ReadestConfigIn(c) }),
		Notes:     mapPtrSlice(r.Notes, func(n api.ReadestNoteIn) model.ReadestNoteIn { return model.ReadestNoteIn(n) }),
		StatBooks: mapPtrSlice(r.StatBooks, func(s api.ReadestStatBook) model.ReadestStatBook { return model.ReadestStatBook(s) }),
		StatPages: mapPtrSlice(r.StatPages, func(p api.ReadestStatPage) model.ReadestStatPage { return model.ReadestStatPage(p) }),
	}
}

func modelReadestPushResponseToAPI(r model.ReadestPushResponse) api.ReadestPushResponse {
	return api.ReadestPushResponse{
		Books:   mapSlice(r.Books, modelReadestBookRowToAPI),
		Configs: mapSlice(r.Configs, modelReadestConfigRowToAPI),
		Notes:   mapSlice(r.Notes, modelReadestNoteRowToAPI),
	}
}

func modelReplicaRowsToAPI(rows []model.ReplicaRow) []api.ReplicaRow {
	return mapSlice(rows, func(r model.ReplicaRow) api.ReplicaRow { return api.ReplicaRow(r) })
}

func apiReplicaRowsToModel(rows []api.ReplicaRow) []model.ReplicaRow {
	return mapSlice(rows, func(r api.ReplicaRow) model.ReplicaRow { return model.ReplicaRow(r) })
}

func apiReplicaCursorsToModel(cs []api.ReplicaCursor) []model.ReplicaCursor {
	return mapSlice(cs, func(c api.ReplicaCursor) model.ReplicaCursor { return model.ReplicaCursor(c) })
}

func modelReplicaPullResultsToAPI(rs []model.ReplicaPullResult) []api.ReplicaPullResult {
	return mapSlice(rs, func(r model.ReplicaPullResult) api.ReplicaPullResult {
		return api.ReplicaPullResult{Kind: r.Kind, Rows: modelReplicaRowsToAPI(r.Rows)}
	})
}

func modelReplicaKeyToAPI(k model.ReplicaKey) api.ReplicaKey { return api.ReplicaKey(k) }

func modelReplicaKeysToAPI(ks []model.ReplicaKey) []api.ReplicaKey {
	return mapSlice(ks, modelReplicaKeyToAPI)
}

func apiReadestPullVocabularyParamsToModel(p api.ReadestPullVocabularyParams) model.ReadestPullVocabularyParams {
	return model.ReadestPullVocabularyParams(p)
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
	return model.UploadUrlRequest(r)
}

func modelUploadUrlResponseToAPI(r model.UploadUrlResponse) api.UploadUrlResponse {
	return api.UploadUrlResponse(r)
}

func modelStorageListResponseToAPI(r model.StorageListResponse) api.StorageListResponse {
	return api.StorageListResponse{
		Files:      mapSlice(r.Files, func(f model.StorageFile) api.StorageFile { return api.StorageFile(f) }),
		Page:       r.Page,
		PageSize:   r.PageSize,
		Total:      r.Total,
		TotalPages: r.TotalPages,
	}
}
