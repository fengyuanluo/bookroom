package model

import (
	"time"

	"github.com/fengyuanluo/bookroom-sdk/protocol"
)

// CandidateTier classifies availability of a search candidate.
type CandidateTier = protocol.CandidateTier

// SourceKind classifies the underlying upstream content kind of a search candidate.
type SourceKind = protocol.SourceKind

// ExploreMode describes how a server exposes discovery/browse catalogs.
type ExploreMode = protocol.ExploreMode

// ExploreKindType identifies the UI/interaction role of an explore kind item.
type ExploreKindType = protocol.ExploreKindType

// SubSourceKind classifies a source exposed by a BookRoom-compatible server.
type SubSourceKind = protocol.SubSourceKind

// Canonical enum constants re-exported from bookroom-sdk/protocol.
const (
	ExploreModeLibrary     ExploreMode     = protocol.ExploreModeLibrary
	ExploreModePassthrough ExploreMode     = protocol.ExploreModePassthrough
	ExploreModeHybrid      ExploreMode     = protocol.ExploreModeHybrid
	ExploreKindTypeSection ExploreKindType = protocol.ExploreKindSection
	ExploreKindTypeURL     ExploreKindType = protocol.ExploreKindURL
	ExploreKindTypeText    ExploreKindType = protocol.ExploreKindText
	ExploreKindTypeButton  ExploreKindType = protocol.ExploreKindButton
	ExploreKindTypeToggle  ExploreKindType = protocol.ExploreKindToggle
	ExploreKindTypeSelect  ExploreKindType = protocol.ExploreKindSelect
	SubSourceKindLibrary   SubSourceKind   = protocol.SubSourceKindLibrary
)

// BookState represents per-user work-level shelf, reading status, and recent reading position.
type BookState struct {
	LastReadAt    *time.Time
	LastReadHash  *string
	Progress      *[]float64
	ReadingStatus *ReadingStatus
	Shelf         *string
}

// BookFile represents a physical file belonging to a BookRoom library work.
type BookFile struct {
	AddedAt          time.Time
	Format           BookFormat
	Hash             string
	IsPinned         bool
	IsPrimary        bool
	LastReadAt       *time.Time
	OriginalFilename *string
	PageCount        *int
	Progress         *[]float64
	Size             int64
}

// BookSourceLabel identifies the originating sub-source inside an aggregator.
type BookSourceLabel struct {
	Id   *string
	Name *string
}

// QuotaInfo communicates credit cost and remaining quota for account-backed sources.
type QuotaInfo struct {
	Cost      *int
	Label     *string
	Limit     *int
	Remaining *int
	ResetAt   *time.Time
}

// BookAlternate represents an alternate candidate version or upstream source for a work.
type BookAlternate struct {
	Authors            *[]string
	AvailableFormats   *[]string
	Cached             *bool
	ChapterCount       *int
	CoverPath          *string
	DetailPath         *string
	DirectDownload     bool
	FilePath           string
	Format             BookFormat
	HasCover           *bool
	Hash               string
	Id                 string
	LatestChapter      *string
	Quality            *string
	Quota              *QuotaInfo
	Score              *float64
	Size               *int64
	SourceId           string
	SourceKind         *SourceKind
	SourceName         string
	Tier               *CandidateTier
	Title              *string
	VerifiedPartialMd5 *string
	WordCount          *int64
}

// SearchWarning reports a non-fatal per-provider failure or challenge during search.
type SearchWarning struct {
	ChallengeKind     *string
	Code              string
	Message           string
	Provider          string
	ProviderName      string
	RetryAfterSeconds *int
}

// Book is the domain representation of a library work/file projection.
type Book struct {
	AddedAt            time.Time
	Alternates         *[]BookAlternate
	Authors            []string
	AvailableFormats   *[]string
	Cached             *bool
	ChapterCount       *int
	CoverHash          *string
	CoverPath          *string
	Description        *string
	DetailPath         *string
	FilePath           *string
	Files              *[]BookFile
	Format             BookFormat
	HasCover           bool
	Hash               string
	Isbn               *string
	Language           *string
	LatestChapter      *string
	LockedFields       []string
	MatchTier          *int
	MetadataSource     *string
	OriginalFilename   *string
	PageCount          *int
	Published          *string
	Publisher          *string
	Quota              *QuotaInfo
	Score              *float64
	Series             *string
	SeriesIndex        *float64
	Size               int64
	Source             *BookSourceLabel
	SourceId           *string
	SourceKind         *SourceKind
	SourceName         *string
	State              BookState
	Tags               []string
	Tier               *CandidateTier
	Title              string
	UniqueSources      *int
	UpdatedAt          time.Time
	VerifiedPartialMd5 *string
	Webnovel           *WebnovelInfo
	WordCount          *int64
	WorkId             *string
	WorkKey            *string
	WorkType           WorkType
}

// BookPage is a paginated list of books.
type BookPage struct {
	Items      []Book
	NextCursor *string
	Total      int
	Warnings   *[]SearchWarning
}

// BookMetadataPatch holds editable bibliographic metadata fields.
type BookMetadataPatch struct {
	Authors     *[]string
	Description *string
	Isbn        *string
	Language    *string
	Published   *string
	Publisher   *string
	Series      *string
	SeriesIndex *float64
	Tags        *[]string
	Title       *string
	WorkType    *WorkType
}

// ShelfNode describes a shelf in the user's nested shelf hierarchy.
type ShelfNode struct {
	Count      int
	Depth      int
	Name       string
	Path       string
	TotalCount int
}

// TagCount pairs a tag name with the count of works carrying it.
type TagCount struct {
	Count int
	Name  string
}

// DuplicateWorkGroupConfidence classifies duplicate work cluster confidence.
type DuplicateWorkGroupConfidence string

// Confidence level constants.
const (
	ConfidenceHigh   DuplicateWorkGroupConfidence = "high"
	ConfidenceMedium DuplicateWorkGroupConfidence = "medium"
)

// DuplicateWorkGroupReason classifies why works were grouped as potential duplicates.
type DuplicateWorkGroupReason string

// Duplicate reason constants.
const (
	DuplicateReasonEditionTitle DuplicateWorkGroupReason = "edition_title"
	DuplicateReasonIsbn         DuplicateWorkGroupReason = "isbn"
	DuplicateReasonTitleAuthor  DuplicateWorkGroupReason = "title_author"
)

// DuplicateGroup represents a candidate cluster of duplicate works.
type DuplicateGroup struct {
	Confidence            DuplicateWorkGroupConfidence
	Key                   string
	Reason                DuplicateWorkGroupReason
	SuggestedTargetWorkId string
	Works                 []Book
}

// DuplicateWorkGroupPage is a paginated list of duplicate work clusters.
type DuplicateWorkGroupPage struct {
	Items      []DuplicateGroup
	NextCursor *string
	Total      int
}

// MergeWorksItem specifies a batch merge of source works into a target work.
type MergeWorksItem struct {
	SourceWorkIds []string
	TargetWorkId  string
}

// MergeWorksResponse summarizes the result of merging duplicate works.
type MergeWorksResponse struct {
	Items       []Book
	MergedWorks int
}

// FlexChildStyle describes flexbox and 6-column grid layout rules for explore kinds.
type FlexChildStyle struct {
	LayoutAlignSelf        *string
	LayoutFlexBasisPercent float64
	LayoutFlexGrow         float64
	LayoutFlexShrink       float64
	LayoutJustifySelf      *string
	LayoutWrapBefore       *bool
	Span                   *int
}

// ExploreKind is a single category, filter control, section header, or action button.
type ExploreKind struct {
	Chars       *[]string
	Default     *string
	DisplayName *string
	Error       *string
	FilterKey   *string
	FilterValue *string
	HasAction   *bool
	Id          string
	Interactive *bool
	Style       *FlexChildStyle
	Title       string
	Type        ExploreKindType
	Value       *string
}

// ExploreFilterOption is one selectable option inside an ExploreFilterGroup.
type ExploreFilterOption struct {
	Count *int
	Label string
	Value string
}

// ExploreFilterGroup represents a faceted filter group for explore mode.
type ExploreFilterGroup struct {
	Key     string
	Label   string
	Options []ExploreFilterOption
	Type    *string
}

// ExploreSource summarizes a source participating in discovery/explore.
type ExploreSource struct {
	Description *string
	Group       *string
	HasKinds    bool
	Id          string
	Kind        SubSourceKind
	Kinds       *[]ExploreKind
	Name        string
}

// ExploreCatalogResponse is the domain model for GET /api/v1/explore/catalog.
type ExploreCatalogResponse struct {
	Filters         *[]ExploreFilterGroup
	Mode            ExploreMode
	ProtocolVersion int
	Sources         []ExploreSource
}
