package model

import (
	"encoding/json"
	"time"
)

// ScrapeJobStatus classifies the state of a background metadata scrape job.
type ScrapeJobStatus string

// Canonical ScrapeJobStatus constants.
const (
	ScrapeJobDone           ScrapeJobStatus = "done"
	ScrapeJobFailed         ScrapeJobStatus = "failed"
	ScrapeJobNoMatch        ScrapeJobStatus = "no_match"
	ScrapeJobPending        ScrapeJobStatus = "pending"
	ScrapeJobSkippedNoQuery ScrapeJobStatus = "skipped_no_query"
)

// ScrapeJob represents a queued or finished metadata scrape task.
type ScrapeJob struct {
	Hash      string
	NextRunAt *time.Time
	Status    ScrapeJobStatus
	WorkId    *string
}

// MetadataQuery specifies manual metadata search filters.
type MetadataQuery struct {
	Author   *string
	Isbn     *string
	Provider *string
	Title    *string
	WorkType *WorkType
}

// MetadataCandidate is a scored metadata record returned by a metadata provider.
type MetadataCandidate struct {
	Authors     []string
	CoverUrl    *string
	Description *string
	Isbn        *string
	Language    *string
	PageCount   *int
	Provider    string
	ProviderId  string
	Published   *string
	Publisher   *string
	Score       int
	Series      *string
	SeriesIndex *float64
	SourceUrl   *string
	Tags        []string
	Title       string
	Webnovel    *WebnovelInfo
	WorkType    WorkType
}

// ProviderError describes a per-provider failure during metadata search.
type ProviderError struct {
	Message  string
	Provider string
	RetryAt  *time.Time
}

// CandidateList bundles scored metadata candidates and per-provider errors.
type CandidateList struct {
	Candidates []MetadataCandidate
	Errors     []ProviderError
}

// ApplyMetadataRequest selects a candidate and optional fields to apply to a work.
type ApplyMetadataRequest struct {
	Fields     *[]MetadataField
	Provider   string
	ProviderId string
}

// MetadataProviderRiskLevel classifies how a metadata provider accesses its upstream.
type MetadataProviderRiskLevel string

// Canonical MetadataProviderRiskLevel constants.
const (
	RiskLevelCommunity MetadataProviderRiskLevel = "community"
	RiskLevelOfficial  MetadataProviderRiskLevel = "official"
	RiskLevelScraping  MetadataProviderRiskLevel = "scraping"
)

// ProviderCapabilities declares supported features of a metadata provider.
type ProviderCapabilities struct {
	Cover       bool
	Isbn        bool
	Series      bool
	TitleAuthor bool
	Webnovel    bool
}

// ProviderSettingField describes one runtime configuration option for a metadata provider.
type ProviderSettingField struct {
	DefaultValue *string
	Description  *string
	EnvVar       *string
	Key          string
	Label        string
	Secret       bool
	Type         string
}

// MetadataProviderInfo describes a registered metadata provider's configuration and runtime state.
type MetadataProviderInfo struct {
	AuthEnvVars      *[]string
	Capabilities     *ProviderCapabilities
	Configured       *bool
	DefaultEnabled   *bool
	DefaultPriority  *int
	DefaultRateLimit *float64
	Description      *string
	DocsUrl          *string
	Enabled          bool
	EnabledOverride  *bool
	Id               string
	Languages        *[]string
	LastError        *string
	Name             string
	PausedUntil      *time.Time
	Priority         *int
	RateLimit        *float64
	Reason           *string
	RequiresAuth     *bool
	RiskLevel        *MetadataProviderRiskLevel
	Settings         *map[string]string
	SettingsSchema   *[]ProviderSettingField
	SourceProject    *string
	WorkType         WorkType
	WorkTypes        *[]WorkType
}

// UpdateMetadataProviderRequest carries partial runtime override updates for a provider.
type UpdateMetadataProviderRequest struct {
	Enabled   json.RawMessage
	Priority  json.RawMessage
	RateLimit json.RawMessage
	Settings  json.RawMessage
}

// TestMetadataProviderRequest configures a live probe against a metadata provider.
type TestMetadataProviderRequest struct {
	Author      *string
	FetchDetail *bool
	Isbn        *string
	ProbeCover  *bool
	Title       *string
}

// CoverProbeResult captures the outcome of probing a candidate cover URL.
type CoverProbeResult struct {
	Bytes       *int
	ContentType *string
	Error       *string
	Ok          bool
	Status      *int
	Url         string
}

// ProviderDiagnosisCategory classifies the diagnostic outcome of probing a metadata provider.
type ProviderDiagnosisCategory string

// Canonical ProviderDiagnosisCategory constants.
const (
	ProviderDiagnosisAntibotChallenge   ProviderDiagnosisCategory = "antibot_challenge"
	ProviderDiagnosisAuthFailed         ProviderDiagnosisCategory = "auth_failed"
	ProviderDiagnosisDecodeError        ProviderDiagnosisCategory = "decode_error"
	ProviderDiagnosisDisabled           ProviderDiagnosisCategory = "disabled"
	ProviderDiagnosisMissingCredentials ProviderDiagnosisCategory = "missing_credentials"
	ProviderDiagnosisNetworkError       ProviderDiagnosisCategory = "network_error"
	ProviderDiagnosisNoResults          ProviderDiagnosisCategory = "no_results"
	ProviderDiagnosisOk                 ProviderDiagnosisCategory = "ok"
	ProviderDiagnosisRateLimited        ProviderDiagnosisCategory = "rate_limited"
	ProviderDiagnosisUpstreamHTTPError  ProviderDiagnosisCategory = "upstream_http_error"
)

// ProviderDiagnosis summarizes why a provider test succeeded or failed.
type ProviderDiagnosis struct {
	Category   ProviderDiagnosisCategory
	Hint       *string
	HttpStatus *int
	Message    string
}

// TestMetadataProviderResponse reports the outcome of testing a metadata provider.
type TestMetadataProviderResponse struct {
	CandidateCount int
	CoverProbe     *CoverProbeResult
	Diagnosis      ProviderDiagnosis
	DurationMs     int64
	Ok             bool
	ProviderId     string
	TopCandidate   *MetadataCandidate
}
